# agent-lend

Run a coding CLI on one device and route provider requests through a paired machine. Set time and usage limits, review requests on the lender, and end a lease from either device.

## Install

```sh
npm install -g agent-lend
agent-lend version
```

Requires Node.js 18 or newer. npm selects a prebuilt binary for Linux, macOS or Windows on x64 or ARM64. Use a global installation for the background service so its executable stays at a stable path.

## Pair your devices

1. On the lender, run `agent-lend init`, start the lender and run `agent-lend invite`.
2. On the borrower, run the single-use join command from the lender. Keep the invite private.
3. Run `agent-lend use` in your project and choose an available agent and budget.
4. Check the request on the lender. Use `agent-lend watch` to monitor usage and `agent-lend stop` to end the lease.

The lender can see forwarded requests, including code and conversation history. Keeping credentials on the lender does not grant permission to share an account. Check your provider's terms before use.

[Setup guide and screenshots](https://github.com/Mahmoud-Alshinawy/agent-lend#quick-start) · [Provider terms](https://github.com/Mahmoud-Alshinawy/agent-lend#provider-terms) · [Troubleshooting](https://github.com/Mahmoud-Alshinawy/agent-lend#troubleshooting)
