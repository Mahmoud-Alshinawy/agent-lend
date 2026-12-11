// Package mcp implements the borrower-side remote MCP server. Claude runs on the
// lender's machine with local tools disabled and calls these tools over a Yamux
// stream; every filesystem, command and network action is checked by internal/gate.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// ServerName is the MCP implementation name advertised to the lender.
const ServerName = "agent-lend-remote"

// Options tunes tool limits. Zero values select the defaults.
type Options struct {
	// Version is advertised in the MCP initialize handshake.
	Version string
	// CommandTimeout is the default run_command timeout (60s).
	CommandTimeout time.Duration
	// ProgressInterval is how often run_command emits progress notifications (5s).
	ProgressInterval time.Duration
	// FetchTimeout caps a whole web_fetch request including redirects (30s).
	FetchTimeout time.Duration
	// MaxJobs caps concurrently running background jobs (16).
	MaxJobs int

	// Test seams: lookupIP replaces DNS for web_fetch; disableRipgrep forces the pure-Go grep.
	lookupIP       ipResolver
	disableRipgrep bool
}

func (o Options) withDefaults() Options {
	if o.Version == "" {
		o.Version = "dev"
	}
	if o.CommandTimeout <= 0 {
		o.CommandTimeout = 60 * time.Second
	}
	if o.ProgressInterval <= 0 {
		o.ProgressInterval = 5 * time.Second
	}
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = 30 * time.Second
	}
	if o.MaxJobs <= 0 {
		o.MaxJobs = 16
	}
	return o
}

// Server is the borrower's remote MCP server.
type Server struct {
	gate *gate.Gate
	opts Options
	jobs *jobManager
	mcp  *mcp.Server
}

// New builds a Server exposing all canonical remote tools, backed by g.
func New(g *gate.Gate, opts Options) (*Server, error) {
	if g == nil {
		return nil, errors.New("mcp: gate is required")
	}
	opts = opts.withDefaults()
	s := &Server{
		gate: g,
		opts: opts,
		jobs: newJobManager(opts.MaxJobs),
	}
	s.mcp = mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Title:   "agent-lend borrower tools",
		Version: opts.Version,
	}, &mcp.ServerOptions{
		Instructions: "Tools run on the borrower's machine. Paths are relative to the project directory " +
			g.ProjectDir() + " unless absolute. Access outside the allowed directories and to credential " +
			"files is blocked; commands and build-file edits may require the borrower's approval.",
	})
	s.registerFSTools()
	s.registerSearchTools()
	s.registerExecTools()
	s.registerWebTools()
	return s, nil
}

// Serve runs one MCP session over rwc (normally a Yamux stream) until the peer
// disconnects or ctx is cancelled.
func (s *Server) Serve(ctx context.Context, rwc io.ReadWriteCloser) error {
	ss, err := s.mcp.Connect(ctx, &mcp.IOTransport{Reader: rwc, Writer: rwc}, nil)
	if err != nil {
		return fmt.Errorf("mcp: connect: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- ss.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = ss.Close()
		err = <-done
	}
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close terminates every background job started through this server.
func (s *Server) Close() error {
	s.jobs.stopAll()
	return nil
}

// ToolNames returns the names of the registered tools in canonical order.
func ToolNames() []string {
	return protocol.CanonicalRemoteTools()
}

// textResult wraps text in a successful tool result.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// toolError converts gate and filesystem errors into guidance the model can act on.
// The SDK reports a returned error as a tool result with IsError set.
func toolError(err error) error {
	switch {
	case errors.Is(err, gate.ErrSensitivePath):
		return fmt.Errorf("%w. This path is on the borrower's protected list (credentials, shell startup files, "+
			"browser profiles, agent-lend state) and cannot be accessed by any tool", err)
	case errors.Is(err, gate.ErrPathOutsideRoots):
		return fmt.Errorf("%w. Only the project directory and directories the borrower passed with --allow "+
			"are reachable; use a path inside them", err)
	case errors.Is(err, gate.ErrDenied):
		return fmt.Errorf("%w. Do not retry the same action; ask the user how to proceed", err)
	case errors.Is(err, gate.ErrApprovalTimedOut):
		return fmt.Errorf("%w. The borrower did not answer the approval prompt; they may be away", err)
	}
	return err
}

func boolPtr(b bool) *bool { return &b }
