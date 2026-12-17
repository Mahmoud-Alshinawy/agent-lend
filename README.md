# agent-lend

**Put your friend’s spare AI tokens to work.**

[![npm version](https://img.shields.io/npm/v/agent-lend?color=16877c)](https://www.npmjs.com/package/agent-lend)
[![GitHub release](https://img.shields.io/github/v/release/Mahmoud-Alshinawy/agent-lend)](https://github.com/Mahmoud-Alshinawy/agent-lend/releases/latest)
[![Release checks](https://github.com/Mahmoud-Alshinawy/agent-lend/actions/workflows/release.yml/badge.svg)](https://github.com/Mahmoud-Alshinawy/agent-lend/actions/workflows/release.yml)

If your [provider allows sharing](#provider-terms), borrow a friend’s unused quota or lend them some of yours. Set a time limit, keep a reserve, and end access from either device.

The **lender** holds the provider login or API key. The **borrower** requests a temporary session called a **lease**. In native mode, your editor, project files, shell, and agent CLI stay on the borrower. The lender can see the requests it forwards, including any code the agent sends.

![The laptop requests a one-hour lease. The desktop approves it, then the lease appears in the lender dashboard.](assets/lease-demo.gif)

*The top terminal requests a lease. The bottom terminal monitors it.* [Replay the 15-second demo](assets/lease-demo.gif)

<details>
<summary>How the demo was recorded</summary>

The GIF and screenshots show agent-lend 0.2.0 running on Linux. Two isolated profiles paired over loopback. The request, KDE approval dialog and dashboard are real. The recording uses dummy credentials and a stand-in coding CLI, so no model request was made. Device names, project history and quota readings are examples. The recording hides the lease ID.

</details>

[Quick start](#quick-start) · [Compatibility](#compatibility) · [Budgets](#agents-and-budgets) · [Sessions](#manage-sessions) · [Privacy](#what-each-device-can-see) · [Provider terms](#provider-terms) · [FAQ](#faq) · [Troubleshooting](#troubleshooting) · [Upgrade or uninstall](#upgrade-or-uninstall) · [Contribute](#contributing)

> **Before pairing**, check that your provider permits your intended use. A lease controls what the other device can do. It does not grant anyone a license to use your account.

## Quick start

### The 60-second version

Already have Node.js 18+, a coding CLI and two machines on the same private network? Run `npm install -g agent-lend` on both, then pair them once.

| Step | Lender · desktop | Borrower · laptop |
| --- | --- | --- |
| 1 | Run `agent-lend init`. Choose lending and automatic startup. | Open a terminal in your project. |
| 2 | Run `agent-lend invite`. Send the output privately. | Run the complete `agent-lend join …` command you received. |
| 3 | Review the request when it appears. | Run `agent-lend use`, pick an agent and request a budget. |
| 4 | Approve the request and follow usage with `agent-lend watch`. | Work in your CLI. Run `agent-lend stop` when finished. |

Next time, start at step 3. If you chose manual startup, run `agent-lend lend` on the desktop first.

<details>
<summary><strong>Step-by-step setup, alternative installers and approval screenshots</strong></summary>

### 1. Install on both devices

With Node.js 18 or newer and npm, run the same commands on Linux, macOS or Windows.

```sh
npm install -g agent-lend
agent-lend version
```

The npm package selects a native binary for x64 or ARM64. Install the coding CLI you plan to run on the borrower, and set up the corresponding provider login or API key on the lender. Use a private network that connects the two devices, such as your LAN or Tailscale.

<details>
<summary>Install without npm</summary>

Download the matching archive and checksums from [GitHub Releases](https://github.com/Mahmoud-Alshinawy/agent-lend/releases/latest). Put the executable on your PATH. On Windows, keep `agent-lendd.exe` beside `agent-lend.exe` for background lending.

You can also review and run the [Linux and macOS installer](install.sh) or the [Windows installer](install.ps1).

To build from a checkout with Go 1.25 or newer, run `go install ./cmd/agent-lend`. On Windows, also run `go install -ldflags "-H=windowsgui" ./cmd/agent-lendd`.

</details>

### 2. Pair once

**On the lender**, run the setup wizard, choose the lending role and decide how much of your five-hour quota to keep in reserve.

```sh
agent-lend init
```

Choose automatic startup or run `agent-lend lend` in a separate terminal. While the lender is running, check its setup and create an invite.

```sh
agent-lend doctor
agent-lend invite
```

**On the borrower**, run the complete `agent-lend join …` command printed by the lender. Treat the single-use invite as a secret. Keep it out of screenshots, issue reports and shared logs.

### 3. Request a lease

Open a terminal in the project you want to work on and run the picker.

```sh
agent-lend use
```

Choose the lender, agent and available billing source. Greyed-out entries explain what the lender is missing. In this example, Claude and Codex are selectable.

![The agent picker shows two available CLIs and explains why OpenCode and Antigravity are unavailable.](assets/agent-picker.png)

**On the lender**, check the requesting device, duration, billing source and limits before approving. Deny unexpected requests. The dialog below shows a two-hour request with separate five-hour and weekly caps.

![Linux approval dialog for laptop-win requesting 10% of the five-hour quota and 15% of the weekly quota.](assets/approval-popup.png)

Once approved, the native CLI opens on the borrower. To end the lease early, run `agent-lend stop`. Closing the CLI can leave the lease available for reconnection.

</details>

## When to use it

- **Work from a second machine.** Keep an authorized API key on your desktop and run the CLI against a checkout on your laptop. The desktop must stay awake and reachable.
- **Put a budget on a code review.** For an approved team project, request a small USD allowance for a review. The lender can monitor the session and end it early.
- **Keep capacity for later.** Set a reserve before a long refactor so the borrowed session pauses while you still have room for your own work.

## Compatibility

| Platform | Native packages | What we verified for 0.2.0 |
| --- | --- | --- |
| Linux | x64, ARM64 | x64 npm install, user service, pairing and borrowing |
| Windows | x64, ARM64 | x64 npm install, Task Scheduler, approval dialogs and pairing |
| macOS | Apple Silicon, Intel | Both builds packaged. Native installation, LaunchAgent startup and approvals still need testing. |

Linux and Windows ARM64 packages have not been tested on hardware. Package availability alone does not confirm that a desktop integration works.

**Have a Mac?** [Try the native test checklist and post your results in issue #1](https://github.com/Mahmoud-Alshinawy/agent-lend/issues/1). Even an installation-only report helps. No paid requests are required.

## Agents and budgets

Choose **subscription** when you want to limit a share of an eligible account allowance. Choose **API key** for metered requests with a USD budget. The table describes what the software supports. Check [provider terms](#provider-terms) separately.

| CLI | Subscription | Metered API |
| --- | --- | --- |
| Claude Code · `claude` | Five-hour and weekly caps | Anthropic |
| Codex · `codex` | Five-hour and weekly caps | OpenAI |
| OpenCode · `opencode` | OpenCode Go, opt-in | OpenCode Console (formerly Zen), OpenRouter, DeepSeek, Anthropic or OpenAI |
| Antigravity · `agy` | Experimental lender-hosted `--chat` | Gemini Developer API in native mode |

### Subscription limits

For example, request a one-hour OpenCode Go lease with a 5% five-hour cap and a 2% weekly cap.

```sh
agent-lend use opencode --source subscription --5h 5 --weekly 2 --hours 1
```

- **Caps** are percentage points of the full account window. If the first reading is 40% used, a 5% cap corresponds to roughly 45% used when this lease is the only activity. Concurrent usage and delayed provider updates can change the estimate.
- **Reserve** protects the lender's remaining five-hour allowance. With a 25% reserve, lending can pause at 75% account usage even when the lease has budget left.
- **Timing** matters. Limits apply between requests. A response already in progress can exceed a percentage or token limit. A missing reading means usage is unknown. The first fresh reading establishes a baseline.

![Example with a 5% lease cap and 25% reserve. At 40% used, the lease has five percentage points available. At 72%, it has only three.](assets/quota-limits.svg)

In the second example, the lender has already used 72% of the window. The reserve starts at 75%, so only **three percentage points** remain for the lease. Both examples assume no other activity and enough weekly quota.

**OpenCode Go setup.** On the lender, first confirm that the correct Console workspace has **Use balance** disabled and a **$0 paid-spend budget**. Agent-lend cannot verify those settings. Go can otherwise charge the workspace after a limit is reached. See [Go allowances and overages](https://opencode.ai/docs/console/go/) and [Console budgets](https://opencode.ai/docs/console/budgets/).

```sh
opencode auth list
agent-lend config set lender.opencode_go_enabled true
agent-lend service restart
agent-lend doctor
```

If you started the lender manually, relaunch it instead of restarting the service. Go uses the OpenCode Console credential, checks the five-hour, weekly and monthly windows, and currently uses `kimi-k3`. The monthly allowance still applies even when both shorter windows have room.

### Metered requests

For an authorized OpenRouter setup, request a one-dollar budget.

```sh
agent-lend use opencode --source api-key --provider openrouter --usd 1.00
```

The lender checks provider access and pricing, reserves funds before forwarding a request, and reconciles the reservation against reported usage. A request can be refused while money remains if its estimated maximum cost exceeds the available balance. Keep provider-side spending controls in place.

Use `--usd` separately from `--5h`, `--weekly`, `--tokens`, `--turns` and `--allow-rollover`. For Antigravity, use `agent-lend config gemini` on the lender and `agent-lend use agy --usd 2.00` on the borrower. Antigravity selects its source by mode rather than the `--source` flag.

## Manage sessions

![The lender dashboard shows a 25% reserve, an active Codex session and three ended leases.](assets/watch-dashboard.png)

| Task | Command |
| --- | --- |
| Check both roles on this machine | `agent-lend status` |
| Watch usage and revoke a selected lease with **r** | `agent-lend watch` |
| Print one dashboard snapshot | `agent-lend watch --once` |
| End a specific lease | `agent-lend stop <lease-id>` |
| Review paired machines | `agent-lend peers list` |
| Request fresh approval | `agent-lend use --new` |
| Review available flags | `agent-lend use --help` |

### Continue a conversation

Run `agent-lend history` on the borrower. Select a project and conversation with the arrow keys, then press **Enter**. An ended lease needs fresh authorization. A saved conversation also needs its original CLI history to remain available.

![The history picker lists the lender, project, activity and title for four example sessions.](assets/history-resume.png)

Use `agent-lend history --list` for plain text or `agent-lend history --agent codex` to filter. Reconnecting to a lease and resuming a conversation are separate actions. Review the project and title first because continuing can send earlier messages through the lender.

## What each device can see

![Native mode sends requests from the borrower to the lender over TLS 1.3. The lender checks limits, authenticates with the provider over HTTPS and relays the response.](assets/native-request.svg)

In **native mode**, the agent talks to a local proxy on the borrower. Agent-lend carries requests over a paired TLS 1.3 connection. The lender authenticates upstream using its own credentials and returns the provider's response. The borrower does not need a copy of the lender's provider key.

The lender handles the request contents. Prompts, file excerpts, tool output and conversation history can all pass through it. Pair only with a machine you trust to handle that data.

| In native mode | Borrower | Lender | Model provider |
| --- | --- | --- | --- |
| Local project and shell | The CLI uses your local permissions. | No direct filesystem access through the proxy. | No direct filesystem access through the proxy. |
| Prompts, code excerpts and tool results | Chooses what to send, including automatic CLI context. | Can read the forwarded contents. | Receives the contents sent for inference. |
| Provider login or API key | Uses a local proxy credential. | Holds the upstream credential. | Authenticates the lender's account. |
| Previous conversations | Stored by the CLI when supported. | Can see history included in a new request. | Can see history included in a new request. |

In **chat mode** (`--chat`), the agent runs on the lender. Check which workspace and tools it can access before sending a prompt. This is a different execution environment from running a native CLI in your local project.

## Provider terms

**Does keeping the key on one machine make every use permissible?** No. Providers can restrict who uses an account, how software handles authentication, and whether a third party may route requests. Those restrictions can apply even when the other device never receives a key.

- **OpenAI** prohibits making a personal account available to someone else. Business customers also have restrictions on reselling or leasing account access. See the [Terms of Use](https://openai.com/policies/terms-of-use/) and [Services Agreement](https://openai.com/policies/services-agreement/).
- **Anthropic** restricts account sharing and third-party handling of Claude.ai credentials. Its developer rules prohibit routing consumer subscription requests on behalf of other users. Do not assume a subscription proxy is authorized, even between your own devices. Review the [Consumer Terms](https://www.anthropic.com/legal/consumer-terms) and [Claude Code authentication rules](https://code.claude.com/docs/en/legal-and-compliance).
- **Google** permits supported use of the unmodified Antigravity runtime, including headless operation. It prohibits pooling individual entitlements across users, using those credentials outside the official runtime, and turning the harness into a raw inference proxy. See the [Antigravity terms](https://antigravity.google/terms/).
- **OpenCode** distinguishes the subscriber, workspace keys and individual team members. Check [Go plan coverage](https://opencode.ai/docs/console/go/) before choosing a workspace or key.

For a team, use the provider's authorized seats or an API arrangement that explicitly covers your users and application. A USD budget alone does not authorize redistribution. If the agreement does not cover your setup, use the provider's official client or obtain permission first.

## FAQ

<details>
<summary>Can my account be suspended?</summary>

Yes. Providers may restrict or suspend accounts for unauthorized sharing, proxying or resale. Keeping the credential on the lender does not remove that risk. Check the [rules for your provider](#provider-terms) before you pair.

</details>

<details>
<summary>Can the lender read my code?</summary>

The lender can read whatever the CLI sends, including code it adds to a prompt automatically. In native mode, pairing alone does not give the lender a file browser on your machine. Review [what each device can see](#what-each-device-can-see) before working with confidential code.

</details>

<details>
<summary>Can the borrower get my API key?</summary>

The native proxy authenticates upstream on the lender. The borrower receives a local proxy credential. A lease still allows real requests against the account. Never paste secrets into a conversation, and rotate a key through the provider if you suspect exposure.

</details>

<details>
<summary>What happens if the lender goes offline?</summary>

New requests cannot reach the provider through that lender. An interrupted response may be incomplete. When the lender returns, run `agent-lend status` and check the last result before retrying. Use `agent-lend history` to find the conversation. Reconnecting does not undo earlier charges or file changes.

</details>

<details>
<summary>Can I keep working on the lender during a lease?</summary>

Yes, subject to your plan. Both sessions can draw from the same account window. Your activity can affect the borrower's estimated usage and cause a pause sooner than expected.

</details>

<details>
<summary>What happens when a quota window resets?</summary>

A five-hour pause can clear once a fresh reading confirms the reset and the lease is still valid. A weekly limit or an expired lease can still block requests. By default, the lease stops at the weekly reset. Request `--allow-rollover` up front if you need approval to continue across it.

</details>

<details>
<summary>Could a session cost money?</summary>

Yes. Metered requests use the lender's paid account. Some subscriptions also allow paid overages. Check the billing source in the approval dialog, disable unwanted overages with the provider and set a provider-side spending limit. For Go, follow the [workspace setup steps](#subscription-limits).

</details>

<details>
<summary>Can I revoke access immediately?</summary>

On the lender, select the lease in `agent-lend watch` and press **r**, or run `agent-lend stop <lease-id>`. Revocation cannot recall data or charges already sent upstream. To prevent future requests from a paired device, run `agent-lend peers remove <name>`.

</details>

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| The lender is unreachable | Run `agent-lend service status` and `agent-lend doctor` on the lender. Check the private network route and firewall for TCP port 7433, the default. |
| An agent is greyed out | Run `agent-lend doctor` on the **lender**. Check the installed CLI, active login, allowed providers and billing source. A Go subscription and Console credits are separate options. |
| Usage says “awaiting fresh usage” | No recent provider reading is available. This can happen before a first request or after an older reading expires. |
| No approval appears | Check that the lender has an interactive desktop session and that its notification system is available. Check `agent-lend watch` before retrying. |
| The service installer rejects an ephemeral path | Install globally with `npm install -g agent-lend` and run `agent-lend init` from that installation. |

## Upgrade or uninstall

<details>
<summary>Upgrade an npm installation</summary>

Check `agent-lend status` and finish active sessions first. If you use the background service, run `agent-lend service uninstall` before updating. This stops the daemon and removes its startup entry, which also frees the running executable on Windows. For a foreground lender, stop `agent-lend lend` with Ctrl+C.

```sh
npm install -g agent-lend@latest
agent-lend version
```

Use the same npm prefix you used originally. If you removed an auto-start entry, run `agent-lend service install` followed by `agent-lend service status`. Borrower-only machines can skip the service commands.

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
