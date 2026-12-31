# agent-lend

Hit your limit halfway through a project? Borrow some of a friend’s unused quota before it resets, or lend them some of yours.

The **borrower** requests a temporary session called a **lease**. The **lender** approves the budget and duration while keeping their login or API key private.

**Native subscription borrowing currently supports only Claude Code, Codex and OpenCode Go.** Antigravity uses a Gemini API key.

## Install on both devices

Use Node.js 18+ and npm on Linux, macOS or Windows (x64 or ARM64).

```sh
npm install -g agent-lend
agent-lend version
```

Use the same local network or connect both devices to the same [Tailscale](https://tailscale.com/download) network.

## On the lender

1. Run `agent-lend init`. Choose lending and automatic startup. For manual startup, run `agent-lend lend` in a separate terminal.
2. [Set up your provider](https://github.com/Mahmoud-Alshinawy/agent-lend#agents-and-budgets). Run `agent-lend doctor` to check availability.
3. Run `agent-lend invite` and send the single-use command privately to the borrower.

## On the borrower

1. Install the coding CLI and run the full `agent-lend join …` command from the invite.
2. In your project folder, run `agent-lend use` and choose an agent and budget.
3. Once the lender approves, work in your CLI. Run `agent-lend stop` to end the lease.

Your coding CLI runs on your machine. Its requests pass through the lender and can include code and conversation history. The replies pass through the lender too, so a dishonest lender could make your CLI read files or do anything it allows without asking. Pair only with someone you trust.

[Setup and screenshots](https://github.com/Mahmoud-Alshinawy/agent-lend#quick-start) · [Responsible use](https://github.com/Mahmoud-Alshinawy/agent-lend#responsible-use) · [Troubleshooting](https://github.com/Mahmoud-Alshinawy/agent-lend#troubleshooting)
