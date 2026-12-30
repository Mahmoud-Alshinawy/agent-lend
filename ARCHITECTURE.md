# Architecture

agent-lend lets one person use another person's coding-agent account without copying the login. The two computers pair once. After that the borrower asks for a lease, the lender approves it, and the lender enforces the time, quota and spend limits. The lender's credentials stay on the lender's computer. The borrower's project stays on the borrower's computer, although the prompts and file contents an agent reads do pass through the lender to the model provider.

Terms are defined in [GLOSSARY.md](GLOSSARY.md). Setup and tests are in [CONTRIBUTING.md](CONTRIBUTING.md).

## Packages

| Package | Job | Internal packages it imports |
|---|---|---|
| `cmd/agent-lend` | The CLI: commands, menus and JSON output | everything except `adapters` |
| `cmd/agent-lendd` | The Windows daemon without a console window | `config`, `daemon`, `lender` |
| `internal/daemon` | Background process, control socket, OS service install, doctor checks | `config`, `lender`, `platform`, `protocol` |
| `internal/lender` | Lender server: peers, leases, quota, proxying, chat sessions | `adapters`, `borrower`, `config`, `platform`, `protocol`, `proxypolicy`, `trust` |
| `internal/borrower` | Connecting to lenders, local proxy, launching agents, chat UI, history | `config`, `gate`, `mcp`, `platform`, `protocol`, `proxypolicy`, `trust` |
| `internal/adapters` | Codex, OpenCode and Antigravity in chat mode | `config`, `platform`, `protocol` |
| `internal/mcp` | The tools a chat-mode agent uses on the borrower | `gate`, `platform`, `protocol` |
| `internal/gate` | Decides whether a tool action is allowed; writes the audit log | `config`, `platform` |
| `internal/protocol` | Messages, streams and framing between peers | `platform`, `proxypolicy` |
| `internal/config` | Settings, peers, paths and atomic writes | `proxypolicy` |
| `internal/proxypolicy` | Allowed routes, request rewriting, usage parsing, prices, secret scrubbing | none |
| `internal/trust` | Certificates, pinned TLS, pairing codes, tokens | none |
| `internal/platform` | OS differences: dialogs, processes, private folders, local IPC | none |
| `tests/e2e` | End-to-end tests | tests only |

Rules to keep:

- `proxypolicy`, `trust` and `platform` import no other internal package.
- `borrower` must not import `lender` or `daemon`.
- `lender` imports `borrower` on purpose: to pair back and sync with peers, a lender has to connect to another lender.
- Nothing under `internal/` imports `cmd/`.

To list the current imports:

```sh
go list -f '{{.ImportPath}}: {{join .Imports " "}}' ./...
```

This reports files for your current OS. Set `GOOS` to check another one.

## The connection between peers

The borrower dials the lender over TLS 1.3 and checks the lender's pinned key (`internal/trust`). It tries the LAN address first, then Tailscale, unless `borrower.prefer_tailscale` is set. One connection carries many yamux streams (`internal/protocol`). Each starts with a small header naming its type:

| Stream | Carries |
|---|---|
| control | JSON messages for pairing, login, leases and sessions |
| API | one proxied HTTP request, tied to a lease |
| chat | prompts and turn events for one session |
| MCP | the tool calls of one turn |

## A request in proxy mode

Proxy mode is what `agent-lend use` normally starts.

```mermaid
flowchart LR
  subgraph Borrower
    CLI[Agent CLI] --> LP[Local proxy]
  end
  subgraph Lender
    PX[Lender proxy] --> Q[Lease and quota checks]
    Q --> C[Add credentials]
  end
  LP -- API stream --> PX
  C --> P[Model provider]
```

1. `cmd/agent-lend/cmd_use.go` picks a lender, agent and lease. `borrow_proxy.go` runs the loan.
2. `internal/borrower/local_proxy.go` listens on a random `127.0.0.1` port with a secret made for this run.
3. `launch_agent.go` builds the agent's arguments and environment, and `terminal_wrapper.go` runs the real CLI. The borrower's own agent settings files are not changed.
4. Each model request opens an API stream. `internal/lender/peer_connection.go` accepts it and `proxy.go` handles it.
5. The lender checks the peer, lease, route, model and limits. The routes come from `internal/proxypolicy/spec.go`, so a borrower cannot choose another host.
6. `credentials.go` supplies the lender's login, and the lender forwards the request.
7. While the response streams back, the lender removes its secrets, reads the usage and charges the lease.

Spend-limited leases go through `proxy_spend.go`, which reserves the money before sending. OpenCode Go goes through `proxy_opencode_go.go`.

A pause blocks new requests but lets running ones finish. Ending a lease cuts running requests.

## A request in chat mode

Chat mode is used by `agent-lend use --chat` and by `use` with a prompt.

1. `internal/borrower/chat_session.go` sends `session.open`, opens a chat stream and starts the borrower's MCP server.
2. Each prompt is a `turn.request`. The borrower also opens an MCP stream for that turn.
3. `internal/lender/chat_session.go` runs the agent in a private folder on the lender. Claude is started directly; other agents go through `chat_adapter_turn.go` and `internal/adapters`.
4. To use a tool, the agent calls the helper bridge, `agent-lend _mcp-bridge`. It reaches the lender server over local IPC (`helper_ipc*.go`), which passes the call along the MCP stream.
5. On the borrower, `internal/mcp` runs the tool after `internal/gate` allows it. The gate mode is `ask`, `allowlist` or `auto`.
6. Results return the same way, and text and usage arrive as turn events on the chat stream.

Claude also keeps a few built-in tools on the lender: `Agent`, `TodoWrite` and `WebSearch`. Antigravity uses a second hidden command, `_agy-hook`, to check its tool calls.

## Pairing

1. `agent-lend invite` asks the running daemon for a pairing code and prints an invite. A new code replaces the old one.
2. `agent-lend join` connects, checks that the lender's key matches the invite, and sends the code.
3. The lender saves the borrower with a hash of a new bearer token. The borrower saves the lender with the token itself.
4. If the joining computer can lend too, it includes a reverse invite and the lender pairs back. If that fails, the pairing stays one-way and can be completed later.

A code works once, lasts 5 minutes and is discarded after 5 failed attempts. The code for this is in `internal/trust/pairing.go`, `internal/lender/peer_connection.go` and `internal/borrower/conn.go`.

Removing a peer also tells the other side. If a lender is unreachable, the removal is queued and retried by the daemon.

## The life of a lease

```mermaid
stateDiagram-v2
  [*] --> pending
  pending --> active: approved
  active --> paused: five-hour limit
  paused --> active: window resets
  active --> ended
  paused --> ended
  ended --> [*]
```

"Ended" is drawn as one state here. In the code it is `released`, `revoked` or `expired`.

- **Request**: `lease_request.go` limits the duration and checks the agent's login, quota and policy.
- **Approval**: some percentage-limited requests can be approved automatically. Otherwise the lender is asked, in an app watching for approvals or in a native dialog. Spend-limited and OpenCode Go requests always ask.
- **Pause**: the lease pauses when the lender's five-hour use reaches the reserve, or when the lease reaches its own five-hour cap.
- **End**: weekly, token, turn and time limits end the lease. So does a weekly reset, unless rollover was allowed.
- **Cleanup**: sessions are closed, the private folder is deleted and the borrower is told.

The reserve protects only the five-hour window, not the weekly one.

Leases survive a daemon restart. If a borrower releases a lease while the lender is offline, the borrower forgets it at once and the lender's copy ends when it expires.

## Saved state

`internal/config/paths.go` decides the locations. On Linux and macOS, `XDG_CONFIG_HOME` and `XDG_DATA_HOME` replace the defaults.

| | Config folder | Data folder |
|---|---|---|
| Linux | `~/.config/agent-lend` | `~/.local/share/agent-lend` |
| macOS | `~/Library/Application Support/agent-lend` | the same folder |
| Windows | `%AppData%\agent-lend` | `%LocalAppData%\agent-lend` |

| Folder | File | Holds |
|---|---|---|
| Config | `lender.json`, `borrower.json` | settings |
| Config | `peers.json` | paired computers and the tokens for lenders |
| Config | `pending_unpair.json` | removals waiting for an offline lender |
| Config | `gemini.key` | the lender's Gemini API key, if set |
| Data | `leases.json` | leases granted |
| Data | `borrowed.json`, `borrowed_history.json` | leases borrowed, and past sessions |
| Data | `conversations.json` | chat conversations that can be resumed |
| Data | `ratelimits.json` | last known account usage |
| Data | `audit.log` | tool actions checked by the gate |
| Data | `cert.pem`, `key.pem` | this computer's identity |
| Data | `control.json`, `control.sock` | how the CLI finds its daemon |

If the data path is too long for a Unix socket, `control.sock` goes in the temp folder.

`peers.json`, `gemini.key` and `key.pem` are secrets. Provider logins are not copied here; they stay in each agent's own store.

## Where do I change X?

| To change | Look in |
|---|---|
| Command names, help or exit codes | `cmd/agent-lend/app.go` |
| `use`, `lend`, `stop` | `cmd/agent-lend/cmd_use.go` |
| Menus | `cmd/agent-lend/picker.go`, `agent_menu.go`, `borrow_source.go` |
| JSON commands | `cmd/agent-lend/json_commands.go`, `json_proxy_serve.go` |
| Pairing | `cmd/agent-lend/cmd_pair.go`, `internal/trust/pairing.go`, `internal/lender/peer_connection.go` |
| Lease rules and approval | `internal/lender/lease_request.go` |
| Percentage, token and spend accounting | `internal/lender/quota*.go` |
| Allowed provider routes | `internal/proxypolicy/spec.go` |
| Model prices | `internal/proxypolicy/pricing.json`, `pricing.go`, `gemini_billing.go`, `opencode_console.go` |
| How a login is read | `internal/lender/credentials.go` |
| How an agent starts on the borrower | `internal/borrower/launch_*.go` |
| How an agent starts on the lender | `internal/lender/launcher.go` (Claude), `internal/adapters` (others) |
| Which agents a lender offers | `internal/lender/agent_catalog.go` |
| Tools in chat mode | `internal/mcp/tools_*.go` |
| What tools may touch | `internal/gate` |
| Messages between peers | `internal/protocol/messages.go` |
| Settings | `internal/config/config.go` |
| Background service | `internal/daemon/installer.go`, `units.go` |
| Native dialogs | `internal/platform` |

## What must stay compatible

**JSON commands.** T3 Code runs `agent-lend api ...` and reads the output. Do not rename or remove fields, commands, flags or event names. Output is JSON only on stdout, errors are `{"error": "..."}` with a non-zero exit code, and the commands never prompt. Some output reuses structs from `internal/config`, `internal/protocol`, `internal/borrower` and `internal/daemon`, so changing a JSON tag there can break it too.

**Messages between peers.** Two paired computers can run different versions.

- Do not change existing message names, field meanings or stream type numbers.
- Make new fields optional, and make a missing value mean the old behaviour. An empty lease mode, for example, means chat.
- An older peer answers an unknown message with an `unsupported_message` error, so handle that reply.
- If ignoring a new field would be unsafe, check that the other side confirmed it. The borrower does this for proxy mode and spend limits.

**Saved files.** A new version must read files written by an older one. Keep file names, JSON fields and agent IDs.

**Names used outside Go.** Binary names, service names, environment variables, `_mcp-bridge` and `_agy-hook` are used by installed services, running agents or packages.

**Windows tests.** `.github/workflows/windows.yml` lists tests by name and packages by path. A renamed test silently stops running there, and a moved package needs its path updated in both the trigger list and the test command.
