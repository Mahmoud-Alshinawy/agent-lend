package protocol

// Lease modes.
const (
	// ModeProxy: the borrower runs the real agent CLI locally and its API
	// requests are tunnelled over StreamAPI to the lender, which adds its
	// own credentials. Nothing agent-related runs on the lender.
	ModeProxy = "proxy"
	// ModeChat: the agent runs headless on the lender and the borrower
	// drives it through the turn protocol on StreamChat.
	ModeChat = "chat"
)

// ProxyProtocolVersion is the version of the StreamAPI wire contract.
const ProxyProtocolVersion = 1

// Proxy-mode HTTP headers the lender adds to its own (non-upstream)
// responses, so the borrower can re-render them in local time.
const (
	// HeaderResetsAt is the Unix time a refused request may succeed again.
	HeaderResetsAt = "X-Agent-Lend-Resets-At"
	// HeaderRefusal names why the lender refused (reserve, cap, paused,
	// concurrency, ended, forbidden, model, ...).
	HeaderRefusal = "X-Agent-Lend-Refusal"
	// HeaderWire is the error-body format of the refused request.
	HeaderWire = "X-Agent-Lend-Wire"
)
