# Contributing

Read [GLOSSARY.md](GLOSSARY.md) for the terms and [ARCHITECTURE.md](ARCHITECTURE.md) for how the code fits together. To report a bug or a security problem, follow the [README](README.md#contributing).

## Prerequisites

- Go 1.25 or newer.
- Git.
- An agent CLI, such as Claude Code, only if you want to try real borrowing. The default tests do not need one.

## Build

```sh
go build -o agent-lend ./cmd/agent-lend
```

The Windows daemon is a separate program:

```sh
GOOS=windows go build -ldflags "-H=windowsgui" -o agent-lendd.exe ./cmd/agent-lendd
```

## Run without touching your real setup

agent-lend finds its files through `XDG_CONFIG_HOME` and `XDG_DATA_HOME` on Linux and macOS. Give each test computer its own pair of folders, and you can run a lender and a borrower side by side.

In the first terminal, start a lender on a spare port:

```sh
export XDG_CONFIG_HOME=/tmp/al-lender/config XDG_DATA_HOME=/tmp/al-lender/data
./agent-lend api init --name test-lender
./agent-lend config set lender.listen_addr 127.0.0.1:17433
./agent-lend lend
```

In a second terminal, with the same two `export` values, create an invite:

```sh
export XDG_CONFIG_HOME=/tmp/al-lender/config XDG_DATA_HOME=/tmp/al-lender/data
./agent-lend invite
```

In a third terminal, join as the borrower:

```sh
export XDG_CONFIG_HOME=/tmp/al-borrower/config XDG_DATA_HOME=/tmp/al-borrower/data
./agent-lend api init --name test-borrower
./agent-lend join 'alend1:...'
./agent-lend peers
```

It will say the lender can't borrow back. That is expected, because the borrower isn't lending.

Stop the lender with Ctrl+C, then delete both folders.

On Windows, set `APPDATA` and `LOCALAPPDATA` instead; the XDG variables are ignored there.

This separates agent-lend's own files only. Keep these limits in mind:

- **Your agent logins are still used.** The test lender finds your real Claude and Codex logins and may read their usage. A loan spends real quota or money.
- **OpenCode is different.** It uses the XDG folders too, so it won't find your login in these terminals.
- **Do not install the service.** Avoid `agent-lend init` and `agent-lend service install` here. The service has one fixed name per user, so installing it can replace your real one.

## Test

Before opening a pull request, run:

```sh
go vet ./...
go test -race -count=1 -timeout=90s ./...
go test -race -count=3 -timeout=90s -tags=integration ./tests/e2e/...
```

Then check that the code still compiles for the other systems:

```sh
GOOS=windows GOARCH=amd64 go vet ./...
GOOS=darwin GOARCH=arm64 go vet ./...
GOOS=linux GOARCH=amd64 go vet ./...
```

`go vet` checks types but does not run anything on those systems. The race detector needs cgo and a C compiler.

To run one test:

```sh
go test ./internal/lender -run TestName -v
```

The release workflow runs these checks when a version tag is pushed. The whole suite also runs on Windows for every push and pull request. It does not run on Linux there, so your local results matter.

Tests must pass on both Linux and Windows.

## Name files

- Name a file after what it does, not when or why it was added.
- In `cmd/agent-lend`, use `cmd_*.go` for commands people type, `json_*.go` for `agent-lend api`, and `borrow_*.go` for the steps of borrowing.
- In `internal/lender`, use the prefixes `proxy_` and `quota_` for those areas.
- In `internal/borrower`, use `launch_*.go` for starting an agent.
- Write `antigravity` in file names. Keep `agy` for the ID, the binary and names that already use it.
- Use `_unix.go`, `_windows.go` and `_other.go` for code that depends on the OS.
- Put tests beside the code, in a `_test.go` file with the same base name where possible.

Use the glossary's words in names. In particular, `api` means the JSON commands and `daemon` means the background process.

## Add an agent

There is no single place to register an agent. Decide first how its use is limited. The agent must run on the borrower's computer: never let a borrower's request start a process on the lender. Then search for an existing agent to see every place that names one:

```sh
grep -rnE '"(codex|agy)"' cmd internal --include='*.go'
```

For every agent:

1. **Names**: `cmd/agent-lend/agent_names.go`, and any alias in `internal/config/peers.go` and `internal/borrower/peers.go`.
2. **Binary setting**: `internal/config/config.go`.
3. **What the lender offers**: `internal/lender/agent_catalog.go`, including the sign-in command and usage summary.
4. **Lease checks**: `internal/lender/lease_request.go`.
5. **CLI**: `borrow_proxy.go` (including `promptArgs`), `json_proxy_serve.go`, `agent_menu.go`, `borrow_source.go`, `picker.go` and `cmd_history.go` in `cmd/agent-lend`.
6. **Adapter**: implement `Adapter` in `internal/adapters`, and add it to `buildAdapterRegistry` in `internal/lender/agent_catalog.go`.
7. **Provider rules**: routes in `internal/proxypolicy/spec.go` and usage parsing in `usage.go`.
8. **Lender**: `upstreamFor` in `internal/lender/proxy.go`, and the login in `credentials.go`.
9. **Borrower**: arguments, environment and install hint in `internal/borrower/launch_agent.go`, and status text in `proxy_status.go`.
10. **Quota windows**: `quota_window.go`, `quota_proxy.go` and `usage_probe.go` in `internal/lender`.
11. **Spend limits**: `UsesUSD` in `internal/protocol/budget.go`, prices in `internal/proxypolicy`, and `spend_policy.go` in `internal/lender`.

Finish with tests and the README. The agent's ID is permanent once released, because it is saved in files and sent between computers.

## Commits and pull requests

- Keep each change focused on one thing.
- Write the commit subject as a short instruction starting with a capital letter, like the existing history: "Let borrowers release leases from offline lenders".
- Include a regression test with a fix.
- In the pull request, say what you checked and on which OS. Label simulated results clearly.
- Use test accounts or local fixtures. Remove invites, tokens, device names, addresses and private project details from logs and screenshots.
- Check [What must stay compatible](ARCHITECTURE.md#what-must-stay-compatible) if you touch JSON output, peer messages, saved files or names.
