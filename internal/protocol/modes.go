package protocol

// Lease modes.
const (
	// ModeProxy: the borrower runs the real agent CLI locally and its API
	// requests are tunnelled over StreamAPI to the lender, which adds its
	// own credentials. Nothing agent-related runs on the lender.
	ModeProxy = "proxy"
	// ModeChat was removed: the agent ran on the lender and the borrower drove
	// it over StreamChat. Older peers still name it, or send no mode at all.
	ModeChat = "chat"
)

// ChatRemovedReason answers chat requests of borrowers that still have chat
// mode, and is shown to them as it is.
const ChatRemovedReason = "chat mode was removed; update agent-lend"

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
