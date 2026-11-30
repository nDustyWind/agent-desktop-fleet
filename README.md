# adf: a fleet of desktops for AI agents


https://github.com/user-attachments/assets/2ab670bf-780c-468c-a540-9e14d5c19c3b


Run many lightweight, sandboxed Linux desktops on your own computer, give any agent the tools to
use them over MCP, and watch every one of them live. adf is infrastructure only: desktops, the
tools to use them, a browser driver, network controls and a console. Bring your own agent.

Each desktop is a [smolvm](https://github.com/smol-machines/smolvm) microVM running Xvfb, openbox,
Firefox and Chromium at 1280x800. Desktops are copies of a template, so they start in about a
second and share its memory until they change it. One background daemon owns the fleet. A small
agent inside each desktop takes screenshots, runs input and commands, tunnels to Chromium and
proxies the desktop's network, so adf doesn't start a new process on your computer for every
action. See [docs/architecture.md](docs/architecture.md).

**Status: early development (0.x releases).** Windows 10 and 11 (x64) is the primary platform.
macOS (Apple silicon) and Linux (KVM) are supported too.

## About this fork

This is a rebuild of [CodeGeek04/agent-desktop-fleet](https://github.com/CodeGeek04/agent-desktop-fleet),
which made adf: the CLI, MCP tools, console, skill and Cua-compatible server. On top of that, this
fork adds:

- **The adf daemon**: one process per user owns every desktop. It serves capacity checks that
  can't overshoot, an HTTP API, MCP over HTTP, the console and a live event feed.
- **A guest agent in every desktop**: actions, screenshots and commands take milliseconds instead
  of one runtime process each. On Windows it listens on a published port with a per-desktop token.
- **Windows first**: Windows Hypervisor Platform detection, frozen-template branching, host
  memory and CPU, no console windows, `install.ps1`, and workarounds for smolvm bugs on Windows.
- **Chromium driven over DevTools**: parallel tabs, isolated contexts with their own proxies, text
  snapshots with element refs, extraction, fan-out runs across desktops, and a CDP endpoint for
  Playwright and Puppeteer.
- **Egress per desktop**: upstream proxies with rotation and failover, allow and deny lists, and a
  strict mode that cuts off every way out except through adf. Proxy logins never enter the
  desktop.
- **Forks and profiles**: copy a running desktop in a second or two, or save it (logged in, with
  its windows open) as a profile to start new desktops from.
- **Recordings**: every action on a desktop, by agents, SDKs or people, with the screen before and
  after it, exported as a zip to replay, review or train on.
- **smolvm through its HTTP API**: the daemon runs `smolvm serve` behind mutual TLS, so runtime
  calls take milliseconds and stdin reaches commands on Windows too.
- **A redesigned console**, with a demo mode that needs no VMs, and browser tests that drive
  the real page.
- **Releases of its own**: versioned builds for Windows, macOS and Linux, the desktop image, and
  installers that follow each new release.

What has been tested, and what hasn't yet, is listed in
[docs/architecture.md](docs/architecture.md#tested-and-not-yet-tested). In short, the daemon, guest
agent, browser driver and egress have unit and end-to-end tests. The guest agent and its local
proxy have also run in real smolvm VMs on Windows. Chromium inside a full desktop has not yet been
run against a real VM, because a full desktop needs a PC with 16 GB of memory.

## Install

**Windows:** download and run
[`adf-setup-windows-x64.exe`](https://github.com/nDustyWind/agent-desktop-fleet/releases/latest/download/adf-setup-windows-x64.exe).
It needs no administrator rights and installs everything for your user: adf, the smolvm it is
tested with, both on your PATH, a Start menu entry for the console, and an uninstaller in
Windows' Apps list. It also offers (ticked by default) to add the adf skill to the coding agents
it finds and to get the desktop template ready. Desktops need the Windows Hypervisor Platform
(see [Requirements](#requirements)); if it is off the template step cannot finish, and
`adf doctor` says so. The installer is not code-signed yet, so Windows SmartScreen may show
"Windows protected your PC": choose *More info*, then *Run anyway*. Installing again over an
older version updates it. To script it:

```powershell
.\adf-setup-windows-x64.exe /VERYSILENT /SUPPRESSMSGBOXES                              # programs, skill and template
.\adf-setup-windows-x64.exe /VERYSILENT /SUPPRESSMSGBOXES /MERGETASKS="!skill,!init"   # programs only
```

Prefer a command line? The installer scripts download the latest release from this repository,
check its SHA-256 checksum, and install smolvm if it is missing:

```powershell
irm https://raw.githubusercontent.com/nDustyWind/agent-desktop-fleet/main/install.ps1 | iex   # Windows
```

```sh
curl -fsSL https://raw.githubusercontent.com/nDustyWind/agent-desktop-fleet/main/install.sh | sh   # macOS, Linux
```

- **Updating:** run the installer (or the script) again. It always takes the newest release; set
  `ADF_VERSION` (for example `0.2.0`) to make the script install a particular one.
- **Homebrew** (Apple silicon Macs, Linux):
  `brew tap ndustywind/adf https://github.com/nDustyWind/agent-desktop-fleet && brew install ndustywind/adf/adf`
- **Releases** and their notes are on the
  [releases page](https://github.com/nDustyWind/agent-desktop-fleet/releases); every change is
  listed in [CHANGELOG.md](CHANGELOG.md).

Then open a new terminal (an install changes the PATH only for terminals started afterwards) and run
`adf doctor`, which checks smolvm and hardware virtualization. A silent install that prepares the
desktop template waits for it, which can take a few minutes.

### Requirements

- **Windows 10 or 11 (x64):**
  - [smolvm 1.35.4](https://github.com/smol-machines/smolvm/releases/tag/v1.35.4)
    (`windows-x86_64`), which the installer and `install.ps1` install. To install it yourself, unzip it and put
    `smolvm.exe` on your PATH, or pass `--smolvm PATH`.
  - Don't use smolvm 1.37.0 to 1.37.7 on Windows: they cannot stop or restart machines
    ([smolvm#2473](https://github.com/smol-machines/smolvm/issues/2473)). `adf doctor` warns
    about them.
  - smolvm runs on the Windows Hypervisor Platform. If it is off, turn it on once from an
    administrator PowerShell, then restart:

    ```powershell
    Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform
    ```

- **macOS (Apple silicon) and Linux (x86_64 or arm64 with KVM: bare metal, or a cloud VM with
  nested virtualization):** smolvm 1.37 or newer from
  [its releases](https://github.com/smol-machines/smolvm), which `install.sh` installs.
- **Memory:** about 2 GB free for each full desktop, beyond the 2 GB adf keeps free for the
  computer itself.

### From source

With Go 1.25 (on Windows, run these in Git Bash):

```sh
git clone https://github.com/nDustyWind/agent-desktop-fleet
cd agent-desktop-fleet
sh scripts/build-agent.sh              # the guest agent, embedded in adf
go build -o bin/adf ./cmd/adf          # bin/adf.exe on Windows; put it on your PATH
adf doctor
```

To try the console without any of the above, run `adf console --demo`: it shows pretend
desktops and needs no smolvm or VMs.

## Quick start

```sh
adf init            # gets the desktop template ready (downloads a prebuilt image once)
adf create a b      # two running desktops
adf key a ctrl+l && adf type a "example.com" && adf key a Return
adf screenshot a    # writes a.png
adf console         # watch them live in your browser
adf rm a b
```

## Use with your coding agent

adf works with any MCP client. Two pieces make an agent good at it:

- the **MCP tools** (`adf mcp`);
- the **adf skill**, which teaches the agent to:
  - split a task across desktops and run them in parallel, within your computer's limits;
  - use the browser tools for web pages;
  - set proxies and network limits;
  - hand you control for logins or payments;
  - delete its desktops afterwards.

**Claude Code: install the plugin** (skill and MCP tools together):

```
/plugin install adf --marketplace nDustyWind/agent-desktop-fleet
```

Then ask in plain words, for example: "Use adf desktops to compare a long weekend in Seattle, San
Diego or Las Vegas: flights, hotels and things to do." The plugin starts `adf mcp`, so `adf` must
be on your PATH.

**Codex, Cursor, Gemini CLI, GitHub Copilot, OpenCode, Amp, Goose, Windsurf, Cline, Kiro:**

```sh
adf skill install            # copies the skill into every agent it finds (--dry-run to preview)
adf skill status             # exit 0 if the skill is installed, 1 if not
```

Or with the `skills` CLI: `npx skills add nDustyWind/agent-desktop-fleet --skill adf-desktops`.
Then add the MCP server (`adf skill install` prints the right command for each agent it finds):

| Agent | Command |
|---|---|
| Claude Code | `claude mcp add --scope user adf -- "$(command -v adf)" mcp` |
| Codex | `codex mcp add adf -- "$(command -v adf)" mcp` |
| Gemini CLI | `gemini mcp add -s user adf "$(command -v adf)" mcp` |
| GitHub Copilot CLI | `copilot mcp add adf -- "$(command -v adf)" mcp` |
| OpenCode | `opencode mcp add adf --global -- "$(command -v adf)" mcp` |
| Cursor and other JSON configs | `{ "mcpServers": { "adf": { "command": "/absolute/path/to/adf", "args": ["mcp"] } } }` |

Without the skill, agents still get short guidance from the server's own MCP instructions.

The tools:

| | |
|---|---|
| Desktops | `create_desktop`, `list_desktops`, `delete_desktop`, `start_desktop`, `pause_desktop`, `fleet_status` |
| Forks and profiles | `fork_desktop`, `save_profile`, `list_profiles`, `delete_profile` |
| Recordings | `recording_start`, `recording_stop`, `list_recordings` |
| Computer use | `screenshot`, `click`, `move_mouse`, `drag`, `scroll`, `type_text`, `press_key`, `cursor_position`, `run_command` |
| Browser | `browser_open`, `browser_tabs`, `browser_navigate`, `browser_snapshot`, `browser_act`, `browser_extract`, `browser_eval`, `browser_screenshot`, `browser_context`, `browser_close`, `browser_run` |
| Egress | `egress_set`, `egress_status`, `egress_clear`, `egress_flows` |

Actions return a screenshot of the result by default. An action on a paused or stopped desktop
wakes it. The browser and egress tools need the guest agent, which is on by default.

Every `adf mcp` is a thin client of the adf daemon, which the first adf command starts in the
background. The daemon also serves the same tools over streamable HTTP at
`http://127.0.0.1:7400/mcp`; `adf daemon status` prints the bearer token. For a separate endpoint
with a token you choose:

```sh
ADF_MCP_TOKEN=change-me adf mcp --http 127.0.0.1:7401   # endpoint: http://127.0.0.1:7401/mcp
```

## The browser: parallel tabs, scraping and testing

Every desktop also has Chromium, which adf drives over the DevTools protocol.

- **What the agent sees:** Chromium runs on the desktop's screen, so the console shows every tab.
  Agents work with text instead: a snapshot of the page in which links, buttons and fields carry
  refs such as `[ref=e12]`, and actions that target those refs.
- **Why text:** it is faster and more exact than screenshots and clicks, and one desktop runs many
  tabs at once.
- **When it starts:** the first time a browser command or tool needs it.

```sh
adf browser open qa https://example.com --snapshot     # prints the tab ID and the page outline
adf browser act qa TAB click --ref e12 --snapshot      # also fill, type, press, select, check, scroll, back, wait
adf browser extract qa TAB --format markdown           # or text, html, links, or fields:
adf browser extract qa TAB --selector .product --field title=h2 --field url=a@href --field price=.price
adf browser screenshot qa TAB --full-page -o page.png
```

**Contexts** are isolated profiles inside one Chromium. Each has its own cookies and storage, and
optionally its own proxy, including `user:pass@` proxies.

- `adf browser open qa URL --isolated --proxy http://user:pass@host:port` opens a tab in a fresh
  context that closes with it.
- `adf browser context qa --proxy ...` makes a context to reuse.
- With egress on, a context's proxy runs through the host's gateway, so its login never reaches
  the desktop.
- Tabs opened without a context share the desktop's default profile. A login you make there
  through the console is available to later tabs.

**Fan-out runs** load many URLs in parallel across desktops and return every result in order.

- Each page gets its own tab and, unless `--shared`, its own context.
- A failed page is retried once, through the next proxy when you rotate several.

```sh
adf browser run --desktop a,b --urls-file urls.txt --concurrency 8 \
  --proxies-file proxies.txt --field title=h1 -o results.json
```

**Playwright and Puppeteer** can connect to a desktop's Chromium through the daemon.
`adf browser cdp qa` prints the endpoint. It carries the daemon's token, so treat it as a secret:

```js
const browser = await chromium.connectOverCDP(endpoint)   // Playwright
```

For Playwright MCP, use `npx @playwright/mcp --cdp-endpoint ENDPOINT`. The DevTools port listens
only on the desktop's loopback. The daemon reaches it through the guest agent, so nothing is
exposed on your computer or network.

## Fork desktops and save profiles

A desktop can be copied while it runs. Each copy starts in about a second with the source's
memory and disk as they are: open windows, browser tabs, logins and files. Then it goes its own
way.

```sh
adf fork a b c                  # b and c start as copies of a; a keeps running
adf profile save login shop     # save a desktop (say, logged in to a site) as a profile
adf create w1 w2 w3 --profile shop
adf profile ls
adf profile rm shop             # desktops created from it keep working
```

- **Log in once, branch many:** log in to a site in the console, save the desktop as a profile,
  and create as many desktops from it as you need.
- **Try several paths from one point:** fork a desktop before a risky step, or before splitting
  work between agents that need the same setup.
- **Egress rules:** a fork gets its source's rules.
- **Strict mode:** a desktop with strict egress cannot be forked, because smolvm cannot branch a
  machine with an allow list. Fork or save it before turning strict mode on.
- **Agents** get the same as the `fork_desktop`, `save_profile`, `list_profiles` and
  `delete_profile` tools, and `create_desktop` takes a `profile`.

Measured on Windows with smolvm 1.35.4 (small alpine machines): a fork in 2 s, saving a profile in
1.3 s, and a desktop from a profile in 0.9 s.

## Record trajectories

Record a desktop to keep every action on it, each with a frame of the screen before and after it:
clicks, typing, keys, scrolls, screenshots, commands and browser actions, whether an agent, an SDK
or a person in the console did them. Export a recording to replay it, review it or train on it.

```sh
adf record start w1 --note "book a flight"   # --redact-text keeps typed text out
# ... agents work on w1 ...
adf record stop w1
adf record ls
adf record show w1-20261128-101500           # the steps, one per line
adf record export w1-20261128-101500         # a zip: recording.json, steps.jsonl, frames/
```

- **Each step** has its time, who acted (`agent`, `console`, `cua`, `api` or the name an SDK sends
  in `X-Adf-Source`), the action and its parameters, whether it worked, and its frames.
- **Frames are shared:** when actions come quickly, a step's after frame is the next step's
  before frame. A screenshot an agent takes is itself the frame. So a run costs about one JPEG
  per action.
- **Agents** get `recording_start`, `recording_stop` and `list_recordings`.
- **Recording runs in the daemon** and ends when the desktop is deleted. A daemon that stops
  while recording keeps what it had; the recording is marked interrupted.
- Recordings are kept under the adf folder (`%APPDATA%\adf\recordings` on Windows,
  `~/Library/Application Support/adf/recordings` on macOS) until `adf record rm`.

## Egress: proxies, rotation and allow lists per desktop

Each desktop can have egress rules:

- **Upstream proxies:** HTTP, HTTPS or SOCKS5, with logins.
- **Rotation**, with failover:
  - sticky: one proxy per desktop until it fails;
  - round-robin: the next proxy for every connection.
- **Allow and deny lists** of hosts, IPs and CIDR ranges.
- **Named routes:** a second way out that an app picks by name.
- **Strict mode:** nothing leaves the desktop except through adf.

```sh
adf create a --proxy http://user:pass@proxy.example:8080 --strict
adf egress set b --proxies-file proxies.txt --rotate round-robin --allow example.com
adf egress set c --route eu=socks5://user:pass@eu.example:1080   # a second, named way out
adf egress show a          # rules (passwords hidden), counters, proxies that failed lately
adf egress flows a         # recent connections: where, through which proxy, bytes, refusals
adf egress strict a off
adf egress clear a
```

How it works:

- **The local proxy:** adf runs a small proxy inside the desktop (HTTP and SOCKS5 on
  `127.0.0.1:3128`). The desktop's Chromium and the commands adf runs use it. Other apps can use
  it too: `http_proxy` and the rest are set for `adf exec`.
- **Decided on the host:** every connection is decided and dialed on your computer, so proxy
  passwords never enter the desktop.
- **Strict mode:** limits the desktop's own network to its loopback, so apps that ignore the
  proxy get no network at all. Turning it on restarts a running desktop once if the desktop was
  started without an allow list.
- **Your own network:** direct connections never reach your computer's loopback or link-local
  addresses (such as cloud metadata). `--block-private` keeps them off private networks too.
- **Ads and trackers:** `--block-trackers` (`block_trackers` in the MCP tool) refuses a built-in
  list of ad, retargeting and audience-measurement hosts
  ([`internal/egress/trackers.txt`](internal/egress/trackers.txt)). It leaves CDNs, consent tools,
  captchas and tag managers alone. News and video pages then load a fraction of the scripts: one
  ad-heavy front page went from 1.7 GB to 1.05 GB of a desktop's memory with the same content.
  What is and is not covered: the list matches host names. For direct connections adf also follows a name's CNAME
  chain and refuses a first-party-looking alias of a listed host or of a vendor known for
  cloaking, such as Adobe Analytics (`smetrics.example.com` aliased to `2o7.net` or `omtrdc.net`) or
  Criteo's `dnsdelegation.io` ([`cloaktargets.txt`](internal/egress/cloaktargets.txt); those hosts
  are only refused when reached through an alias, so Adobe Target and similar keep working when a
  site asks for them directly). That lookup is cached, capped at 1.5 s, and a failed lookup
  allows the connection. A resolver that returns only the end of an alias chain, as some
  non-Windows ones do, cannot reveal an intermediate hop.
  Through an upstream proxy adf does not resolve the name by default (that would tell your DNS
  resolver every name, which defeats a privacy proxy), so only the requested name is checked and
  cloaking is not caught. Opt in with `--cname-check` (`cname_check`): `local` asks your
  computer's resolver, so **your local DNS sees every host name** the desktop visits; `doh` sends
  one DNS-over-HTTPS query per new name to an endpoint, **through the same upstream proxy** the
  connection will use (one rotation step per connection, so with round-robin the query and the connection share a proxy and only that proxy sees the name), so the local resolver never sees it (the endpoint and the proxy do). Redirects from the endpoint are not followed (a redirect counts as a failure). The
  endpoint must speak the JSON API (`application/dns-json`). The default is Cloudflare's
  `https://cloudflare-dns.com/dns-query`; change it with `--cname-doh URL` (`cname_doh`) or
  `ADF_CNAME_DOH_URL` in the daemon's environment. Only the host name is sent, with no cookies
  or user agent. Both modes need `--block-trackers`, share the 1.5 s cap, the 10-minute cache (kept per mode and per endpoint, so one desktop's
  endpoint never vouches for a name to another) and the fail-open rule, and skip names that were already refused. Not covered: a tracker requested
  by IP literal is not blocked (there is no usable list of tracker addresses); use
  `--block-ip-literals` (`block_ip_literals`) to refuse every connection to a bare IP address
  unless an `--allow` IP or range matches it. Numeric spellings such as `0x7f000001`, `2130706433`, `017700000001` and `127.1` count as IP literals and are matched by the address they denote; they are never sent to DoH. That is for locked-down tasks: it breaks pages and
  apps that use IP URLs, such as local dev servers and websockets to an address (loopback and
  link-local are refused for direct connections anyway; private networks only with
  `--block-private`).
- **Saved rules:** rules are kept in adf's data folder and come back when the daemon restarts.
  They are removed with their desktop.

`--proxies-file` (or `-` for stdin) keeps proxy passwords out of your shell history.

## The daemon

```sh
adf daemon status   # address, token location, console link, smolvm API or CLI, guest agents
adf daemon stop     # desktops keep running; the next adf command starts the daemon again
adf daemon run      # run it in the foreground instead, with logs on the terminal
adf console --new-token  # replace the console token (restarts the daemon; old console links stop working)
```

One daemon per user owns every desktop. Capacity checks, the machine list and the connection to
each desktop's guest agent live there, so ten agents creating desktops at once cannot overshoot
your limits.

- **Access:** the daemon listens on 127.0.0.1 only. Its address and token are in `daemon.json` in
  adf's folder (`%AppData%\adf` on Windows), readable only by you.
- **Logs:** a daemon started in the background logs to `daemon.log` in the same folder.
- **Retries are safe, even across a restart:** every POST carries an idempotency key, so a retry
  after a cut connection does not run a command twice. The daemon journals the keys it started
  (hashed, with responses up to 64 KB) in `idempotency.log` in the same folder, readable only by
  you. If a daemon dies or is replaced (a crash, `adf console --new-token`) after starting a
  request, a retry on the new one returns a finished answer from the last 2 minutes, or HTTP 409
  "this request was started by a previous adf daemon and may have run; check its effect instead
  of repeating it" for one that had no answer yet (kept for 10 minutes). Check what the command
  did (for example a file it creates) before running it again.
- **smolvm:** the daemon runs `smolvm serve` and drives smolvm through its HTTP API, so lists and
  commands take a few milliseconds instead of about 70 ms for a CLI process each. Only adf can
  reach it (mutual TLS on loopback). If it is not available, adf uses the CLI.
- **Without it:** set `ADF_DAEMON=off` to run everything in-process.

The HTTP API is described in [docs/architecture.md](docs/architecture.md#api-v1).

## Watch and take over: the console

```sh
adf console
```

Opens a local page with every desktop live, its CPU and memory, and the latest agent action.

- A desktop gets a thin amber outline while an agent acts on it, and a red one while you
  have control. Its lamp and state text say the same in words.
- Filter the wall to desktops that are active, asleep or need attention (their last action
  failed), and pick small, medium or large screens.
- Click a desktop to watch it closely or follow its activity feed.
- Press "Take control" to use your own mouse and keyboard on it.
- It works on phones and tablets too.

Agent actions from every `adf mcp` process (for example, each Claude Code session) show up as
they happen. The daemon serves the page on 127.0.0.1 only. The link `adf console` prints carries a
token that opens the console but not the rest of the API. The token is kept in `console.token` in
adf's folder (limited to your user, also on Windows), survives daemon restarts and is replaced
automatically after 30 days. If a link leaked, `adf console --new-token` replaces it now: the
daemon restarts, desktops keep running, and the old link is refused.

To work on the console itself, `adf console --demo` serves it on pretend desktops, with no VMs
and no daemon: their screens are drawn by adf, show the clicks and typing they get, and
simulated agents keep the activity feed moving. Add `--web internal/console/web` in a clone of
adf to serve the page from disk, so edits show on reload.

## Coming from Cua Cloud

Cua Cloud, the hosted sandboxes of [trycua/cua](https://github.com/trycua/cua), shut down on 18
October 2026. `adf cua-server` serves the same API for adf desktops, so code written for Cua Cloud
runs after changing environment variables:

```sh
adf cua-server      # serves http://127.0.0.1:8000 and prints a token and these variables
```

**cua-computer 0.5.19**, with `Computer(os_type="linux", provider_type="cloud", name="a")`. Create
the desktop first (`adf create a`), then set:

```sh
export CUA_API_KEY=TOKEN
export CUA_API_BASE=http://127.0.0.1:8000       # the /v1/vms API
export CUA_API_BASE_URL=http://127.0.0.1:8000   # the commands
```

Set them before Python starts, because cua-computer reads `CUA_API_BASE` on import. Releases
before 0.5.19 cannot be pointed at another server this way, so upgrade to 0.5.19.

**cua-sandbox 0.8.0 or earlier**, with `Sandbox.create`, `Sandbox.ephemeral` or `Sandbox.connect`:

```sh
export CUA_API_KEY=TOKEN
export CUA_BASE_URL=http://127.0.0.1:8000
```

`Sandbox.ephemeral(Image.linux())` creates a desktop named `cua-` plus six random characters, and
deletes it at the end of the block. A `~/.cua/credentials` file takes priority over `CUA_API_KEY`.

Notes on the server:

- **Naming the desktop:** requests use `X-Container-Name`, which both clients send, or a
  `/d/NAME/` base URL. With a single desktop no name is needed.
- **Activity:** every command appears in `adf console` as a Cua agent action, and a paused or
  stopped desktop wakes on the next command.
- **Other addresses:** on an address other than 127.0.0.1, set the token with `--token` or
  `ADF_CUA_TOKEN`. The server refuses to start without one.

Supported:

- screenshots (PNG and JPEG);
- clicks, mouse button down and up, drags and scrolling;
- typing, keys, hotkeys, and key down and up;
- `run_command` with a timeout, and the file commands;
- the `/v1/vms` calls to create, list, start, stop, suspend, restart and delete.

Not supported:

- Windows and macOS sandboxes;
- the current Cua SDK (`cua-sandbox` 0.9.0 and later), which cannot reach this API;
- the WebSocket API, used by cua-computer before 0.4 and by the TypeScript SDK;
- clipboard, window management, `launch` and `open`;
- terminals (PTY) and `/playwright_exec`.

Sizes and regions in create requests are ignored: every desktop is 1280x800.

## Demo

```sh
scripts/demo.sh     # needs the Claude Code CLI; about $1 with Sonnet
```

Four Claude Code agents work at once, each on its own desktop, while the console shows them:

- `qa-problem` and `qa-error` test a demo shop ([saucedemo.com](https://www.saucedemo.com), made
  for test automation) under two test accounts and report the bugs they find.
- `office` looks up data on Wikipedia, then builds a table with a `SUM` formula and a chart in
  LibreOffice Calc, a native Linux app the script installs first.
- `shop` buys a backpack but stops at the final button. Take control of it in the console and
  press Finish yourself; the agent notices and confirms the order.

In a test run, the two QA agents found 5 and 6 real bugs. The other two built the spreadsheet and
confirmed the human's order. Each agent took 42 to 83 s, and the run cost $0.97 in total.

## Room and limits

`adf status` shows free memory, desktops by state, the limits and how many more desktops fit.
Agents get the same from the `fleet_status` tool.

Measured on an Apple M5 with 24 GB:

| | CPU | Host memory | Disk |
|---|---|---|---|
| Idle desktop | 0.1% of one core | 200 to 450 MB | about 10 MB |
| Paused desktop | none | none | about 450 MB |

- **Speed:** a desktop is created in 0.5 to 1 s, pauses in about 6 s and resumes in 2 to 3 s with
  its windows intact.
- **Idle desktops:** desktops with no activity for 10 minutes are paused automatically. The next
  action resumes them.
- **Memory guard:** a new or waking desktop is refused, with advice, when it would leave the
  computer short of memory.

**Linux:** on an AWS c8i.4xlarge with nested virtualization, desktops share even more memory:
about 72 MB of host memory each. smolvm 1.37.7 cannot resume a paused desktop on Linux
([smolvm#2477](https://github.com/smol-machines/smolvm/issues/2477), fixed upstream after
1.37.7). So there, pausing stops the desktop instead (files kept, windows closed) and idle
desktops keep running. Set `ADF_PAUSE=1` with a smolvm that has the fix.

**Windows:**

- **Memory:** the defaults keep 2 GB free for Windows itself. On a PC with 8 GB and a browser open,
  that can leave no room at all. Lower `ADF_RESERVE_MB` if you know you have headroom; a full
  desktop needs about 2 GB free.
- **Guest agent speed**, measured with smolvm 1.35.4:
  - an exec in 2 ms, where a `smolvm machine exec` takes about 3 s;
  - a ping round trip in 0.2 ms;
  - a tunnel at about 160 MiB/s.

| Variable | Default | Meaning |
|---|---|---|
| `ADF_DAEMON` | on | `off` runs every command in-process, without the daemon |
| `ADF_DAEMON_ADDR` | 127.0.0.1:7400 | where the daemon serves its API, MCP and the console |
| `ADF_DAEMON_TOKEN` | random | the daemon's API token, if you want a fixed one |
| `ADF_HOME` | per-user folder | adf's folder for the daemon state, activity log and egress rules (separate fleets, tests) |
| `ADF_AGENT` | on | `off` drives desktops with one runtime exec per action instead of the guest agent (no browser or egress) |
| `ADF_AGENT_TRANSPORT` | `tcp` on Windows, `exec` elsewhere | how adf reaches guest agents |
| `ADF_FREEZE_SOURCE` | `1` on Windows | branch desktops from a paused template; `0` or `1` overrides |
| `ADF_FORKABLE` | on | `0` creates desktops that cannot be forked or saved as profiles |
| `ADF_SMOLVM_API` | on | `0` makes the daemon use the smolvm CLI instead of `smolvm serve` |
| `ADF_RESERVE_MB` | 2048 | memory always kept free for the computer itself |
| `ADF_DESKTOP_MB` | 512 | memory budgeted per desktop |
| `ADF_MAX_DESKTOPS` | none | hard cap on running desktops |
| `ADF_IDLE_PAUSE` | 10m | pause desktops idle this long; `0` turns it off |
| `ADF_PAUSE` | unset | set to `1` to pause on Linux once smolvm can resume there |
| `ADF_IMAGE` | prebuilt | `build` builds the template from Debian; a URL or file uses that image |

## Develop

```sh
sh scripts/build-agent.sh                                          # the guest agent adf embeds
go build -o bin/adf ./cmd/adf
go test ./...                                                      # unit and end-to-end tests
go test -tags integration -timeout 20m ./tests/integration/ -v    # needs smolvm and a hypervisor
ADF_SMOLVM=/path/to/smolvm go test -tags integration -run TestRealAgent ./internal/agentclient -v
```

- **Without `scripts/build-agent.sh`:** adf still works, but desktops use one runtime exec per
  action instead of the guest agent.
- **Browser tests** run against a local Chrome, Edge or Chromium (set `ADF_TEST_CHROME` to pick
  one). They are skipped when none is found, and with `-short`. The console's browser tests
  drive the real page against the demo fleet. `ADF_UI_SHOTS=/absolute/dir go test
  ./internal/console -run UIScreenshots` saves pictures of it at phone, tablet and desktop widths.
- **The console's design rules** are in [DESIGN.md](DESIGN.md).
- **Line endings:** the repository keeps LF on every platform (`.gitattributes`), because the
  embedded shell scripts run inside Linux guests.

### Releasing

Versions follow [Semantic Versioning](https://semver.org); until 1.0, a minor version may change
behaviour.

1. Add the version's section to [CHANGELOG.md](CHANGELOG.md) and merge it to `main`.
2. Tag `main` and push the tag: `git tag -a v0.3.0 -m "adf v0.3.0" && git push origin v0.3.0`.
3. The release workflow tests and builds adf for every platform and creates the release as a
   draft with that changelog section as its notes. A Windows job then builds the setup program
   (`scripts/build-installer.ps1`, from `installer/adf.iss`), installs and uninstalls it as a
   test (`scripts/test-installer.ps1`), and adds it to the draft with its checksum. Only then is
   the release published and the Homebrew formula updated, so the installers never see a release
   without the setup program.

A tag such as `v0.3.0-rc.1` publishes a prerelease, which the installers skip.

To try the whole pipeline without publishing anything, open Actions > Release > Run workflow and
leave `dry_run` ticked (its default). The workflow builds and tests everything, including the
Windows installer, and keeps the archives, `checksums.txt` and the installer as workflow
artifacts (7 days); it creates no release and leaves the formula alone. Unticking `dry_run` on a
tag ref repeats the real release for that tag. `scripts/test-release-flow.ps1` runs the same
workflow steps locally against a fake `gh` and a throwaway local origin (Windows, Git Bash and
Inno Setup 6; it installs and uninstalls the setup program a few times).

When the desktop
image changes, bump `image.Version` in `internal/image/image.go` and push a tag `image-vN` to
the same commit, which publishes the image that `adf init` downloads.

## Roadmap

1. **A recording viewer** in the console.
2. **Verification on more hardware**: the full desktop and Chromium on a PC with 16 GB, and the
   smolvm API on macOS.

## Repository layout

- `cmd/adf`, `internal/`: the `adf` CLI, daemon, API, MCP server, web console and Cua-compatible server
- `cmd/adf-agent`, `internal/agent`, `internal/agentproto`, `internal/agentclient`: the guest agent and its protocol
- `internal/browser`, `internal/cdp`: the Chromium driver (tabs, contexts, snapshots, extraction, fan-out) and its DevTools client
- `internal/egress`: the egress gateway (rules, rotation, failover, upstream proxies, flows); `egress/proxy`: the local proxy the agent runs
- `internal/console`: the web console; `internal/console/demo`: the pretend fleet behind `adf console --demo`
- `install.ps1`, `install.sh`, `scripts/`, `Formula/`, `.github/workflows/`: installers, release build, Homebrew formula, CI and releases
- `skills/`: the adf skill (`adf skill install` embeds it); `plugin/`, `.claude-plugin/`: the Claude Code plugin
- `tests/integration/`: end-to-end tests against real smolvm VMs
- `docs/architecture.md`: how adf works; `DESIGN.md`, `PRODUCT.md`: the console's design and product notes; `CHANGELOG.md`: every release

## License

Apache-2.0 (see `LICENSE`). adf was created by
[CodeGeek04](https://github.com/CodeGeek04/agent-desktop-fleet); this fork changes and extends it
as described above.
