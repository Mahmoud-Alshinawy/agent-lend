package borrower

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// StatusPath is served by the loopback proxy for `agent-lend _statusline`;
// it is answered locally and never forwarded.
const StatusPath = "/_agent-lend/status"

// StatusKeyHeader carries the per-run status key.
const StatusKeyHeader = "X-Agent-Lend-Status-Key"

// streamOpener opens a StreamAPI stream for a lease.
type streamOpener func(leaseID string) (net.Conn, error)

// LocalProxyOptions configures the borrower's loopback proxy.
type LocalProxyOptions struct {
	// Link carries the requests and survives dropped connections. Without
	// one, they all go over Conn.
	Link    *LenderLink
	Conn    *Conn
	LeaseID string
	// Agent is the effective local CLI. Codex using WireOpenAI needs its
	// Codex-specific Responses metadata removed for the metered API.
	Agent string
	// Wire is the agent's error format for refusals made here.
	Wire  proxypolicy.Wire
	Board *StatusBoard
	// open overrides how streams are opened (tests).
	open streamOpener
}

// ProxyStats summarises a run for the closing message.
type ProxyStats struct {
	Requests int64
	Refused  int64
	// Successful subscription generations and the subset with final counts.
	Generations  int64
	Complete     int64
	InputTokens  int64
	OutputTokens int64
}

// LocalProxy listens on 127.0.0.1 and tunnels each request of the local agent
// CLI to the lender over its own StreamAPI stream. Only a client presenting
// the per-run secret is served.
type LocalProxy struct {
	ln        net.Listener
	srv       *http.Server
	secret    string
	statusKey string
	opts      LocalProxyOptions
	// closing ends requests that still wait for a connection.
	closing context.Context
	close   context.CancelFunc

	mu    sync.Mutex
	stats ProxyStats
}

// StartLocalProxy starts the listener on a random loopback port.
func StartLocalProxy(opts LocalProxyOptions) (*LocalProxy, error) {
	if opts.open == nil && opts.Link == nil {
		if opts.Conn == nil {
			return nil, errors.New("api proxy needs a lender connection")
		}
		c := opts.Conn
		opts.open = func(leaseID string) (net.Conn, error) {
			return c.openStream(protocol.StreamAPI, leaseID)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start the local API proxy: %w", err)
	}
	p := &LocalProxy{ln: ln, secret: "al-" + randomHex(32), statusKey: randomHex(24), opts: opts}
	p.closing, p.close = context.WithCancel(context.Background())
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          nil,
	}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// URL is the proxy's base URL (no trailing slash).
func (p *LocalProxy) URL() string { return "http://" + p.ln.Addr().String() }

// Addr is the listener address.
func (p *LocalProxy) Addr() string { return p.ln.Addr().String() }

// Secret is the key the agent CLI must present.
func (p *LocalProxy) Secret() string { return p.secret }

// StatusKey is the key `_statusline` must present.
func (p *LocalProxy) StatusKey() string { return p.statusKey }

// Stats returns the counters so far.
func (p *LocalProxy) Stats() ProxyStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// Close stops the listener and in-flight requests.
func (p *LocalProxy) Close() error {
	p.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.srv.Shutdown(ctx)
	return p.srv.Close()
}

// openStream opens a lender stream for one request.
func (p *LocalProxy) openStream(ctx context.Context) (net.Conn, error) {
	if p.opts.Link == nil {
		return p.opts.open(p.opts.LeaseID)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(p.closing, cancel)()
	return p.opts.Link.openAPI(ctx)
}

func (p *LocalProxy) refuse(w http.ResponseWriter, status int, msg string) {
	p.mu.Lock()
	p.stats.Refused++
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(protocol.HeaderRefusal, proxypolicy.RefusalLocal)
	w.WriteHeader(status)
	_, _ = w.Write(proxypolicy.ErrorBody(p.opts.Wire, status, msg))
}

func (p *LocalProxy) authorized(r *http.Request) bool {
	if p.opts.Wire == proxypolicy.WireGemini {
		keys := r.Header.Values("X-Goog-Api-Key")
		return len(keys) == 1 && subtle.ConstantTimeCompare([]byte(keys[0]), []byte(p.secret)) == 1
	}
	cand := r.Header.Get("X-Api-Key")
	if cand == "" && p.opts.Agent == proxypolicy.OpenCodeGoProvider {
		if keys := r.Header.Values("X-Goog-Api-Key"); len(keys) == 1 {
			cand = keys[0]
		}
	}
	if v := r.Header.Get("Authorization"); cand == "" && v != "" {
		if f := strings.Fields(v); len(f) == 2 && strings.EqualFold(f[0], "Bearer") {
			cand = f[1]
		}
	}
	return subtle.ConstantTimeCompare([]byte(cand), []byte(p.secret)) == 1
}

// ServeHTTP implements http.Handler.
func (p *LocalProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.opts.Wire != proxypolicy.WireGemini && r.URL.Path == StatusPath {
		p.serveStatus(w, r)
		return
	}
	if p.opts.Wire != proxypolicy.WireGemini && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/api/hello" {
		// Claude Code's connectivity check; nothing to forward.
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"message":"hello"}`)
		return
	}
	if !p.authorized(r) {
		p.refuse(w, http.StatusUnauthorized, "agent-lend: this request didn't carry the run's proxy key (an apiKeyHelper, ANTHROPIC_API_KEY or provider key in your own config may be overriding it)")
		return
	}
	if p.opts.Wire == proxypolicy.WireGemini {
		if _, err := proxypolicy.GeminiUpstream().Match(r); err != nil {
			p.refuse(w, 403, "Unsupported Gemini route or model. Choose Gemini 3.1 Flash-Lite, 3.6 Flash or 3.1 Pro.")
			return
		}
		if b := p.opts.Board; b != nil {
			st := b.Get()
			if st.Balance.Exhausted() || st.Ended {
				p.refuse(w, 403, "Gemini borrowing ended or budget exhausted")
				return
			}
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, proxypolicy.MaxRequestBody+1))
	if err != nil {
		p.refuse(w, http.StatusBadRequest, "agent-lend: could not read the request body")
		return
	}
	if len(body) > proxypolicy.MaxRequestBody {
		p.refuse(w, http.StatusRequestEntityTooLarge, "agent-lend: request body is larger than 32 MiB")
		return
	}
	if p.opts.Agent == "codex" && p.opts.Wire == proxypolicy.WireOpenAI && r.Method == http.MethodPost && r.URL.Path == "/responses" {
		body, err = prepareMeteredCodexBody(body)
		if err != nil {
			p.refuse(w, http.StatusBadRequest, "agent-lend: expected an uncompressed Responses JSON object")
			return
		}
	}

	stream, err := p.openStream(r.Context())
	if err != nil {
		status, msg := http.StatusBadGateway, "the connection to the lender is down"
		var over *LeaseOverError
		var offline *NotConnectedError
		if errors.As(err, &over) {
			status, msg = http.StatusForbidden, over.Error()+". Start a new one with `agent-lend use`"
		} else if errors.As(err, &offline) {
			msg = offline.Error()
		}
		p.refuse(w, status, "agent-lend: "+CleanText(msg, 400))
		return
	}
	defer func() { _ = stream.Close() }()
	stop := context.AfterFunc(r.Context(), func() { _ = stream.Close() })
	defer stop()

	out, err := http.NewRequest(r.Method, "http://lender"+r.URL.RequestURI(), strings.NewReader(string(body)))
	if err != nil {
		p.refuse(w, http.StatusBadRequest, "agent-lend: malformed request")
		return
	}
	out.Header = proxypolicy.RequestHeaders(r.Header)
	out.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if r.Header.Get("Content-Type") == "" {
		out.Header.Del("Content-Type")
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" {
		out.Header.Set("Content-Encoding", ce)
	}
	out.ContentLength = int64(len(body))
	out.Close = true
	if err := out.Write(stream); err != nil {
		p.refuse(w, http.StatusBadGateway, "agent-lend: the connection to the lender dropped while the request was sent. It may have arrived, so agent-lend did not send it again")
		return
	}

	resp, err := http.ReadResponse(bufio.NewReaderSize(stream, 32<<10), out)
	if err != nil {
		p.refuse(w, http.StatusBadGateway, "agent-lend: the lender closed the request (lender outdated, lease ended, or connection lost). It may have been processed, so agent-lend did not send it again")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if p.opts.Wire == proxypolicy.WireGemini && p.opts.Board != nil && resp.StatusCode == 200 {
		p.opts.Board.update(func(st *ProxyStatus) { st.Routed = true })
	}
	p.relayResponse(w, resp)
}

func prepareMeteredCodexBody(body []byte) ([]byte, error) {
	fields, err := proxypolicy.ParseBody(body)
	if err != nil {
		return nil, err
	}
	// The Codex CLI adds installation, session and turn metadata even on
	// custom providers. The metered API needs none of these identifiers.
	delete(fields, "client_metadata")
	if raw, ok := fields["tools"]; ok {
		var tools []json.RawMessage
		if err := json.Unmarshal(raw, &tools); err != nil {
			return nil, err
		}
		kept := tools[:0]
		for _, tool := range tools {
			if !isCodexLocalNamespace(tool) {
				kept = append(kept, tool)
			}
		}
		if len(kept) != len(tools) {
			fields["tools"], err = json.Marshal(kept)
			if err != nil {
				return nil, err
			}
		}
	}
	return json.Marshal(fields)
}

// Codex bundles these CLI-local features as tool namespaces. Drop the whole
// namespace, leaving ordinary function tools and unknown types for preflight.
func isCodexLocalNamespace(tool json.RawMessage) bool {
	fields, err := proxypolicy.ParseBody(tool)
	if err != nil {
		return false
	}
	var kind, name string
	if json.Unmarshal(fields["type"], &kind) != nil || kind != "namespace" || json.Unmarshal(fields["name"], &name) != nil {
		return false
	}
	switch name {
	case "message_user", "multi_agent_v1", "goals":
		return true
	}
	return false
}

func (p *LocalProxy) relayResponse(w http.ResponseWriter, resp *http.Response) {
	kind := resp.Header.Get(protocol.HeaderRefusal)
	var resetsAt time.Time
	if s, err := strconv.ParseInt(resp.Header.Get(protocol.HeaderResetsAt), 10, 64); err == nil && s > 0 {
		resetsAt = time.Unix(s, 0)
	}
	if kind != "" && p.opts.Board != nil {
		p.opts.Board.ApplyRefusal(kind, resetsAt)
	}
	h := w.Header()
	for k, vs := range resp.Header {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Content-Length" || ck == "Transfer-Encoding" || ck == "Connection" || strings.HasPrefix(ck, "X-Agent-Lend-") {
			continue
		}
		h[ck] = vs
	}
	p.mu.Lock()
	// Match the generation routes used by lender accounting. Metadata
	// and failed requests have no expected generation usage.
	path := resp.Request.URL.Path
	generation := kind == "" && resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		resp.Request.Method == http.MethodPost &&
		(path == "/v1/messages" || path == "/responses" || path == "/responses/compact" ||
			p.opts.Agent == proxypolicy.OpenCodeGoProvider && path == "/chat/completions")
	if generation {
		p.stats.Generations++
	}
	p.stats.Requests++
	if kind != "" {
		p.stats.Refused++
	}
	p.mu.Unlock()

	if kind == proxypolicy.RefusalReserve || kind == proxypolicy.RefusalCap {
		// Re-render the lender's message in the borrower's local time.
		wire := proxypolicy.Wire(resp.Header.Get(protocol.HeaderWire))
		if wire == "" {
			wire = p.opts.Wire
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(proxypolicy.ErrorBody(wire, resp.StatusCode, proxypolicy.RefusalMessage(kind, resetsAt, time.Now())))
		return
	}

	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	scan := proxypolicy.NewUsageScanner(resp.Header.Get("Content-Type"))
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = scan.Write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	if !generation {
		return
	}
	scan.Close()
	p.mu.Lock()
	if scan.CompleteUsage() {
		p.stats.Complete++
	}
	p.stats.InputTokens += scan.InputTokens
	p.stats.OutputTokens += scan.OutputTokens
	p.mu.Unlock()
}

func (p *LocalProxy) serveStatus(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(StatusKeyHeader)), []byte(p.statusKey)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var st ProxyStatus
	if p.opts.Board != nil {
		st = p.opts.Board.Get()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}
