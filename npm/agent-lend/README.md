# agent-lend

Lend and borrow AI coding agent quotas (Claude Code, Codex, OpenCode, Gemini) across machines with hard limits.

## Install

```bash
npm install -g agent-lend
```

Prebuilt native binaries are installed automatically for Linux (`x64`, `arm64`), macOS (`x64`, `arm64`), and Windows (`x64`, `arm64`) — no Go toolchain or `postinstall` script required.

## Quick Start

- **Borrower:** `agent-lend join` then `agent-lend use`
- **Lender:** `agent-lend init` then `agent-lend invite`
- **History / resume:** `agent-lend history`

> **Note:** Install globally (`npm install -g agent-lend`) on machines where you run `agent-lend init` to enable the background lender daemon. On Windows, run `agent-lend stop` before upgrading via `npm install -g agent-lend@latest` so the running `agent-lendd.exe` binary can be replaced.

## Source & Releases

https://github.com/Mahmoud-Alshinawy/agent-lend
