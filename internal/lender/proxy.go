package lender

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Proxy-mode timeouts.
const (
	proxyRequestHeaderTimeout = 30 * time.Second
	proxyRequestReadTimeout   = 60 * time.Second
	proxyHeaderTimeout        = 5 * time.Minute
	proxyIdleTimeout          = 5 * time.Minute
	proxyWriteTimeout         = 60 * time.Second
	proxySlotWait             = 30 * time.Second
	proxyCredsTimeout         = 35 * time.Second
	proxyUsagePushInterval    = time.Second
	// proxyMaxHandlers caps StreamAPI handlers across all leases. Only a
	// request for a live lease counts.
	proxyMaxHandlers = 64
	// proxyMaxPeerStreams caps one peer's StreamAPI streams in any phase. It
	// fits four leases at proxypolicy.MaxQueued and leaves half the handlers
	// to other peers.
	proxyMaxPeerStreams = proxyMaxHandlers / 2
	// proxyMaxRequestHeader caps a request line and headers. Agent CLIs send
	// a few KiB.
	proxyMaxRequestHeader = 256 << 10
	proxyRequestBuffer    = 64 << 10
	// proxyBusyWriteTimeout is short because the connection's next streams may
	// have to wait for this one.
	proxyBusyWriteTimeout = 5 * time.Second
)

// apiProxy serves StreamAPI streams: one HTTP request each, forwarded to the
// lease's fixed upstream with the lender's credentials.
type apiProxy struct {
	billers   map[proxypolicy.USDKey]proxypolicy.USDBiller
	d         *Server
	creds     *credStore
	client    *http.Client
	slotWait  time.Duration
	idleLimit time.Duration

	// handlers bounds concurrent StreamAPI handlers lender-wide.
	handlers chan struct{}
	// One subscription request at a time across all OpenCode Go leases.
	goSlot           chan struct{}
	lastGoUsage      openCodeGoUsage // guarded by goSlot
	goAccount        string          // guarded by goSlot
	goBillingBlocked atomic.Bool
	// admitHook, when set (tests), sees a lease's admitted count after
	// each admission.
	admitHook func(leaseID string, admitted int)

	mu             sync.Mutex
	leases         map[string]*proxyLease
	peerStreams    map[string]int
	lastCodexRead  time.Time
	liveProbes     bool
	claudeUsageURL string
	usageProbes    map[string]*usageProbe
	// planEnded is closed when a plan generation of the account ends.
	planEnded map[string]chan struct{}
}

type proxyLease struct {
	sem chan struct{}
	// admitted counts requests past the lease check (reading their body,
	// queued or in flight); at most proxypolicy.MaxQueued.
	admitted int
	active   map[*proxyCall]struct{}
	lastPush time.Time
	pushWait bool
}

// proxyCall is one in-flight stream, closable on revoke or expiry.
type proxyCall struct {
	stream net.Conn
	cancel context.CancelFunc
	// running is set once the call holds a slot; until then an ending lease
	// answers it with a refusal rather than a cut stream.
	running bool
}

func newAPIProxy(d *Server, rt http.RoundTripper) *apiProxy {
	live := rt == nil
	if rt == nil {
		rt = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: proxyHeaderTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   8,
		}
	}
	cfg := d.cfg
	creds := newCredStore(d.credentialsDir, cfg.ClaudeBinary, cfg.CodexBinary, cfg.OpenCodeBinary, d.spkiPin, d.logf)
	creds.run = runRefreshCmd(creds.env)
	claudeUsageURL := ""
	if live {
		claudeUsageURL = defaultClaudeUsageURL
	}
	return &apiProxy{
		d:     d,
		creds: creds,
		client: &http.Client{
			Transport: rt,
			// Never follow redirects: the host is fixed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		slotWait:       proxySlotWait,
		idleLimit:      proxyIdleTimeout,
		leases:         map[string]*proxyLease{},
		peerStreams:    map[string]int{},
		handlers:       make(chan struct{}, proxyMaxHandlers),
		goSlot:         make(chan struct{}, 1),
		liveProbes:     live,
		claudeUsageURL: claudeUsageURL,
	}
}

func (p *apiProxy) lease(id string, limit int) *proxyLease {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.leases[id]
	if pl == nil {
		pl = &proxyLease{sem: make(chan struct{}, limit), active: map[*proxyCall]struct{}{}}
		p.leases[id] = pl
	}
	return pl
}

// closeLease cuts every in-flight stream of a lease (revoke, expiry, release)
// and wakes its queued requests, which refuse themselves.
func (p *apiProxy) closeLease(id string) {
	p.mu.Lock()
	pl := p.leases[id]
	delete(p.leases, id)
	var running []*proxyCall
	if pl != nil {
		for c := range pl.active {
			c.cancel()
			if c.running {
				running = append(running, c)
			}
		}
	}
	p.mu.Unlock()
	for _, c := range running {
		_ = c.stream.Close()
	}
}

// cutAccount stops every request of the account's plan leases except call. The
// leases stay: queued requests see their new state.
func (p *apiProxy) cutAccount(agent string, call *proxyCall) {
	var running []*proxyCall
	for _, rec := range p.d.quota.ListLeases() {
		if rec.IsTerminal() || rec.Balance.Version != 0 || leaseAgent(&rec) != agent {
			continue
		}
		p.mu.Lock()
		if pl := p.leases[rec.ID]; pl != nil {
			for c := range pl.active {
				if c == call {
					continue
				}
				c.cancel()
				if c.running {
					running = append(running, c)
				}
			}
		}
		p.mu.Unlock()
	}
	for _, c := range running {
		_ = c.stream.Close()
	}
}

// observeCredits records what a response says about paid credits. It reports
// true if they are being charged without the lender's consent, after stopping
// the account's other requests.
func (p *apiProxy) observeCredits(agent, model string, c proxypolicy.Credits, startedAt time.Time, call *proxyCall) bool {
	if c == proxypolicy.CreditsUnknown {
		return false
	}
	p.d.syncCreditsPolicy()
	p.d.quota.ObserveCredits(agent, c, startedAt)
	if c != proxypolicy.CreditsInUse || !p.d.quota.CreditsBlock(agent) {
		return false
	}
	if model != "" {
		p.d.quota.noteCharged(agent, model)
	}
	p.d.logf("proxy: a borrowed request was charged to the paid %s credits; stopped the account's leases", agent)
	p.cutAccount(agent, call)
	return true
}

func responseCredits(up proxypolicy.Upstream, resp *http.Response, receivedAt time.Time) proxypolicy.Credits {
	switch up.Agent {
	case "claude":
		return proxypolicy.ParseClaudeCredits(resp.Header)
	case "codex":
		served := resp.StatusCode >= 200 && resp.StatusCode < 300
		return proxypolicy.CodexCreditsCharged(proxypolicy.ParseCodexCredits(resp.Header), proxypolicy.ParseCodexHeaders(resp.Header, receivedAt), served)
	}
	return proxypolicy.CreditsUnknown
}

// enterGeneration admits a generation on the account. Close to a plan limit they
// run one at a time: parallel requests of all leases could pass it together
// before the first reports its usage. The caller must call leave with what the
// generation used. Without leave, the refusal says why, unless ctx ended.
func (p *apiProxy) enterGeneration(ctx context.Context, agent string, r planRequest) (leave func(used float64), _ refusal) {
	timer := time.NewTimer(p.slotWait)
	defer timer.Stop()
	// Without live probes (tests) there is nobody to ask.
	asked := !p.liveProbes
	settled := false // asked once more after an ended request
	deadline := time.Now().Add(p.slotWait)
	for {
		p.mu.Lock()
		if p.planEnded == nil {
			p.planEnded = map[string]chan struct{}{}
		}
		if p.planEnded[agent] == nil {
			p.planEnded[agent] = make(chan struct{})
		}
		ended := p.planEnded[agent]
		hold, a := p.d.quota.beginPlan(agent, r, asked, p.liveProbes)
		p.mu.Unlock()
		if hold != nil {
			return func(used float64) {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.d.quota.endPlan(hold, used)
				close(p.planEnded[agent])
				p.planEnded[agent] = make(chan struct{})
			}, refusal{}
		}
		no := refusal{status: http.StatusTooManyRequests, kind: a.kind, message: "agent-lend: " + a.message, resetsAt: a.resetsAt}
		if !a.readAt.IsZero() {
			a.readAt = p.nextUsageReading(agent, a.readAt)
			no.retry = max(time.Second, a.readAt.Sub(p.d.quota.now()))
			no.message = fmt.Sprintf("agent-lend: an earlier request that just ended may have used most of what is left of the lender's plan; try again in %d seconds", int(math.Ceil(no.retry.Seconds())))
		}
		if a.message == "" {
			no.message = proxypolicy.RefusalMessage(a.kind, a.resetsAt, time.Now())
		}
		switch {
		case a.state == planBusy:
			select {
			case <-ended:
				asked, settled = !p.liveProbes, false // that one's usage may need a new reading
			case <-timer.C:
				return nil, no
			case <-ctx.Done():
				return nil, no
			}
		case a.state == planStop:
			return nil, no
		case !a.readAt.IsZero() && p.liveProbes && !settled:
			// A reading soon after the request ended settles it. Waiting for
			// one beats refusing the prompt that follows a cancelled one.
			if !p.waitUntil(ctx, a.readAt, timer.C, deadline) {
				return nil, no
			}
			p.probeUsageSince(ctx, agent, a.readAt)
			asked, settled = true, true
		case asked:
			return nil, no
		default:
			p.probeAccountUsage(ctx, agent)
			asked = true
		}
	}
}

// waitUntil waits until the clock shows at. It gives up at once if the deadline
// comes first.
func (p *apiProxy) waitUntil(ctx context.Context, at time.Time, expired <-chan time.Time, deadline time.Time) bool {
	if at.Sub(p.d.quota.now()) > time.Until(deadline) {
		return false
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for p.d.quota.now().Before(at) {
		select {
		case <-tick.C:
		case <-expired:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// upstreamFor resolves the fixed upstream of a lease.
func (p *apiProxy) upstreamFor(rec LeaseRecord) (proxypolicy.Upstream, error) {
	switch leaseAgent(&rec) {
	case "claude":
		return proxypolicy.ClaudeUpstream(), nil
	case "codex":
		return proxypolicy.CodexUpstream(), nil
	case "agy":
		return proxypolicy.GeminiUpstream(), nil
	case "opencode":
		if strings.EqualFold(strings.TrimSpace(rec.Provider), proxypolicy.OpenCodeGoProvider) {
			return proxypolicy.Upstream{}, errors.New("OpenCode Go requires a subscription lease")
		}
		if strings.EqualFold(strings.TrimSpace(rec.Provider), proxypolicy.OpenCodeConsoleProvider) &&
			(rec.Mode != protocol.ModeProxy || !verifiedProvider(p.d.policyConfig(), rec.Provider)) {
			return proxypolicy.Upstream{}, errors.New("OpenCode Console paid API lending requires explicit opt-in and proxy mode")
		}
		return proxypolicy.OpenCodeUpstream(rec.Provider, nil)
	case openCodeGo:
		if rec.Provider != proxypolicy.OpenCodeGoProvider || rec.Mode != protocol.ModeProxy || rec.Balance != (protocol.Balance{}) || rec.MaxUSD != 0 || rec.MaxTokens != 0 {
			return proxypolicy.Upstream{}, errors.New("invalid OpenCode Go subscription lease")
		}
		if !p.d.policyConfig().OpenCodeGoEnabled {
			return proxypolicy.Upstream{}, errors.New(reasonOpenCodeGoOff)
		}
		return proxypolicy.OpenCodeUpstream(proxypolicy.OpenCodeGoProvider, nil)
	}
	return proxypolicy.Upstream{}, fmt.Errorf("%s can't be lent in proxy mode", rec.Agent)
}

// refusal is a lender-made response.
type refusal struct {
	status   int
	kind     string
	message  string
	resetsAt time.Time
	retry    time.Duration // 0 for the default
}

func (r refusal) write(w io.Writer, wire proxypolicy.Wire) {
	body := proxypolicy.ErrorBody(wire, r.status, r.message)
	var b bytes.Buffer
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", r.status, http.StatusText(r.status))
	fmt.Fprintf(&b, "Content-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n", len(body))
	fmt.Fprintf(&b, "%s: %s\r\n%s: %s\r\n", protocol.HeaderRefusal, r.kind, protocol.HeaderWire, wire)
	if r.status == http.StatusTooManyRequests {
		retry := 30
		if r.retry > 0 {
			retry = int(math.Ceil(r.retry.Seconds()))
		}
		if !r.resetsAt.IsZero() {
			fmt.Fprintf(&b, "%s: %d\r\n", protocol.HeaderResetsAt, r.resetsAt.Unix())
			if s := int(time.Until(r.resetsAt).Seconds()); s > retry {
				retry = s
			}
		}
		// Stainless SDKs (Claude Code) honour x-should-retry.
		fmt.Fprintf(&b, "Retry-After: %d\r\nX-Should-Retry: false\r\n", retry)
	}
	b.WriteString("\r\n")
	b.Write(body)
	_, _ = w.Write(b.Bytes())
}

// startStream serves a peer's StreamAPI stream in the background. A peer at
// its limit is refused right here. The caller waits for that write, and holds
// one of its connection's few unidentified streams meanwhile.
func (p *apiProxy) startStream(pc *peerConn, stream net.Conn, leaseID string) {
	id := pc.peer.ID
	p.mu.Lock()
	busy := p.peerStreams[id] >= proxyMaxPeerStreams
	if !busy {
		p.peerStreams[id]++
	}
	p.mu.Unlock()
	if busy {
		_ = stream.SetWriteDeadline(time.Now().Add(proxyBusyWriteTimeout))
		refusal{status: http.StatusServiceUnavailable, kind: proxypolicy.RefusalBusy, message: fmt.Sprintf("agent-lend: too many requests open at once (at most %d); try again", proxyMaxPeerStreams)}.write(stream, proxypolicy.WireAnthropic)
		_ = stream.Close()
		return
	}
	p.d.wg.Add(1)
	go func() {
		defer p.d.wg.Done()
		defer func() {
			p.mu.Lock()
			if p.peerStreams[id]--; p.peerStreams[id] == 0 {
				delete(p.peerStreams, id)
			}
			p.mu.Unlock()
		}()
		p.serveStream(pc.peer, stream, leaseID)
	}()
}

var errRequestHeader = errors.New("request headers are too large")

// headerLimiter bounds what is read until the headers are parsed. left < 0
// means no limit, for the body.
type headerLimiter struct {
	r    io.Reader
	left int
}

func (l *headerLimiter) Read(b []byte) (int, error) {
	if l.left < 0 {
		return l.r.Read(b)
	}
	if l.left == 0 {
		return 0, errRequestHeader
	}
	n, err := l.r.Read(b[:min(len(b), l.left)])
	l.left -= n
	return n, err
}

// readRequest reads the request line and headers within a size and time
// limit. The body has its own limits, applied once the lease is known.
func readRequest(stream net.Conn) (*http.Request, error) {
	_ = stream.SetReadDeadline(time.Now().Add(proxyRequestHeaderTimeout))
	// The buffer may read ahead into the body.
	lim := &headerLimiter{r: stream, left: proxyMaxRequestHeader + proxyRequestBuffer}
	req, err := http.ReadRequest(bufio.NewReaderSize(lim, proxyRequestBuffer))
	if lim.left == 0 && err != nil {
		return nil, errRequestHeader
	}
	lim.left = -1
	_ = stream.SetReadDeadline(time.Now().Add(proxyRequestReadTimeout))
	return req, err
}

func (p *apiProxy) serveStream(peer config.Peer, stream net.Conn, leaseID string) {
	defer func() { _ = stream.Close() }()
	start := time.Now()
	wire := proxypolicy.WireAnthropic
	logLine := func(method, path string, status int, n int64, model string) {
		path = safePath(path)
		p.d.logf("proxy: peer=%s lease=%s %s %s -> %d %dB %s model=%q", peer.Name, leaseID, method, path, status, n, time.Since(start).Round(time.Millisecond), model)
	}
	req, err := readRequest(stream)
	if err != nil {
		r := refusal{status: http.StatusBadRequest, kind: proxypolicy.RefusalForbidden, message: "agent-lend: malformed request"}
		if errors.Is(err, errRequestHeader) {
			r.status, r.message = http.StatusRequestHeaderFieldsTooLarge, "agent-lend: "+err.Error()
		}
		_ = stream.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
		r.write(stream, wire)
		logLine("-", "-", r.status, 0, "")
		return
	}
	method, path := req.Method, req.URL.Path
	refuse := func(r refusal) {
		_ = stream.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
		r.write(stream, wire)
		logLine(method, path, r.status, 0, "")
	}

	rec, ok := p.d.quota.GetLease(leaseID)
	if !p.d.isPeerActive(peer.ID) {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalEnded, message: "peer access has been revoked"})
		return
	}
	if !ok || rec.PeerID != peer.ID || rec.Mode != protocol.ModeProxy {
		refuse(refusal{status: 403, kind: proxypolicy.RefusalForbidden, message: "not authorized for this lease"})
		return
	}
	if rec.Agent == "agy" {
		wire = proxypolicy.WireGemini
	}
	if rec.Agent == openCodeGo {
		wire = proxypolicy.WireOpenAI
	}
	if rec.Balance.Exhausted() {
		refuse(refusal{status: 402, kind: proxypolicy.RefusalEnded, message: exhaustedMessage(rec.Balance)})
		return
	}
	if rec.IsTerminal() {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalEnded, message: "agent-lend: this is not an active proxy lease of yours"})
		return
	}
	// Shared slots are only for live leases: a peer without one must not be
	// able to hold them.
	select {
	case p.handlers <- struct{}{}:
		defer func() { <-p.handlers }()
	default:
		refuse(refusal{status: http.StatusServiceUnavailable, kind: proxypolicy.RefusalBusy, message: "agent-lend: the lender is handling too many requests; try again"})
		return
	}
	// Admit before reading the body, so one lease can't fill the lender's
	// memory with bodies.
	limit := proxypolicy.MaxInFlight
	// Avoid a background title request competing with generation for a
	// small lease's one affordable full-context hold.
	if rec.Agent == "agy" || rec.Agent == openCodeGo || rec.MaxTokens > 0 {
		limit = 1
	}
	pl := p.lease(leaseID, limit)
	p.mu.Lock()
	if pl.admitted >= proxypolicy.MaxQueued {
		p.mu.Unlock()
		refuse(refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalBusy, message: fmt.Sprintf("agent-lend: too many requests queued on this lease (at most %d); try again", proxypolicy.MaxQueued)})
		return
	}
	pl.admitted++
	admitted, hook := pl.admitted, p.admitHook
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		pl.admitted--
		p.mu.Unlock()
	}()
	if hook != nil {
		hook(leaseID, admitted)
	}
	up, err := p.upstreamFor(rec)
	if err != nil {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: " + err.Error()})
		return
	}
	wire = up.Wire
	rt, err := up.Match(req)
	if err != nil {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: fmt.Sprintf("agent-lend: %s %s is not allowed through the lender", method, safePath(path))})
		return
	}
	if ce := strings.TrimSpace(req.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		refuse(refusal{status: http.StatusUnsupportedMediaType, kind: proxypolicy.RefusalModel, message: "agent-lend: compressed request bodies are not supported"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, proxypolicy.MaxRequestBody+1))
	if err != nil {
		refuse(refusal{status: http.StatusBadRequest, kind: proxypolicy.RefusalModel, message: "agent-lend: could not read the request body"})
		return
	}
	if len(body) > proxypolicy.MaxRequestBody {
		refuse(refusal{status: http.StatusRequestEntityTooLarge, kind: proxypolicy.RefusalModel, message: "agent-lend: request body is larger than 32 MiB"})
		return
	}
	_ = stream.SetReadDeadline(time.Time{})

	model := ""
	if rt.Model {
		// One strict parse: the model checked is the model forwarded, and
		// only the re-encoded body goes upstream.
		if up.Wire == proxypolicy.WireGemini {
			model = proxypolicy.GeminiModel(rt.Path) // strict body validation in GeminiBiller
		} else {
			model, body, err = proxypolicy.PrepareBody(up.Wire, body, p.creds.identity(), true)
		}
		if err != nil {
			refuse(refusal{status: http.StatusBadRequest, kind: proxypolicy.RefusalModel, message: "agent-lend: " + err.Error()})
			return
		}
		if !modelAllowed(p.d.cfg.AllowedModels, model) {
			refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalModel, message: fmt.Sprintf("agent-lend: the lender doesn't allow model %q (allowed: %s)", truncateUTF8(model, 80), strings.Join(p.d.cfg.AllowedModels, ", "))})
			return
		}
		if rec.Agent == openCodeGo && rec.Model != "" && model != rec.Model {
			refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalModel, message: "this OpenCode Go lease only allows " + rec.Model})
			return
		}
		if up.Wire != proxypolicy.WireGemini { // GeminiBiller accepts known fields only
			limits := p.requestLimits(rec, up)
			if limits.Models != nil {
				err = limits.Models(model)
			}
			if err == nil {
				body, err = limits.Apply(body)
			}
			if err != nil {
				refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalModel, message: "agent-lend: " + err.Error()})
				return
			}
		}
		if rec.Agent == openCodeGo {
			body, err = prepareOpenCodeGoStream(rt.Path, body)
			if err != nil {
				refuse(refusal{status: http.StatusBadRequest, kind: proxypolicy.RefusalModel, message: err.Error()})
				return
			}
		}
	} else if req.Method != http.MethodGet && req.Method != http.MethodHead {
		body = nil
	}

	// Register before waiting so a revoke reaches queued requests too.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	call := &proxyCall{stream: stream, cancel: cancel}
	p.mu.Lock()
	pl.active[call] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(pl.active, call)
		p.mu.Unlock()
	}()

	generation := rt.Path == "/responses" || rt.Path == "/responses/compact" || rt.Path == "/v1/messages"
	if rec.Balance.Version == 0 && hasUsageCredits(leaseAgent(&rec)) && (generation || rec.PauseCause == PauseUsageCredits) {
		p.d.syncCreditsPolicy()
		p.refreshCredits(ctx, leaseAgent(&rec), freshReadingAge)
	}
	if r, blocked := p.admit(leaseID); blocked {
		// The triggering request remains refused, even on a successful
		// read. A retry must pass all admission and accounting checks.
		if r.status == http.StatusTooManyRequests && r.resetsAt.IsZero() && r.kind != proxypolicy.RefusalCredits && rec.Agent == "codex" &&
			(rt.Path == "/responses" || (rt.Path == "/models" && len(body) == 0)) {
			r.message = p.recoverCodexQuota(ctx, leaseID)
		}
		refuse(r)
		return
	}
	timer := time.NewTimer(p.slotWait)
	select {
	case pl.sem <- struct{}{}:
		timer.Stop()
	case <-timer.C:
		refuse(refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalBusy, message: fmt.Sprintf("agent-lend: in-flight request limit reached (%d); try again", limit)})
		return
	case <-ctx.Done():
		timer.Stop()
		if r, blocked := p.admit(leaseID); blocked {
			refuse(r)
		}
		return
	}
	defer func() { <-pl.sem }()
	// What this generation used, for the account's plan: nothing until sent.
	planUsed := 0.0
	var plan planRequest
	if generation && rec.Balance.Version == 0 && hasUsageCredits(leaseAgent(&rec)) {
		// No reading brings back a used-up week. Other problems may end with
		// the one that enterGeneration asks for.
		latest, _ := p.d.quota.GetLease(leaseID)
		if msg := p.d.quota.proxyQuotaProblem(latest); msg != "" && p.d.quota.weeklyUsed(up.Agent) >= p.d.quota.weeklyStop(up.Agent) {
			refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: " + msg})
			return
		}
		plan = newPlanRequest(up.Agent, p.creds.planName(up.Agent), model, body)
		leave, r := p.enterGeneration(ctx, up.Agent, plan)
		if leave == nil && ctx.Err() == nil {
			refuse(r)
			return
		}
		if leave != nil {
			defer func() { leave(planUsed) }()
		}
	}
	// The lease may have paused or ended while we queued.
	if r, blocked := p.admit(leaseID); blocked {
		refuse(r)
		return
	}
	if ctx.Err() != nil {
		return // cut, and already allowed again
	}
	p.mu.Lock()
	call.running = true
	p.mu.Unlock()

	if rec.Agent == openCodeGo {
		p.serveOpenCodeGo(ctx, stream, rec, up, rt, req, body, model, refuse, logLine)
		return
	}
	if rec.Balance.Version != 0 || protocol.UsesUSD(rec.Agent, rec.Mode) {
		p.serveUSD(ctx, stream, rec, up, rt, model, body)
		return
	}
	limited := generation && rec.MaxTokens > 0
	if generation {
		latest, _ := p.d.quota.GetLease(leaseID)
		if msg := p.d.quota.proxyQuotaProblem(latest); msg != "" {
			refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: " + msg})
			return
		}
		if limited {
			if rt.Path != "/responses" {
				err = errors.New("cannot bound this request on a token-limited lease. Start a fresh conversation without compaction")
			} else {
				body, err = limitTokenRequest(latest, dropWebSearch(body))
			}
			if err == nil {
				err = p.d.quota.beginTokenRequest(leaseID)
			}
			if err != nil {
				refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: " + err.Error()})
				return
			}
		}
	}
	if limited {
		p.pushUsage(leaseID)
	}
	startedAt := p.d.quota.now()
	planUsed = plan.need // until the reply says less
	resp, secrets, err := p.forward(ctx, up, rt, req, body, model)
	if err != nil {
		planUsed = plan.used(http.StatusBadGateway, nil, p.d.quota.now().Sub(startedAt))
		var r refusal
		if errors.As(err, &r) {
			planUsed = 0
			if limited {
				p.cancelTokenRequest(leaseID)
			}
			refuse(r)
		} else {
			if limited {
				p.d.quota.unconfirmedTokenRequest(leaseID)
				p.pushUsage(leaseID)
			}
			refuse(refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalUpstream, message: "agent-lend: the lender could not reach the upstream API"})
		}
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// A relative reset is measured from header receipt, not the end of a
	// potentially long response stream.
	receivedAt := p.d.quota.now()
	if up.Agent == "claude" {
		p.d.quota.observeModelLimits(up.Agent, proxypolicy.ParseClaudeModelHeaders(resp.Header), startedAt, false)
	}
	charged := ""
	if generation {
		charged = model
	}
	if p.observeCredits(up.Agent, charged, responseCredits(up, resp, receivedAt), startedAt, call) {
		cancel()
		if limited {
			p.d.quota.unconfirmedTokenRequest(leaseID)
		}
		p.account(leaseID, up, resp, nil, startedAt, receivedAt, false, 0)
		p.pushUsage(leaseID)
		refuse(refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalCredits, message: creditsRefusal(up.Agent)})
		return
	}
	n, scan := p.relay(ctx, stream, resp, secrets)
	planUsed = plan.used(resp.StatusCode, scan, p.d.quota.now().Sub(startedAt))
	if scan != nil && up.Agent == "codex" {
		served := resp.StatusCode >= 200 && resp.StatusCode < 300
		p.observeCredits(up.Agent, charged, proxypolicy.CodexCreditsCharged(scan.CodexCredits, scan.CodexWindows, served), startedAt, call)
	}
	logLine(method, path, resp.StatusCode, n, model)
	if limited && resp.StatusCode >= 300 {
		// Only explicit rejections release the hold. A timeout or
		// upstream failure does not establish whether generation ran.
		switch resp.StatusCode {
		case 400, 401, 403, 404, 405, 413, 415, 422, 429:
			p.cancelTokenRequest(leaseID)
		default:
			p.d.quota.unconfirmedTokenRequest(leaseID)
			p.pushUsage(leaseID)
		}
	}
	p.account(leaseID, up, resp, scan, startedAt, receivedAt, generation && resp.StatusCode >= 200 && resp.StatusCode < 300, plan.measured(up.Agent, scan))
}

// requestLimits is what a lease may ask for beyond its main model. Codex's
// service_tier passes: a ChatGPT plan's own allowance pays for Fast, at a
// higher rate, so the lease's caps and the lender's reserve already cover it.
func (p *apiProxy) requestLimits(rec LeaseRecord, up proxypolicy.Upstream) proxypolicy.RequestLimits {
	allowed := p.d.cfg.AllowedModels
	pinned := ""
	if rec.Agent == openCodeGo {
		pinned = rec.Model
	}
	l := proxypolicy.RequestLimits{
		ListedModels: len(allowed) > 0 || pinned != "",
		ClaudePlan:   up.Agent == "claude",
	}
	plan := ""
	if l.ClaudePlan {
		plan = p.creds.claudePlan()
	}
	if !l.ListedModels && !l.ClaudePlan {
		return l
	}
	l.Models = func(model string) error {
		if pinned != "" && model != pinned {
			return errors.New("this OpenCode Go lease only allows " + pinned)
		}
		if len(allowed) > 0 && !modelAllowed(allowed, model) {
			return fmt.Errorf("the lender doesn't allow model %q, which this request also names (allowed: %s)", truncateUTF8(model, 80), strings.Join(allowed, ", "))
		}
		if l.ClaudePlan {
			return proxypolicy.ClaudePlanModel(plan, model, len(allowed) > 0)
		}
		return nil
	}
	return l
}

// admit decides whether a new request may start now.
func (p *apiProxy) admit(leaseID string) (refusal, bool) {
	p.d.quota.CheckTimers()
	rec, ok := p.d.quota.GetLease(leaseID)
	if !ok || rec.IsTerminal() {
		return refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalEnded, message: "agent-lend: the lease has ended"}, true
	}
	if rec.ExpiresAt != nil && !time.Now().Before(*rec.ExpiresAt) {
		return refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalEnded, message: "agent-lend: the lease has expired"}, true
	}
	if rec.State == protocol.LeasePaused {
		if rec.PauseCause == PauseUsageCredits {
			return refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalCredits, message: creditsRefusal(leaseAgent(&rec))}, true
		}
		kind := proxypolicy.RefusalReserve
		if rec.PauseCause == PauseFiveHourBurst {
			kind = proxypolicy.RefusalCap
		}
		return refusal{status: http.StatusTooManyRequests, kind: kind, message: proxypolicy.RefusalMessage(kind, rec.FiveHourResetsAt, time.Now()), resetsAt: rec.FiveHourResetsAt}, true
	}
	return refusal{}, false
}

func creditsRefusal(agent string) string {
	return "agent-lend: paused because " + creditsInUseReason(agent) + "; resumes once its limits have reset"
}

func (r refusal) Error() string { return r.message }

// forward sends the request upstream with fresh lender credentials. A 401
// triggers one login refresh and, if the token changed, one retry.
func (p *apiProxy) forward(ctx context.Context, up proxypolicy.Upstream, rt proxypolicy.Route, in *http.Request, body []byte, model string) (*http.Response, []string, error) {
	loginErr := refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalLogin, message: fmt.Sprintf("agent-lend: the lender's %s login needs attention", up.Agent)}
	for attempt := 0; ; attempt++ {
		cctx, ccancel := context.WithTimeout(ctx, proxyCredsTimeout)
		cr, err := p.creds.get(cctx, up)
		ccancel()
		if err != nil {
			p.d.logf("proxy: %s credentials: %v", up.Agent, err)
			return nil, nil, loginErr
		}
		out, err := http.NewRequestWithContext(ctx, in.Method, up.Target(rt, in.URL.RawQuery).String(), bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		out.Header = proxypolicy.RequestHeaders(in.Header)
		proxypolicy.RewriteHeaders(up.Wire, out.Header, p.creds.identity())
		for k, v := range cr.headers {
			out.Header.Set(k, v)
		}
		if up.Agent == "claude" {
			betas := proxypolicy.ClaudePlanBetas(out.Header.Values("Anthropic-Beta"), cr.plan, model)
			out.Header.Set("Anthropic-Beta", addBeta(betas, "oauth-2025-04-20"))
		}
		out.ContentLength = int64(len(body))
		if body == nil {
			out.Body = http.NoBody
		}
		resp, err := p.client.Do(out)
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && (up.Agent == "claude" || up.Agent == "codex") {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			before := cr.secrets[0]
			p.creds.refresh(ctx, up.Agent)
			if after, err := p.creds.get(ctx, up); err == nil && len(after.secrets) > 0 && after.secrets[0] != before {
				continue
			}
			return nil, nil, loginErr
		}
		return resp, cr.secrets, nil
	}
}

func addBeta(have, want string) string {
	for _, b := range strings.Split(have, ",") {
		if strings.TrimSpace(b) == want {
			return have
		}
	}
	if strings.TrimSpace(have) == "" {
		return want
	}
	return have + "," + want
}

// relay streams the upstream response to the borrower as HTTP/1.1 chunked,
// flushing every read, scrubbing lender secrets, and reading usage as it
// passes. It returns the body bytes relayed.
func (p *apiProxy) relay(ctx context.Context, stream net.Conn, resp *http.Response, secrets []string) (int64, *proxypolicy.UsageScanner) {
	h := proxypolicy.ResponseHeaders(resp.Header)
	proxypolicy.ScrubHeaders(h, secrets...)
	h.Set("Transfer-Encoding", "chunked")
	h.Del("Connection")
	var head bytes.Buffer
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	_ = h.Write(&head)
	head.WriteString("Connection: close\r\n\r\n")
	_ = stream.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
	if _, err := stream.Write(head.Bytes()); err != nil {
		return 0, nil
	}

	scan := proxypolicy.NewUsageScanner(resp.Header.Get("Content-Type"))
	cw := httputil.NewChunkedWriter(&deadlineWriter{c: stream})
	scrub := proxypolicy.NewScrubber(cw, secrets...)

	// Idle timeout: no upstream bytes for idleLimit cancels the request.
	idle := time.AfterFunc(p.idleLimit, func() { _ = resp.Body.Close() })
	defer idle.Stop()
	var n int64
	buf := make([]byte, 32<<10)
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			idle.Reset(p.idleLimit)
			_, _ = scan.Write(buf[:k])
			if _, werr := scrub.Write(buf[:k]); werr != nil {
				return n, scan
			}
			scrub.Flush()
			n += int64(k)
		}
		if rerr != nil {
			break
		}
		if ctx.Err() != nil {
			return n, scan
		}
	}
	scan.Close()
	if scrub.Close() == nil && cw.Close() == nil {
		_ = stream.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
		_, _ = io.WriteString(stream, "\r\n")
	}
	return n, scan
}

type deadlineWriter struct{ c net.Conn }

func (w *deadlineWriter) Write(b []byte) (int, error) {
	_ = w.c.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
	return w.c.Write(b)
}

// account feeds the response into the quota engine and pushes lease.usage.
func (p *apiProxy) account(leaseID string, up proxypolicy.Upstream, resp *http.Response, scan *proxypolicy.UsageScanner, startedAt, receivedAt time.Time, generation bool, pct float64) {
	var win proxypolicy.Windows
	switch up.Wire {
	case proxypolicy.WireAnthropic:
		if up.Agent == "claude" {
			win = proxypolicy.ParseClaudeHeaders(resp.Header)
		}
	case proxypolicy.WireCodex:
		win = proxypolicy.ParseCodexHeaders(resp.Header, receivedAt)
		if scan != nil {
			if w := scan.CodexWindows.FiveHour; w != nil {
				win.FiveHour = w
			}
			if w := scan.CodexWindows.SevenDay; w != nil {
				win.SevenDay = w
			}
		}
	}
	if !generation && win.Empty() {
		return
	}
	u := subscriptionResponseUsage(scan, generation)
	u.windows, u.startedAt, u.pct = win, startedAt, pct
	if _, err := p.d.quota.ingestProxy(leaseID, u); err != nil && !errors.Is(err, ErrLeaseNotFound) {
		if generation {
			p.d.quota.unconfirmedTokenRequest(leaseID)
		}
		p.d.logf("proxy: quota update for lease %s: %v", leaseID, err)
	}
	p.pushUsage(leaseID)
}

func subscriptionResponseUsage(scan *proxypolicy.UsageScanner, generation bool) proxyUsage {
	u := proxyUsage{generation: generation}
	if generation {
		u.usage.Requests = 1
		if !scan.CompleteUsage() {
			u.usage.Incomplete = 1
		}
		if scan != nil {
			u.deltaInput, u.deltaOutput = scan.InputTokens, scan.OutputTokens
			u.usage.Input, u.usage.Output = u.deltaInput, u.deltaOutput
			u.usage.Cached, u.usage.CacheWrite, u.usage.Reasoning = scan.CachedInputTokens, scan.CacheWriteTokens, scan.ReasoningTokens
		}
	}
	return u
}

func (p *apiProxy) cancelTokenRequest(id string) {
	if err := p.d.quota.cancelTokenRequest(id); err != nil {
		p.d.logf("proxy: release token reservation for %s: %v", id, err)
	}
	p.pushUsage(id)
}

// pushUsage sends lease.usage at most once a second per lease, with one
// trailing push for updates that arrive in between.
func (p *apiProxy) pushUsage(leaseID string) {
	p.mu.Lock()
	pl := p.leases[leaseID]
	if pl == nil {
		p.mu.Unlock()
		return
	}
	wait := proxyUsagePushInterval - time.Since(pl.lastPush)
	if wait > 0 {
		if !pl.pushWait {
			pl.pushWait = true
			time.AfterFunc(wait, func() {
				p.mu.Lock()
				pl.pushWait = false
				p.mu.Unlock()
				p.pushUsage(leaseID)
			})
		}
		p.mu.Unlock()
		return
	}
	pl.lastPush = time.Now()
	p.mu.Unlock()
	rec, ok := p.d.quota.GetLease(leaseID)
	if !ok {
		return
	}
	p.d.notifyPeer(rec.PeerID, protocol.MsgLeaseUsage, p.d.proxyLeaseStatus(rec))
}

// proxyLeaseStatus is leaseStatus with the lease agent's own 5h window.
func (d *Server) proxyLeaseStatus(rec LeaseRecord) protocol.LeaseStatus {
	st := d.leaseStatus(rec)
	st.Mode = rec.Mode
	if rec.Balance.Version != 0 {
		return st
	}
	r := d.quota.AgentReading(leaseAgent(&rec), freshReadingAge)
	st.FiveHourUtilization = 0
	if w := r.FiveHour; w != nil && rec.MissingFiveHour < 2 {
		st.FiveHourKnown = true
		st.FiveHourUtilization = w.UsedPct
		if rec.PauseCause != PauseUsageCredits { // borrowers show it as the resume time
			st.FiveHourResetsAt = timePtr(w.ResetsAt)
		}
	}
	if w := r.SevenDay; w != nil && rec.MissingWeekly < 2 {
		st.WeeklyKnown = true
		st.WeeklyResetsAt = timePtr(w.ResetsAt)
	}
	return st
}

// safePath keeps a refused path printable and short for the message.
func safePath(p string) string {
	p = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, p)
	if len(p) > 120 {
		p = p[:120] + "…"
	}
	return strconv.Quote(p)[1 : len(strconv.Quote(p))-1]
}
