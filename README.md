# agent-lend

**Put your friend’s spare AI tokens to work.**

[![npm version](https://img.shields.io/npm/v/agent-lend?color=16877c)](https://www.npmjs.com/package/agent-lend)
[![GitHub release](https://img.shields.io/github/v/release/Mahmoud-Alshinawy/agent-lend)](https://github.com/Mahmoud-Alshinawy/agent-lend/releases/latest)
[![Release checks](https://github.com/Mahmoud-Alshinawy/agent-lend/actions/workflows/release.yml/badge.svg)](https://github.com/Mahmoud-Alshinawy/agent-lend/actions/workflows/release.yml)

Hit your limit halfway through a project? Borrow some of a friend’s unused quota before it resets, or lend them some of yours. You keep working in your own terminal, and your friend keeps their login private.

**Native subscription borrowing currently supports only Claude Code, Codex and OpenCode Go.** [See API key options](#agents-and-budgets).

- **Lender** — the machine with the provider login or API key. You approve or decline requests here.
- **Borrower** — the machine where you work. You request a temporary session called a **lease** and choose its budget and duration.

Either side can end the lease.

[Quick start](#quick-start) · [Agents and budgets](#agents-and-budgets) · [Manage sessions](#manage-sessions) · [Privacy](#what-each-device-can-see) · [FAQ](#faq) · [Troubleshooting](#troubleshooting)

![The laptop requests a one-hour lease. The desktop approves it, then the lease appears in the lender dashboard.](assets/lease-demo.gif)

*Borrower above, lender below.* [Replay the 15-second demo](assets/lease-demo.gif)

<details>
<summary>How the demo was recorded</summary>

We recorded agent-lend 0.2.0 on Linux with two local profiles. The request, KDE approval dialog and dashboard are real. We hid the lease ID and used sample data, dummy credentials and a stand-in coding CLI. No model requests were sent.

</details>

## Quick start

### 1. Install on both devices

Connect both devices to the same local network (Wi-Fi or Ethernet). On different networks? Install [Tailscale](https://tailscale.com/download) on both devices and join the same Tailscale network before pairing.

With Node.js 18+ and npm, run this on each device.

```sh
npm install -g agent-lend
agent-lend version
```

Install the coding CLI you want to use on the borrower. [Check platform support](#compatibility).

<details>
<summary>Install without npm</summary>

Download the matching archive and checksums from [GitHub Releases](https://github.com/Mahmoud-Alshinawy/agent-lend/releases/latest). Put the executable on your PATH. On Windows, keep `agent-lendd.exe` beside `agent-lend.exe` for background lending.

You can also review and run the [Linux and macOS installer](install.sh) or the [Windows installer](install.ps1).

To build from a checkout with Go 1.25 or newer, run `go install ./cmd/agent-lend`. On Windows, also run `go install -ldflags "-H=windowsgui" ./cmd/agent-lendd`.

</details>

### 2. Set up the lender

Run `agent-lend init`. Choose lending, set how much quota to keep for yourself and enable automatic startup. If you prefer to start the lender manually, run `agent-lend lend` in a separate terminal.

[Set up your provider](#agents-and-budgets), then check that your agent is available and create an invite.

```sh
agent-lend doctor
agent-lend invite
```

Send the single-use join command privately to the borrower. Keep the lender awake and connected.

### 3. Join and request access

**On the borrower**, run the full `agent-lend join …` command from the invite. Open your project folder in a terminal and run the picker.

```sh
agent-lend use
```

Choose an agent and a budget. **On the lender**, check the device name, limits and duration before approving. The coding CLI then opens on the borrower.

**Next time**, skip pairing and run `agent-lend use`. To end access, run `agent-lend stop`. Closing the CLI can leave the lease open.

<details>
<summary>See the borrower’s picker and the lender’s approval dialog</summary>

Greyed-out options explain what the lender needs to enable.

![The agent picker shows two available CLIs and explains why OpenCode and Antigravity are unavailable.](assets/agent-picker.png)

Here the borrower requests two hours, 10% of the five-hour quota and 15% of the weekly quota.

![Linux approval dialog for laptop-win requesting 10% of the five-hour quota and 15% of the weekly quota.](assets/approval-popup.png)

</details>

## When to use it

- **Borrow a friend’s spare tokens before they expire.** If their weekly quota resets tonight, use what they won’t need to finish a pull request.
- **Work from a second machine.** Keep the API key on your desktop and run the coding CLI on your laptop.
- **Budget for a code review.** Approve a one-dollar lease and track it with `agent-lend watch`.
- **Save quota for later.** Keep 25% in reserve for your own work.

## Compatibility

| Platform | Native packages | What we verified for 0.2.0 |
| --- | --- | --- |
| Linux | x64, ARM64 | x64 npm install, user service, pairing and borrowing |
| Windows | x64, ARM64 | x64 npm install, Task Scheduler, approval dialogs and pairing |
| macOS | Apple Silicon, Intel | Both builds packaged. Native installation, LaunchAgent startup and approvals still need testing. |

We haven’t tested the Linux or Windows ARM64 builds on hardware yet.

**Have a Mac?** [Post your test results in issue #1](https://github.com/Mahmoud-Alshinawy/agent-lend/issues/1). Even an installation check helps. No paid requests are required.

## Agents and budgets

Choose a subscription for percentage limits or an API key for a dollar budget.

| CLI | Native subscription | Metered API |
| --- | --- | --- |
| Claude Code · `claude` | Five-hour and weekly caps | Anthropic |
| Codex · `codex` | Five-hour and weekly caps | OpenAI |
| OpenCode · `opencode` | OpenCode Go, opt-in | OpenCode Console (formerly Zen), OpenRouter, DeepSeek, Anthropic or OpenAI |
| Antigravity · `agy` | Unavailable | Gemini Developer API |

### Subscription limits

**On the lender**, install Claude Code or Codex and sign in. For OpenCode Go, complete the [Go setup](#opencode-go-setup) first.

**On the borrower**, use the picker or specify the limits directly. This example requests one hour, 5% of the five-hour quota and 2% of the weekly quota.

```sh
agent-lend use opencode --source subscription --5h 5 --weekly 2 --hours 1
```

A **cap** limits how much a lease can use. A **reserve** sets aside part of the lender’s five-hour quota. Whichever limit comes first pauses borrowing.

![Example with a 5% lease cap and 25% reserve. At 40% used, the lease has five percentage points available. At 72%, it has only three.](assets/quota-limits.svg)

With a 25% reserve, borrowing pauses at 75% account usage. Starting at 40% leaves room for the full 5% lease. Starting at 72% leaves just three percentage points.

Lending also stops at 95% of the weekly quota. From 90% of either quota, borrowed requests run one at a time. If your account has paid credits on, lending stops earlier: see [Could a session cost money?](#faq)

These figures are estimates. Other account activity and delayed readings can affect them. Agent-lend checks limits between requests, so a reply already in progress can take you over a cap.

#### OpenCode Go setup

On the lender, install OpenCode and run `opencode auth login`. Select **OpenCode** and enter a Console API key covered by your Go plan.

**Before enabling Go**, turn off **Use balance** and set a **$0 paid-spend budget** in the workspace. Agent-lend can’t verify these settings. Otherwise, you could be charged after a limit is reached. See [Go overages](https://opencode.ai/docs/console/go/) and [Console budgets](https://opencode.ai/docs/console/budgets/).

```sh
opencode auth list
agent-lend config set lender.opencode_go_enabled true
```

Restart the service with `agent-lend service restart`, or relaunch `agent-lend lend` if you start it manually. Run `agent-lend doctor` to check availability.

Go currently uses `kimi-k3`. Its monthly limit still applies even if you have five-hour and weekly quota left.

### Metered requests

**On the lender**, install OpenCode and run `opencode auth login` to add an API key. Choose Anthropic for Claude Code or OpenAI for Codex. For [Antigravity](#antigravity), use the separate Gemini setup below.

**On the borrower**, choose **API key** in the picker or set a budget directly. This example allows up to $1 through OpenRouter.

```sh
agent-lend use opencode --source api-key --provider openrouter --usd 1.00
```

The lender reserves money before forwarding a request. If you have $0.15 left and a request could cost $0.20, it won’t go through. Use `--usd` separately from `--5h`, `--weekly`, `--tokens` and `--allow-rollover`.

Budgets rely on model prices built into agent-lend. They count as current for 180 days after their last review, then dollar budgets stop until **the lender** updates agent-lend. `agent-lend doctor` shows the date and warns 30 days before. To use your own prices instead, set `AGENT_LEND_USD_PRICING` to a file in the format of [pricing.json](internal/proxypolicy/pricing.json) for the lender’s service. Gemini prices always come from agent-lend.

<details>
<summary>Check allowed providers or enable OpenCode Console (formerly Zen)</summary>

Run `agent-lend config get lender.allowed_opencode_providers` to check which providers you allow. The defaults are `anthropic`, `deepseek`, `openai` and `openrouter`.

Add `opencode` to the providers you want to keep. The following example **replaces the entire list** and allows only OpenRouter and Console. Go subscription access has a [separate setting](#opencode-go-setup).

```sh
agent-lend config set lender.allowed_opencode_providers openrouter,opencode
```

</details>

### Antigravity

Antigravity uses the Gemini Developer API. Enter the key privately with `agent-lend config gemini` on the lender. On the borrower, run `agent-lend use agy --usd 2.00` for a $2 budget.

An Antigravity subscription can’t be lent. It was only available in chat mode, which has been removed.

## Manage sessions

![The lender dashboard shows a 25% reserve, an active Codex session and three ended leases.](assets/watch-dashboard.png)

| Task | Command |
| --- | --- |
| Check both roles on this machine | `agent-lend status` |
| Watch usage and revoke a selected lease with **r** | `agent-lend watch` |
| Print one dashboard snapshot | `agent-lend watch --once` |
| End a specific lease | `agent-lend stop <lease-id>` |
| Review paired machines | `agent-lend peers list` |
| Let a borrower have small leases without asking you | `agent-lend peers trust` |
| Request fresh approval | `agent-lend use --new` |
| Review available flags | `agent-lend use --help` |

### Trust a borrower

`agent-lend peers trust` lets one borrower have leases without asking you, up to limits you set:

```sh
agent-lend peers trust <name> --hours 2 --5h 10 --weekly 5
```

The limits cover **everything that borrower gets automatically**, not each request:

- A running lease counts with its full cap, because the borrower can still use all of it. Percentages are counted separately for each agent. Hours are the time left on all its running automatic leases together.
- An ended lease counts with the quota it really used, until that five-hour or weekly window resets. Counting nothing would let a borrower end and renew leases to use the limit again and again. Counting the full cap would block a borrower who reconnects after using very little. If some usage could not be measured, the full cap counts.
- A renewal after partial use gets what is left of the limit, so its cap can be lower than requested. Once the limit is used up, or a request goes over it, you get the normal approval dialog.

Leases you approve yourself don’t count. Metered and OpenCode Go requests always ask. A limit of 0 means no limit. `agent-lend peers untrust` turns this off.

### Run one prompt

Add a prompt to get one answer and return to your shell.

```sh
agent-lend use claude "explain what this project does"
```

This runs your own CLI’s non-interactive command: `claude --print`, `codex exec`, `opencode run` or `agy --print`. Your CLI’s permission settings still apply, so it may refuse actions it would normally ask about. Codex also refuses to run outside a Git repository. To add the CLI’s own flags, pass them after `--` instead of a prompt, for example `agent-lend use codex -- exec --skip-git-repo-check "explain this folder"`.

Piped input goes to your CLI. Any menus open on your terminal. Without a terminal, such as in a scheduled job, a new lease uses the lender’s default length and no cap of its own, so set the limits yourself:

```sh
cat error.log | agent-lend use claude --hours 1 --5h 5 -- -p "explain this error"
```

Ctrl+C lets your CLI finish for up to five seconds. Agent-lend then exits with code 130, or 143 if it was asked to terminate.

### Continue a conversation

Run `agent-lend history` on the borrower. Check the project and title, then press **Enter**. Continuing a conversation can send earlier messages through the lender.

![The history picker lists the lender, project, activity and title for four example sessions.](assets/history-resume.png)

A lease gives you access. Resuming a conversation also needs the original CLI history. If the lease has ended, agent-lend requests fresh approval.

Use `agent-lend history --list` for plain text or `agent-lend history --agent codex` to filter by agent.

## What each device can see

![Native mode sends requests from the borrower to the lender over TLS 1.3. The lender checks limits, authenticates with the provider over HTTPS and relays the response.](assets/native-request.svg)

Your coding CLI runs on your machine, in your project folder. The lender’s dashboard shows usage statistics, not your code or conversations.

Your CLI sends requests to the lender over an encrypted TLS 1.3 connection. The lender’s software can read the contents before forwarding them to the provider.

**Pair only with a lender you trust.** The model’s replies also come through the lender, and your CLI acts on them. A dishonest lender could change a reply to make your CLI read project files, send them back or do anything else your CLI allows without asking. Before you borrow, check which commands and edits your CLI approves automatically, and avoid modes that skip its permission prompts.

<details>
<summary>Compare what the borrower, lender and provider can see</summary>

| | Borrower | Lender | Provider |
| --- | --- | --- | --- |
| Project and shell | CLI uses local permissions | Only through your CLI, which acts on replies the lender relays | Only through your CLI |
| Prompts, code and tool output | CLI can send context automatically | Proxy processes requests | Receives requests |
| Login or API key | Uses a local proxy credential | Holds the provider credential | Authenticates the lender |
| Previous chats | Stored locally if supported | Sees included messages | Sees included messages |

</details>

<a id="provider-terms"></a>

## Responsible use

You choose who can borrow, for how long and with what limits. Your provider’s rules still apply. Some personal plans restrict access by other people even if you keep your login private. Check your plan before lending access.

[OpenAI](https://openai.com/policies/terms-of-use/) · [Anthropic](https://www.anthropic.com/legal/consumer-terms) · [Google](https://antigravity.google/terms/) · [OpenCode](https://opencode.ai/docs/console/go/)

## FAQ

<details>
<summary>Do I need to share my login details?</summary>

No. Your credentials stay on your machine. Your friend requests access, and you decide how much to lend and for how long.

</details>

<details>
<summary>Does the lender have access to my computer?</summary>

Not directly. Pairing doesn’t let the lender open your files or terminal. But the model’s replies pass through the lender, so a dishonest lender could make your CLI read files or run anything your CLI is set to allow without asking. [See what each device can do](#what-each-device-can-see).

</details>

<details>
<summary>Can my friend use more than I lend them?</summary>

Agent-lend pauses new requests when it detects that a limit has been reached. Usage estimates can vary, and a request already in progress can exceed the remaining allowance. You can revoke access at any time.

</details>

<details>
<summary>What happens if the lender goes offline?</summary>

Your session stays open and shows **RECONNECTING**. Agent-lend keeps trying the lender’s addresses, also after your own computer slept or changed networks, and continues on the same lease once it gets through. New requests wait up to 20 seconds, then fail with a message. If the lease ended or the lender removed your device in the meantime, the message says so.

A request that was already on its way is not sent again, because it may have been processed. Check the last result before retrying because an interrupted request may already have incurred charges. Run `agent-lend status` to check the lease or `agent-lend history` to find the conversation.

</details>

<details>
<summary>Can I keep working on the lender during a lease?</summary>

Yes. Both sessions can draw from the same quota, so your own activity may cause the borrowed session to pause sooner.

</details>

<details>
<summary>What happens when a quota window resets?</summary>

A fresh reading can clear a five-hour pause if the lease is still valid and weekly quota remains. By default, a lease stops at the weekly reset. Request `--allow-rollover` when creating the lease to continue across that reset.

</details>

<details>
<summary>Could a session cost money?</summary>

Yes, if you lend an API key: its requests bill you, up to the lease’s spending limit.

Claude and Codex plans can continue on paid credits after a plan limit. You can lend such a plan with credits on: borrowers get only its included usage, and lending stops before the limit.

| | Credits off | Credits on or unknown |
| --- | --- | --- |
| Five-hour quota | Your reserve (75% used by default) | The same, but at 80% at the latest |
| Weekly quota | 95% | 90% |

With credits on, very large requests stop earlier, and requests wait for a recent usage reading. If a reply shows that credits are being charged anyway, agent-lend cuts the account’s borrowed requests and pauses until the limits reset.

This can’t be a guarantee. Providers don’t publish plan sizes, so agent-lend estimates what a request can use. Credits could be charged if you use a lot of the plan yourself while a borrowed request runs, or if the provider reports usage late. To rule it out, turn usage credits off in claude.ai **Settings > Usage**. For Codex, we know of no switch.

To let borrowers continue on your credits, and accept that they can cost you money:

```sh
agent-lend config set lender.allow_usage_credits true
```

This applies to both plans.

For Go, see [OpenCode Go setup](#opencode-go-setup).

</details>

<details>
<summary>Can I revoke access immediately?</summary>

Yes. In `agent-lend watch`, select the lease and press **r**. This stops new requests. It can’t reverse charges or recall data already sent. To unpair a device, run `agent-lend peers remove <name>`. The other device drops you too, or catches up once it is back online.

</details>

## Troubleshooting

| Problem | Try this |
| --- | --- |
| Can’t reach the lender | Run `agent-lend doctor` on the lender. Check the service, network and firewall. The default port is TCP 7433. |
| Agent greyed out | Check the lender’s login and [billing setup](#agents-and-budgets). Go and paid Console access are separate. |
| “Chat mode was removed” | One device runs an older version or a script passes an old flag. Update agent-lend on both devices and use `agent-lend use` without `--chat`. |
| “Awaiting fresh usage” | The last reading expired or the provider hasn’t sent one yet. The first fresh reading sets the baseline. |
| “Billed to paid usage credits” | The lender’s Claude plan doesn’t include that model. Choose another one. Claude fast mode and extra-cost 1M context are turned off on borrowed plans, and requests run at standard speed and context. |
| “Plan has started using paid credits” | A limit was passed and credits were charged, so lending stopped. It resumes by itself once the limits reset. |
| “Usage could not be read; try again in a minute” | Paid credits may be on, and agent-lend needs a recent usage reading first. If it continues, run `agent-lend doctor` on the lender and check the login. |
| “An earlier request that just ended may have used most of what is left” | Agent-lend waits for a usage reading after a cancelled or failed request. Try again after the seconds it names. |
| “This request is too large for what is left” | It might not fit in the lender’s included usage. Start a new conversation or wait for the reset. |
| “Weekly quota is almost used up” | Lending stops at 95% of the lender’s weekly quota, or 90% while paid credits are on. Wait for the weekly reset. |
| “The lender’s plan is close to its limit” | Borrowed requests run one at a time near a limit. Try again when the current one ends. |
| “The lender doesn’t allow model …, which this request also names” | A tool such as Claude Code’s advisor uses a model outside `allowed_models`. Turn the tool off, or choose an allowed model for it. |
| “The lender just declined a request from you” | After a decline, new requests from that borrower are refused for 30 seconds. |
| “Too many requests waiting” | A borrower can have two requests waiting for an answer, and a lender six in all. Answer or cancel the open ones first. |
| “Too many connections from this device” | One borrower can hold 32 connections. Close some agents and try again. |
| “Can’t pass a prompt safely through …” | On Windows, prompts skip the `.cmd` files of npm, pnpm and Yarn 1. This one has another format. Start the agent without a prompt, or install its CLI with one of these tools. |
| No approval dialog | Check that the lender is signed in to a desktop session and notifications are available. |
| Can’t install a service from a temporary path | Run `npm install -g agent-lend`, then `agent-lend init`. |

## Upgrade or uninstall

<details>
<summary>Upgrade an npm installation</summary>

Finish active leases first. If the service starts automatically, run `agent-lend service uninstall` to stop it and remove its startup entry. This also frees the executable on Windows. For a foreground lender, press Ctrl+C.

```sh
npm install -g agent-lend@latest
agent-lend version
```

Use your original npm prefix. If you removed the service, run `agent-lend service install` and check `agent-lend service status`. Borrowers can skip the service commands.

</details>

<details>
<summary>Uninstall and manage retained data</summary>

1. End active leases with `agent-lend stop`. If retiring a device, remove it from its peers with `agent-lend peers remove <name>`.
2. If you want to delete borrowed-session history, run `agent-lend history --clear` before removing the CLI. The individual coding tools maintain their own histories.
3. Run `agent-lend service uninstall` if you enabled automatic startup, or stop the foreground process.
4. Run `npm uninstall -g agent-lend` with the original prefix. For a manual installation, remove the installed executables from your PATH directory.

Removing the package does not erase configuration, pairing records or provider credentials. Review those separately before transferring a device.

</details>

## Contributing

New to the code? Start with [CONTRIBUTING.md](CONTRIBUTING.md).

For a reproducible bug, [open an issue](https://github.com/Mahmoud-Alshinawy/agent-lend/issues/new) with your OS, architecture, `agent-lend version`, steps, expected behavior and actual result. Mention whether you were lending or borrowing. Remove invites, tokens, device names, addresses and private project details first.

<details>
<summary>Develop and test locally</summary>

Use Go 1.25 or newer. From a checkout, run the same core checks as the release workflow.

```sh
go vet ./...
go test -race -count=1 -timeout=90s ./...
go test -race -count=3 -timeout=90s -tags=integration ./tests/e2e/...
```

Keep changes focused. Include a regression test for a fix and describe what you verified in your pull request. Use test accounts or local fixtures, and label simulated results clearly.

</details>

### Reporting a security concern

Please keep exploit details, credentials and unredacted logs out of public issues. If **Report a vulnerability** is available in the repository's [Security tab](https://github.com/Mahmoud-Alshinawy/agent-lend/security), use it. Otherwise, open an issue asking the maintainer for a private reporting channel and wait for a private contact before sharing details.
