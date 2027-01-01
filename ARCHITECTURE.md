# Architecture

agent-lend lets one person use another person's coding-agent account without copying the login. The two computers pair once. After that the borrower asks for a lease, the lender approves it, and the lender enforces the time, quota and spend limits. The lender's credentials stay on the lender's computer. The borrower's project stays on the borrower's computer, although the prompts and file contents an agent reads do pass through the lender to the model provider.

The agent always runs on the borrower's computer. Nothing a borrower sends may start a process on the lender. The lender runs agent CLIs only for its own fixed checks: versions, sign-in state, model lists, usage and login refresh. In the other direction, the lender relays the model's replies, so a dishonest lender can steer the borrower's agent as far as that agent's own permission settings allow.

Terms are defined in [GLOSSARY.md](GLOSSARY.md). Setup and tests are in [CONTRIBUTING.md](CONTRIBUTING.md).

## Packages

| Package | Job | Internal packages it imports |
|---|---|---|
| `cmd/agent-lend` | The CLI: commands, menus and JSON output | everything except `adapters` |
| `cmd/agent-lendd` | The Windows daemon without a console window | `config`, `daemon` |
| `internal/daemon` | Background process, control socket, OS service install, doctor checks | `config`, `lender`, `platform`, `protocol`, `proxypolicy` |
| `internal/lender` | Lender server: peers, leases, quota, proxying | `adapters`, `borrower`, `config`, `platform`, `protocol`, `proxypolicy`, `trust` |
| `internal/borrower` | Connecting to lenders, local proxy, launching agents, history | `config`, `protocol`, `proxypolicy`, `trust` |
| `internal/adapters` | Checks whether Codex and OpenCode are installed and signed in on the lender | `platform` |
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
| control | JSON messages for pairing, login and leases |
| API | one proxied HTTP request, tied to a lease |
| chat, MCP | nothing now; the lender refuses these streams from older borrowers |

The lender limits what one host or friend can hold. Before login, connections are limited per source address (`login_slots.go`). After it, connections, open streams and requests in progress are limited per friend (`peer_limits.go`).

## A borrowed request

The code calls this proxy mode. It is the only lease mode left.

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
3. `launch_agent.go` builds the agent's arguments and environment, and `terminal_wrapper.go` runs the real CLI. The borrower's own agent settings files are not changed. For a one-off prompt, `promptArgs` picks the CLI's non-interactive command and adds no permission flags.
4. Each model request opens an API stream. `internal/borrower/lender_link.go` keeps the connection for it and dials again when it drops, one dial at a time, to the same pinned key and lease (`borrow_link.go`). A request waits for the connection only before any part of it is sent, and is never sent twice. `internal/lender/peer_connection.go` accepts it and `proxy.go` handles it.
5. The lender checks the peer, lease, route, model and limits. The routes come from `internal/proxypolicy/spec.go`, so a borrower cannot choose another host. `request_limits.go` there covers the other models a request names and features billed outside the lender's Claude plan.
6. `credentials.go` supplies the lender's login, and the lender forwards the request.
7. While the response streams back, the lender removes its secrets, reads the usage and charges the lease.

Spend-limited leases go through `proxy_spend.go`, which reserves the money before sending. OpenCode Go goes through `proxy_opencode_go.go`.

A pause blocks new requests but lets running ones finish. Ending a lease cuts running requests and refuses queued ones.

## Pairing

1. `agent-lend invite` asks the running daemon for a pairing code and prints an invite. A new code replaces the old one.
2. `agent-lend join` connects, checks that the lender's key matches the invite, and sends the code.
3. The lender saves the borrower with a hash of a new bearer token. The borrower saves the lender with the token itself.
4. If the joining computer can lend too, it includes a reverse invite and the lender pairs back. If that fails, the pairing stays one-way and can be completed later.

A saved computer is identified by its key, not its name. Pairing again with the same key updates its records and replaces its token. A different key never replaces a record: if its name is taken, it is saved as "alice (2)", and a friend cannot change its own saved name later. A borrower shows its certificate when it pairs and whenever it logs in. Older versions show none, so each pairing with them makes a new borrower record, without a key. Such a record gets its key only from a login with its token (`touchPeerLastSeen`), never from a matching name. Before pairing again, a machine therefore logs in once with the token it has (`borrower.ShowKey`). Names are compared and saved in one Unicode form, so two encodings of "José" are the same name. `config.FindPeers` resolves typed names and reports an ambiguous one instead of guessing.

A code works once, lasts 5 minutes and is discarded after 5 failed attempts. The code for this is in `internal/trust/pairing.go`, `internal/lender/peer_connection.go` and `internal/borrower/conn.go`.

Removing a peer also tells the other side. If a lender is unreachable, the removal is queued and retried by the daemon.

## The life of a lease

```mermaid
stateDiagram-v2
  [*] --> pending
  pending --> active: approved
  active --> paused: five-hour limit or paid credits charged
  paused --> active: window resets or new reading shows room
  active --> ended
  paused --> ended
  ended --> [*]
```

"Ended" is drawn as one state here. In the code it is `released`, `revoked` or `expired`.

- **Request**: `lease_request.go` limits the duration and checks the agent's login, quota and policy. It refuses chat requests, and any limit it can't enforce, before asking the lender.
- **Approval**: some percentage-limited requests can be approved automatically. `quota_trust.go` checks the trust limits against the borrower's other automatic leases and grants under one lock. A borrower that got 30 leases within 10 minutes is no longer approved automatically until that is over. `grant_notices.go` notifies the lender of a friend's first automatic lease at once and sums up further ones every five minutes. Otherwise the lender is asked, in an app watching for approvals or in a native dialog. Spend-limited and OpenCode Go requests always ask. Text from the borrower is cleaned before it is shown, and `peer_limits.go` limits how many requests can wait.
- **Pause**: the lease pauses when the lender's five-hour use reaches the reserve, or when the lease reaches its own five-hour cap. It also pauses when a reply shows paid credits being charged (below).
- **End**: weekly, token, spend and time limits end the lease. So does a weekly reset, unless rollover was allowed.
- **Cleanup**: running requests are cut and the borrower is told.

The reserve protects only the five-hour window. In the weekly window, new requests are refused from 95%. From 90% of either window, `enterGeneration` runs an account's requests one at a time across all its leases, because parallel ones report their usage only after they were served.

**Paid credits.** After a limit, a Claude or Codex plan moves the next request to paid credits if the account has them on. There is no documented way to ask for included usage only. So while credits are on, or not known to be off, borrowers are stopped before a limit (`quota_plan.go`). Credits being on never refuses, pauses or hides anything by itself.

| | Credits off, or lending them allowed | Credits on or unknown |
| --- | --- | --- |
| Five-hour stop line | 100% minus the reserve | the same, but at most 80% |
| Weekly stop line, also of a model's own limit | 95% | 90% |
| One request at a time | from 90% | from 10 points below a stop line |
| Reading needed | no | yes, of every limit that covers the model |

Below the stop lines, a request starts only if its worst case still fits:

> last reading + usage not in that reading yet + this request + 5 points for the lender's own work ≤ 100%

- **This request** is bounded from its body: two bytes per token, images and web tools by a fixed size, documents by URL as a full context, the whole input written to the cache, and the full `max_tokens` reply (128k if unset). Providers don't publish plan sizes. We assume that the smallest plan's five-hour window holds 8 million input tokens of the largest standard model for Claude (a Pro window measured in December 2026 held at least 17 million) and 2 million for Codex (not measured), that output counts five times as much, that Max, Ultra and ChatGPT Pro are five times larger, and that a five-hour window is a fifth of the weekly limit. On Claude Pro, 100k tokens of context cached for an hour and a 128k reply are 11%. A full 1M context with a 128k reply is 33%; on Max it is 7%.
- **Usage not in the reading yet** is every running request at its worst case, and finished ones at what their reply reported, until a reading requested 10 seconds after their end.
- **Readings** may be five minutes old, or 90 seconds from 20 points below a line. If a check fails 25 points or more below it, a reading of up to 15 minutes still counts. After a restart, saved readings don't count until confirmed.
- **Model limits**: Fable's weekly limit moves to credits by itself. If it can't be read, only Fable is refused.
- **Charged anyway**: if a reply says credits are in use, the account's borrowed requests are cut and its leases pause with the cause `usage_credits`. They resume once a later reading shows every limit reset or 5 points below its line. A model that was charged although its limits had room stays blocked until the weekly reset.

`quota_credits.go` keeps the last known credit state. It comes from response headers (`proxypolicy/credits.go`) and the usage probe, and is read again after five minutes during a lease. An "off" counts for 15 minutes, or 5 from 90% of a window. For Codex, a charge is inferred from a served request with a full window and credits available.

The provider headers are undocumented. The comments in `credits.go` say what is inferred.

Ended leases stay in `leases.json` while they count towards the trust limits (up to seven days) or are among the borrower's newest 100; the rest is dropped (`pruneLocked`). `status` lists every running lease and at most 50 that ended in the last day, because versions up to 0.3.5 read only 64 KiB of a reply.

Leases survive a daemon restart, except chat leases saved by an older version, which end when the daemon loads them. If a borrower releases a lease while the lender is offline, the borrower forgets it at once and the lender's copy ends when it expires.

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
| Data | `ratelimits.json` | last known account usage |
| Data | `cert.pem`, `key.pem` | this computer's identity |
| Data | `control.json`, `control.sock` | how the CLI finds its daemon |

The CLI and the daemon both change `peers.json`, `pending_unpair.json` and `borrowed.json`. Change them only through `config.UpdatePeers` and the `LeaseBook` methods, which hold a lock file next to them (such as `peers.json.lock`) from reading to saving.

If the data path is too long for a Unix socket, `control.sock` goes in the temp folder.

`peers.json`, `gemini.key` and `key.pem` are secrets. Provider logins are not copied here; they stay in each agent's own store.

## Where do I change X?

| To change | Look in |
|---|---|
| Command names, help or exit codes | `cmd/agent-lend/app.go` |
| `use`, `lend`, `stop` | `cmd/agent-lend/cmd_use.go` |
| Menus | `cmd/agent-lend/picker.go`, `menu_terminal.go`, `agent_menu.go`, `borrow_source.go` |
| JSON commands | `cmd/agent-lend/json_commands.go`, `json_proxy_serve.go` |
| Pairing | `cmd/agent-lend/cmd_pair.go`, `internal/trust/pairing.go`, `internal/lender/peer_connection.go` |
| Lease rules and approval | `internal/lender/lease_request.go` |
| Percentage, token and spend accounting | `internal/lender/quota*.go` |
| Paid credits and the stop lines | `internal/lender/quota_credits.go`, `internal/lender/quota_plan.go`, `internal/proxypolicy/credits.go` |
| Allowed provider routes | `internal/proxypolicy/spec.go` |
| Other models and paid extras in a request | `internal/proxypolicy/request_limits.go` |
| Model prices | `internal/proxypolicy/pricing.json`, `pricing.go`, `gemini_billing.go`, `opencode_console.go` |
| How a login is read | `internal/lender/credentials.go` |
| How an agent starts on the borrower | `internal/borrower/launch_*.go` |
| How the lender checks an agent | `internal/lender/agent_catalog.go`, `internal/adapters`, `internal/lender/usage_probe.go` |
| Which agents a lender offers | `internal/lender/agent_catalog.go` |
| Messages between peers | `internal/protocol/messages.go` |
| Settings | `internal/config/config.go` |
| Background service | `internal/daemon/installer.go`, `units.go` |
| Native dialogs | `internal/platform` |

## What must stay compatible

**JSON commands.** T3 Code runs `agent-lend api ...` and reads the output. Do not rename or remove fields, commands, flags or event names. Output is JSON only on stdout, errors are `{"error": "..."}` with a non-zero exit code, and the commands never prompt. While `proxy-serve` has no connection it reports `paused`, and `resumed` once it is back; `ended` means the lease can't be used again. Some output reuses structs from `internal/config`, `internal/protocol`, `internal/borrower` and `internal/daemon`, so changing a JSON tag there can break it too.

**Messages between peers.** Two paired computers can run different versions.

- Do not change existing message names, field meanings or stream type numbers.
- Make new fields optional, and make a missing value mean the old behaviour. An empty lease mode, for example, means the removed chat mode, so the lender refuses it.
- An older peer answers an unknown message with an `unsupported_message` error, so handle that reply.
- If ignoring a new field would be unsafe, check that the other side confirmed it. The borrower does this for proxy mode and spend limits. A lender must refuse a limit it can't enforce, such as an old borrower's turn cap.
- Never reuse the names and numbers of removed messages and streams. `chat_removed_test.go` in `internal/lender` covers what older borrowers still send.

**Saved files.** A new version must read files written by an older one. Keep file names, JSON fields and agent IDs. Settings that only chat mode used are listed in `config.ChatOnlyLenderKeys` and ignored.

**Names used outside Go.** Binary names, service names and environment variables are used by installed services, running agents or packages.

**Windows tests.** `.github/workflows/windows.yml` runs the whole test suite. Windows ignores Unix file modes, so tests check private folders with `config.DirIsPrivate`.
