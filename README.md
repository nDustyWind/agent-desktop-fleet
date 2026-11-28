# adf: a fleet of desktops for AI agents


https://github.com/user-attachments/assets/2ab670bf-780c-468c-a540-9e14d5c19c3b





Run many lightweight, sandboxed Linux desktops on your own computer, give any agent the tools to
use them over MCP, and watch every one of them live. adf is infrastructure only: desktop
lifecycle, computer-use tools and a console. Bring your own agent.

Each desktop is a [smolvm](https://github.com/smol-machines/smolvm) microVM running Xvfb, openbox
and Firefox at 1280x800. Desktops are copies of a template, so they start in about a second and
share its memory until they change it. One background daemon owns the fleet, and a small agent
inside each desktop takes screenshots and runs input without starting a new process on your
computer for every action. See [docs/architecture.md](docs/architecture.md).

Status: early development. Windows 10 and 11 (x64) is the primary platform; macOS (Apple
silicon) and Linux (KVM) are supported too.

## Install

**Windows 10 or 11 (x64)**, in PowerShell:

```powershell
irm https://raw.githubusercontent.com/CodeGeek04/agent-desktop-fleet/main/install.ps1 | iex
```

The script installs `adf.exe` and smolvm to `%LOCALAPPDATA%\Programs\adf` (it checks the published
SHA-256), adds them to your PATH and runs `adf doctor`. No administrator rights are needed, except
once to turn on the Windows Hypervisor Platform, which smolvm runs on, if it is off:

```powershell
Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform   # administrator PowerShell, then restart
```

On Windows, smolvm cannot keep a branch source running, so desktops are branched from a frozen
(paused) template; adf does this for you (`ADF_FREEZE_SOURCE`).

**macOS and Linux:**

```sh
curl -fsSL https://raw.githubusercontent.com/CodeGeek04/agent-desktop-fleet/main/install.sh | sh
```

The script installs `adf` to `~/.local/bin` (it checks the published SHA-256) and installs smolvm
if it is missing. Or with Homebrew:

```sh
brew tap CodeGeek04/adf https://github.com/CodeGeek04/agent-desktop-fleet
brew install CodeGeek04/adf/adf
```

Supported: Windows 10 and 11 on x64 with the Windows Hypervisor Platform, Apple silicon Macs, and
Linux on x86_64 or arm64 with KVM (bare metal, or a cloud VM with nested virtualization). The binaries are not notarized; installs through the script or
Homebrew are not quarantined, but if you download an archive in a browser, clear the quarantine
flag with `xattr -d com.apple.quarantine adf`.

## Quick start

```sh
adf doctor          # checks smolvm and hardware virtualization
adf init            # gets the desktop template ready (downloads a prebuilt image once)
adf create a b      # two running desktops
adf key a ctrl+l && adf type a "example.com" && adf key a Return
adf screenshot a    # writes a.png
adf console         # watch them live in your browser
adf rm a b
```

## Use with your coding agent

adf works with any MCP client. Two pieces make an agent good at it: the **MCP tools** (`adf mcp`)
and the **adf skill**, which teaches the agent to split a task across desktops, stay within your
computer's limits, run desktops in parallel, hand you control for logins or payments, and delete
its desktops afterwards.

**Claude Code: install the plugin** (skill and MCP tools together):

```
/plugin install adf --marketplace CodeGeek04/agent-desktop-fleet
```

Then ask in plain words, for example: "Use adf desktops to compare a long weekend in Seattle, San
Diego or Las Vegas: flights, hotels and things to do." The plugin starts `adf mcp`, so `adf` must
be on your PATH. If you added the server with `claude mcp add` before, remove that copy with
`claude mcp remove adf`.

**Codex, Cursor, Gemini CLI, GitHub Copilot, OpenCode, Amp, Goose, Windsurf, Cline, Kiro:**

```sh
adf skill install            # copies the skill into every agent it finds (--dry-run to preview)
```

Or with the `skills` CLI: `npx skills add CodeGeek04/agent-desktop-fleet --skill adf-desktops`.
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

`adf mcp` serves these tools: `create_desktop`, `list_desktops`, `delete_desktop`,
`start_desktop`, `pause_desktop`, `fleet_status`, `screenshot`, `click`, `move_mouse`, `drag`,
`scroll`, `type_text`, `press_key`, `cursor_position` and `run_command`. Actions return a
screenshot of the result by default, and an action on a paused or stopped desktop wakes it.
With the daemon it also serves the browser tools: `browser_open`, `browser_tabs`,
`browser_navigate`, `browser_snapshot`, `browser_act`, `browser_extract`, `browser_eval`,
`browser_screenshot`, `browser_context`, `browser_close` and `browser_run` (see
[the browser](#the-browser-parallel-tabs-scraping-and-testing)).

Every `adf mcp` is a thin client of the adf daemon, which the first adf command starts in the
background. The daemon also serves the same tools over streamable HTTP at
`http://127.0.0.1:7400/mcp`; `adf daemon status` prints the bearer token. For a separate endpoint
with a token you choose:

```sh
ADF_MCP_TOKEN=change-me adf mcp --http 127.0.0.1:7401   # endpoint: http://127.0.0.1:7401/mcp
```

## The browser: parallel tabs, scraping and testing

Every desktop also has Chromium, which adf drives over the DevTools protocol. Chromium runs on the
desktop's screen, so the console shows every tab, but agents work with text: a snapshot of the
page in which links, buttons and fields carry refs such as `[ref=e12]`, and actions that target
those refs. That is faster and more exact than screenshots and clicks, and one desktop runs many
tabs at once. Chromium starts the first time a browser command or tool needs it.

```sh
adf browser open qa https://example.com --snapshot     # prints the tab ID and the page outline
adf browser act qa TAB click --ref e12 --snapshot      # also fill, type, press, select, check, scroll, back, wait
adf browser extract qa TAB --format markdown           # or text, html, links, or fields:
adf browser extract qa TAB --selector .product --field title=h2 --field url=a@href --field price=.price
adf browser screenshot qa TAB --full-page -o page.png
```

**Contexts** are isolated profiles inside one Chromium, each with its own cookies, storage and,
optionally, its own proxy (including `user:pass@` proxies; adf answers the proxy's login).
`adf browser open qa URL --isolated --proxy http://user:pass@host:port` opens a tab in a fresh
context that closes with it; `adf browser context qa --proxy ...` makes one to reuse. Tabs opened
without a context share the desktop's default profile, so a login made there (by you, through the
console) is available to later tabs.

**Fan-out runs** load many URLs in parallel across desktops, each page in its own tab and, unless
`--shared`, its own context, and return every result in order. Failed pages are retried once,
through the next proxy when you rotate several:

```sh
adf browser run --desktop a,b --urls-file urls.txt --concurrency 8 \
  --proxies-file proxies.txt --field title=h1 -o results.json
```

**Playwright and Puppeteer** can connect to a desktop's Chromium through the daemon.
`adf browser cdp qa` prints the endpoint; it carries the daemon's token, so treat it as a secret:

```js
const browser = await chromium.connectOverCDP(endpoint)   // Playwright
```

or `npx @playwright/mcp --cdp-endpoint ENDPOINT` for Playwright MCP. The DevTools port listens on
the desktop's loopback only; the daemon reaches it through the guest agent, so nothing is exposed
on your computer or network.

## Egress: proxies, rotation and allow lists per desktop

Each desktop can have egress rules: upstream proxies (HTTP, HTTPS or SOCKS5, with logins), rotated
sticky (one proxy per desktop until it fails) or round-robin (the next proxy per connection) with
failover, allow and deny lists of hosts, IPs and CIDR ranges, and strict mode.

```sh
adf create a --proxy http://user:pass@proxy.example:8080 --strict
adf egress set b --proxies-file proxies.txt --rotate round-robin --allow example.com
adf egress set c --route eu=socks5://user:pass@eu.example:1080   # a second, named way out
adf egress show a          # rules (passwords hidden), counters, proxies that failed lately
adf egress flows a         # recent connections: where, through which proxy, bytes, refusals
adf egress strict a off
adf egress clear a
```

adf runs a small local proxy inside the desktop (HTTP and SOCKS5 on `127.0.0.1:3128`). The
desktop's Chromium and the commands adf runs use it, and other apps can (`http_proxy` and the
rest are set for `adf exec`). Every connection is decided and dialed on your computer, so proxy
passwords never enter the desktop. **Strict** mode closes every other way out: the desktop's own
network is limited to its loopback, so apps that ignore the proxy get no network at all. Turning it
on restarts a running desktop once if it was started without an allow list. Direct connections
never reach your computer's loopback or link-local (cloud metadata) addresses, and
`--block-private` keeps them off private networks too.

Browser contexts with their own proxy (`--isolated --proxy ...`) go through the same gateway: adf
adds a named route for the context and points it at its own local port, so the proxy login stays
on the host there too. Rules are kept in adf's data folder and come back when the daemon restarts.
Agents get the same controls as the `egress_set`, `egress_status`, `egress_clear` and
`egress_flows` MCP tools.

## The daemon

```sh
adf daemon status   # address, token location, console link, guest agent connections
adf daemon stop     # desktops keep running; the next adf command starts the daemon again
adf daemon run      # run it in the foreground instead, with logs on the terminal
```

One daemon per user owns every desktop: capacity checks, the machine list and the connection to
each desktop's guest agent live there, so ten agents creating desktops at once cannot overshoot
your limits. It listens on 127.0.0.1 only; its address and token are in `daemon.json` in adf's
folder (`%AppData%\adf` on Windows), readable only by you. A daemon started in the background
logs to `daemon.log` there. Set `ADF_DAEMON=off` to run everything in-process as before. The
HTTP API is described in [docs/architecture.md](docs/architecture.md).

## Watch and take over: the console

```sh
adf console
```

Opens a local page with every desktop live, its CPU and memory, and the latest agent action. A
desktop's border turns amber while an agent acts on it. Click a desktop to watch it closely,
follow its activity feed, or press "Take control" to use your own mouse and keyboard on it.
Agent actions from every `adf mcp` process (for example, each Claude Code session) show up as
they happen. The daemon serves the page on 127.0.0.1 only, and the link `adf console` prints
carries a token that opens the console but not the rest of the API.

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

`Sandbox.ephemeral(Image.linux())` creates a desktop named `cua-` and six random characters and
deletes it at the end of the block. A `~/.cua/credentials` file takes priority over `CUA_API_KEY`.

Requests name their desktop with `X-Container-Name`, which both clients send, or with a `/d/NAME/`
base URL; with a single desktop no name is needed. Every command appears in `adf console` as a Cua
agent action, and a paused or stopped desktop wakes on the next command. On an address other than
127.0.0.1, set the token with `--token` or `ADF_CUA_TOKEN`: the server refuses to start without one.

Supported: screenshots (PNG and JPEG), clicks, mouse button down and up, drags, scrolling,
typing, keys and hotkeys, key down and up, `run_command` with a timeout, the file commands, and
the `/v1/vms` calls to create, list, start, stop, suspend, restart and delete. Not supported:
Windows and macOS sandboxes, the current Cua SDK (`cua-sandbox` 0.9.0 and later, which cannot
reach this API), the WebSocket API (used by cua-computer before 0.4 and the TypeScript SDK),
clipboard, window management, `launch` and `open`, terminals (PTY) and `/playwright_exec`. Sizes
and regions in create requests are ignored: every desktop is 1280x800 with Firefox.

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

In a test run they found 5 and 6 real bugs, built the spreadsheet, and confirmed the human's
order, in 42 to 83 s each, for $0.97 in total.

## Room and limits

`adf status` shows free memory, desktops by state, the limits and how many more desktops fit.
Agents get the same from the `fleet_status` tool.

Measured on an Apple M5 with 24 GB:

| | CPU | Host memory | Disk |
|---|---|---|---|
| Idle desktop | 0.1% of one core | 200 to 450 MB | about 10 MB |
| Paused desktop | none | none | about 450 MB |

A desktop is created in 0.5 to 1 s, pauses in about 6 s and resumes in 2 to 3 s with its windows
intact. Desktops with no activity for 10 minutes are paused automatically; the next action
resumes them. A new or waking desktop is refused, with advice, when it would leave the computer
short of memory.

On Linux (an AWS c8i.4xlarge with nested virtualization) desktops share even more memory, about
72 MB of host memory each. smolvm 1.37.7 cannot resume a paused desktop on Linux
([smolvm#2477](https://github.com/smol-machines/smolvm/issues/2477), fixed upstream after
1.37.7), so there pausing stops the desktop instead (files kept, windows closed) and idle
desktops keep running; set `ADF_PAUSE=1` with a smolvm that has the fix.

On Windows the defaults keep 2 GB free for Windows itself. On a PC with 8 GB of memory and a
browser open that can leave no room at all; lower `ADF_RESERVE_MB` if you know you have headroom.

| Variable | Default | Meaning |
|---|---|---|
| `ADF_DAEMON` | on | `off` runs every command in-process, without the daemon |
| `ADF_DAEMON_ADDR` | 127.0.0.1:7400 | where the daemon serves its API, MCP and the console |
| `ADF_DAEMON_TOKEN` | random | the daemon's API token, if you want a fixed one |
| `ADF_HOME` | per-user folder | adf's folder for the daemon state and activity log (separate fleets, tests) |
| `ADF_AGENT` | on | `off` drives desktops with one runtime exec per action instead of the guest agent |
| `ADF_FREEZE_SOURCE` | `1` on Windows | branch desktops from a paused template; `0` or `1` overrides |
| `ADF_RESERVE_MB` | 2048 | memory always kept free for the computer itself |
| `ADF_DESKTOP_MB` | 512 | memory budgeted per desktop |
| `ADF_MAX_DESKTOPS` | none | hard cap on running desktops |
| `ADF_IDLE_PAUSE` | 10m | pause desktops idle this long; `0` turns it off |
| `ADF_PAUSE` | unset | set to `1` to pause on Linux once smolvm can resume there |
| `ADF_IMAGE` | prebuilt | `build` builds the template from Debian; a URL or file uses that image |

## Build from source

Requires Go 1.25 and smolvm 1.37 or newer. On Windows, run the scripts from Git Bash.

```sh
sh scripts/build-agent.sh                                          # the guest agent adf embeds (optional)
go build -o bin/adf ./cmd/adf                                      # bin/adf.exe on Windows
go test ./...                                                      # unit tests
go test -tags integration -timeout 20m ./tests/integration/ -v    # needs smolvm and a hypervisor
```

Without `scripts/build-agent.sh`, adf still works, but desktops use one runtime exec per action
instead of the guest agent. The browser tests run against a local Chrome, Edge or Chromium (set
`ADF_TEST_CHROME` to pick one) and are skipped when none is found. The repository keeps LF line
endings on every platform
(`.gitattributes`), because the embedded shell scripts run inside Linux guests.

Releases: push a `vX.Y.Z` tag to build archives, publish them and update `Formula/adf.rb`. Push an
`image-vN` tag (matching `image.Version`) to publish the prebuilt desktop image.

## Repository layout

- `cmd/adf`, `internal/`: the `adf` CLI, daemon, API, MCP server, web console and Cua-compatible server
- `cmd/adf-agent`, `internal/agent`, `internal/agentproto`, `internal/agentclient`: the guest agent and its protocol
- `internal/browser`, `internal/cdp`: the Chromium driver (tabs, contexts, snapshots, extraction, fan-out) and its DevTools client
- `internal/egress`: the egress gateway (rules, rotation, failover, upstream proxies, flows) and, in `egress/proxy`, the local proxy the agent runs
- `install.ps1`, `install.sh`, `scripts/`, `Formula/`: installers, release build and Homebrew formula
- `skills/`: the adf skill (`adf skill install` embeds it); `plugin/`, `.claude-plugin/`: the Claude Code plugin
- `docs/superpowers/plans/`: implementation plans
- `reports/`, `research_notes/`, `spike/`: research and the runtime evaluation behind the design

License: Apache-2.0 (see `LICENSE`).
