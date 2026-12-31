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
- **Trusted peer**: a borrower whose percentage-limited requests the lender may approve automatically, set per borrower. The limits cover all its automatic leases together.

## Leases and limits

- **Lease**: a lender's time-limited permission for one borrower to use one agent under agreed limits.
- **Session**: one run of an agent CLI on a lease, listed in `agent-lend history`; a lease can have several.
- **Approval**: the lender's yes or no to a lease request.
- **Quota window**: a period over which a provider measures subscription use, here five hours or one week.
- **Reserve**: the share of the lender's five-hour window that borrowers cannot use (25% by default).
- **Weekly margin**: the last 5% of the lender's weekly window, which is never lent.
- **Paid credits**: money a Claude or Codex plan can spend after its limits ("usage credits" on Claude). Borrowers can use only the included usage, unless the lender allows more.
- **Percentage cap**: the share of a quota window that one lease may use.
- **Spend limit**: the most money, in US dollars, that one lease may use on a paid API account.
- **Rollover**: letting a lease continue after the lender's weekly window resets.
- **Pause**: a temporary stop at a five-hour limit, or because paid credits were charged; the lease resumes when that window resets or a new reading shows room.
- **Stop line**: the usage at which lending stops, in percent of a limit. It is lower while paid credits are on.
- **Revoke**: the lender ends a lease early.
- **Release**: the borrower gives a lease back early.
- **Expire**: a lease ends because its time or one of its final limits ran out.

## Ways to borrow

- **Proxy mode**: the real agent CLI runs on the borrower's computer, and its model requests go through the lender, which adds the credentials. This is the only mode, so user-facing text need not name it.
- **Chat mode**: removed. It ran the agent on the lender's computer. The name remains only where older versions and saved files must be recognised.
- **Local proxy**: the borrower's HTTP server on `127.0.0.1` that accepts requests from the local agent CLI.
- **Upstream**: the model provider's server that the lender forwards requests to.

## Parts of the program

- **Agent**: a coding CLI that can be lent, such as Claude Code or Codex.
- **Provider**: the company or service that serves the model, such as Anthropic or OpenAI.
- **Adapter**: the code that checks whether one non-Claude agent is installed and signed in on the lender.
- **Lender server**: the `lender.Server` type, which accepts peers, decides on leases and forwards requests.
- **Daemon**: the background process that hosts the lender server and answers local control requests.
- **Service**: the operating system entry that starts the daemon at login.
- **Control socket**: the local-only connection the CLI uses to talk to its own daemon (a named pipe on Windows).
- **Control stream**: the stream between two peers that carries pairing and lease messages; it is unrelated to the control socket.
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
| client | an HTTP client | the borrower |
| server | always with a qualifier: **lender server** | the lender as a computer |
| proxy | with a side where it matters: **local proxy** (borrower), **lender proxy** | the JSON commands |
| session | one run of an agent CLI | the lease itself |
| agent | the coding CLI | the background process |
| budget | the `Budget` field in the protocol | user-facing text: say **spend limit** |
| usage / quota | **usage** is what was consumed; **quota** is what the provider allows | each other |
| Zen | nothing new | OpenCode's paid service: say **OpenCode Console** |

The wire protocol still calls the proxy stream type `StreamAPI`. Its value is fixed; read it as "proxy request".
