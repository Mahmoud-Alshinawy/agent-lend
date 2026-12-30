# Glossary

These are the words the code, CLI and docs use. [ARCHITECTURE.md](ARCHITECTURE.md) shows how the parts fit together.

## People and computers

- **Lender**: the computer whose agent accounts are used, and the person who sets the limits.
- **Borrower**: the computer, or person, that uses a lender's agent account and keeps the project files.
- **Peer**: any paired computer; one peer can be your lender, your borrower, or both.
- **Friend**: the same thing as a peer, in text written for users.

## Pairing

- **Pairing**: the one-time exchange that lets a borrower prove who it is to a lender and pins the lender's certificate.
- **Pairing code**: the single-use, 8-character secret inside an invite, valid for 5 minutes.
- **Invite**: an `alend1:` token holding a pairing code plus the lender's name, addresses and certificate fingerprint.
- **Mutual pairing**: pairing in both directions from one invite, so each computer can borrow from the other.
- **Pair back**: the second half of a mutual pairing, where the lender uses the borrower's reverse invite to pair with it.
- **SPKI pin**: the SHA-256 fingerprint of a lender's public key, which the borrower checks on every connection.
- **Trusted peer**: a borrower whose percentage-limited requests the lender may approve automatically, set per borrower.

## Leases and limits

- **Lease**: a lender's time-limited permission for one borrower to use one agent under agreed limits.
- **Session**: one chat opened on a lease; a lease can have several.
- **Turn**: one prompt and everything the agent does until it finishes answering.
- **Approval**: the lender's yes or no to a lease request, or the borrower's yes or no to a tool action in chat mode.
- **Quota window**: a period over which a provider measures subscription use, here five hours or one week.
- **Reserve**: the share of the lender's five-hour window that borrowers cannot use (25% by default).
- **Percentage cap**: the share of a quota window that one lease may use.
- **Spend limit**: the most money, in US dollars, that one lease may use on a paid API account.
- **Rollover**: letting a lease continue after the lender's weekly window resets.
- **Pause**: a temporary stop at a five-hour limit; the lease resumes when that window resets.
- **Revoke**: the lender ends a lease early.
- **Release**: the borrower gives a lease back early.
- **Expire**: a lease ends because its time or one of its final limits ran out.
- **Handoff**: the summary a chat session leaves in the borrower's project when the lender's side ends it.

## Ways to borrow

- **Proxy mode**: the real agent CLI runs on the borrower's computer, and its model requests go through the lender, which adds the credentials.
- **Chat mode**: the agent runs without a terminal UI on the lender's computer, and its remote tools act on the borrower's computer.
- **Local proxy**: the borrower's HTTP server on `127.0.0.1` that accepts requests from the local agent CLI in proxy mode.
- **Upstream**: the model provider's server that the lender forwards proxy-mode requests to.

## Parts of the program

- **Agent**: a coding CLI that can be lent, such as Claude Code or Codex.
- **Provider**: the company or service that serves the model, such as Anthropic or OpenAI.
- **Adapter**: the code that detects, starts and measures one non-Claude agent on the lender for chat mode.
- **Gate**: the borrower's check on every remote tool call, covering allowed folders, protected files and approvals.
- **MCP**: Model Context Protocol, which the agent uses to call the borrower's tools in chat mode.
- **Helper bridge**: the hidden `_mcp-bridge` command that an agent starts on the lender to pass tool calls to the lender server.
- **Lender server**: the `lender.Server` type, which accepts peers, decides on leases and forwards requests.
- **Daemon**: the background process that hosts the lender server and answers local control requests.
- **Service**: the operating system entry that starts the daemon at login.
- **Control socket**: the local-only connection the CLI uses to talk to its own daemon (a named pipe on Windows).
- **Control stream**: the stream between two peers that carries lease and session messages; it is unrelated to the control socket.
- **JSON commands**: `agent-lend api ...`, the machine-readable commands other programs run.

## Agent IDs

These strings are saved in files and sent between computers, so they do not change.

| ID | Meaning |
|---|---|
| `claude` | Claude Code; the default agent |
| `codex` | OpenAI Codex CLI |
| `opencode` | OpenCode with a paid API account, always under a spend limit |
| `opencode-go` | the OpenCode Go subscription; it uses the `opencode` CLI |
| `agy` | Antigravity, named after its CLI binary; `antigravity` is accepted as an alias |

A Claude or Codex loan backed by an API key also travels as `opencode`, with provider `anthropic` or `openai`.

## Words to use with care

| Word | Use it for | Not for |
|---|---|---|
| api | the JSON commands (`agent-lend api`) | the proxy that carries model traffic: say **proxy** or **local proxy** |
| daemon | the background process | the `lender.Server` type, or the lender as a role |
| service | the systemd, launchd or Task Scheduler entry | the process it starts |
| client | an HTTP or MCP client | the borrower |
| server | always with a qualifier: **lender server**, **MCP server** | the lender as a computer |
| proxy | with a side where it matters: **local proxy** (borrower), **lender proxy** | chat mode |
| session | one chat on a lease | the lease itself |
| agent | the coding CLI | the background process |
| budget | the `Budget` field in the protocol | user-facing text: say **spend limit** |
| usage / quota | **usage** is what was consumed; **quota** is what the provider allows | each other |
| Zen | nothing new | OpenCode's paid service: say **OpenCode Console** |

The wire protocol still calls the proxy stream type `StreamAPI`. Its value is fixed; read it as "proxy request".
