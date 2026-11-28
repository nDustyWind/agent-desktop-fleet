# adf architecture

adf has three parts: a **daemon** that owns the fleet, a **guest agent** inside every desktop,
and **front ends** (CLI, MCP, Cua server, web console) that are clients of the daemon.

```
 agents / people                         host                                   each desktop (microVM)
 ────────────────    ──────────────────────────────────────────────────    ──────────────────────────
 Claude Code ─┐
 Codex ───────┼─ adf mcp (stdio) ─┐
 Cursor ──────┘                   │       adf daemon (one per user)
 SDKs, scripts ── HTTP /v1 ───────┼──►  ┌──────────────────────────────┐   long-lived     ┌───────────┐
 MCP over HTTP ── /mcp ───────────┤     │ fleet.Manager (limits, list) │   smolvm exec    │ adf-agent │
 adf CLI ─────────────────────────┤     │ agent pool (1 conn/desktop) ─┼──── -i stream ──►│  X11 grab │
 Cua SDK ── adf cua-server ───────┤     │ event bus → activity.jsonl   │                  │  exec     │
 browser ── console (/) ──────────┤     │ idle pauser, stats collector │                  │  /proc    │
 Playwright ── /v1/.../cdp ───────┘     │ browser manager (CDP) ───────┼── dial tunnel ──►│  tunnels ─┼─► Chromium
                                        └──────────────┬───────────────┘                  └───────────┘   :9222
                                                       │ smolvm CLI (create, branch, pause, ...)
                                                       ▼
                                                     smolvm  (WHP on Windows, HVF on macOS, KVM on Linux)
```

## Why a daemon

Before, every `adf mcp` process (one per agent session), the console and `adf cua-server` each had
their own `fleet.Manager`. Capacity checks were per process, so two agents could both pass the
check and overload the computer; each process listed machines on its own; and idle pausing
depended on a shared log file. Now one process owns all of that:

- **Admission is atomic.** `Manager.reserve` makes the capacity check and the reservation one step,
  and counts desktops that were admitted but are not running yet. This fixed a real race inside a
  single process too (`TestConcurrentCreatesRespectMaxRunning`).
- **Machine lists are shared.** Concurrent callers share one `smolvm machine ls`. In the daemon a
  list is reused for 2 s, and every change the Manager makes invalidates it.
- **Activity has one bus.** Every front end's events reach `events.Bus`, which appends to
  `activity.jsonl`, tracks each desktop's latest activity for the idle pauser, and pushes to live
  subscribers (`GET /v1/events/stream`).

The first adf command starts the daemon in the background (`daemon.Connect`). A file lock in adf's
folder makes sure there is only one; clients that race to start it all end up on the same one. On
Windows the daemon is started detached, without a console window, and outside the parent's job
object when the job allows it, so closing the terminal or the agent host does not kill it.

## Why a guest agent

Before, every action was a new `smolvm machine exec` process on the host, which started `xdotool`
or `scrot` in the guest; a screenshot also wrote a temp file. Starting processes is expensive on
Windows in particular. `adf-agent` (about 1.4 MB compressed, built for amd64 and arm64 and embedded
in adf) runs once per desktop and keeps one connection:

- **Transport:** on Linux and macOS, a long-lived `smolvm machine exec -i -- adf-agent serve
  --stdio`. On Windows, smolvm does not forward stdin to `machine exec`, so the agent listens on
  TCP port 7300 in the guest instead (`serve --listen`, started with `machine exec -d`), and each
  desktop publishes that port on its own host loopback port, recorded in the `adf.agent-port`
  label. The template publishes the port too, because only a machine with a published port (a
  virtio-net device rather than TSI) can be branched into children that publish ports. A TCP
  connection must first send a token, an HMAC of the desktop's name under a secret kept in adf's
  data folder (`agent.key`); the agent reads its token file on every connection, so a copied
  desktop takes a new token without a restart. `ADF_AGENT_TRANSPORT=tcp|exec` overrides the
  choice. Either way, a connection counts only after a request is answered: a hello alone once
  hid a stream that carried output but no input. The protocol (`internal/agentproto`)
  multiplexes many concurrent requests over the stream: `"AF" | header length | body length |
  JSON header | raw body`, so screenshots and stdin travel without base64.
- **Screenshots** come straight from the X server (`GetImage`) and are encoded in the guest, with
  scrot as a fallback. **Commands** (xdotool for input, anything for `run_command`) start as local
  guest processes. **Stats** come from `/proc` in one call instead of two runtime execs.
- **Streams:** `stream_start` pushes JPEG frames at up to 30 fps and skips frames that did not
  change. The daemon serves them as MJPEG at `GET /v1/desktops/{name}/stream`.
- **Safety of fallbacks:** if the agent cannot be reached, adf uses the old exec path. A request is
  retried that way only if it never reached the agent (`agentproto.ErrNotSent`); a connection lost
  mid-request is reported instead, so a click or a purchase is never repeated.
- **Never slower:** `Pool.Get` never waits for a handshake. Without a live connection it starts one
  in the background and the current action uses exec. Desktops whose agent cannot start are left
  alone with exponential backoff (20 s up to 5 min).
- **Installation:** the template gets the agent when it is provisioned (`Manager.PrepareGuest`), so
  every branch has it; older desktops get it on first contact, and an agent of an older version
  is replaced and reconnected once. On Windows the binary goes in with `smolvm machine cp`. The
  next prebuilt image bakes it in (`internal/image/Dockerfile` now builds from the repository
  root).

## The browser

Agents that work on web pages do better with text than with pixels, and one desktop can run many
tabs at once where it has only one mouse. So every desktop has Chromium, and the daemon drives it
over the Chrome DevTools Protocol (`internal/cdp`, `internal/browser`).

- **Reaching Chromium:** Chromium listens for DevTools on 127.0.0.1:9222 inside the guest only.
  The agent protocol has a `dial` method that opens a tunnel, a `net.Conn` multiplexed over the
  agent's existing stream with flow-control windows (`agentproto.Channel`). The daemon's CDP
  WebSocket runs through it, so nothing is listening on the host or the network.
- **Starting on demand:** the first browser call runs a start script (`browser/launch.go`) that
  starts Chromium on the desktop's display with a persistent profile, flags that stop background
  tabs from being throttled, and `--no-sandbox` (the microVM is the sandbox). Chromium is in
  image version 5; on a desktop from an older image, the first call installs it (once, about a
  minute).
- **Tabs and contexts:** one CDP connection per desktop, with a flattened session per tab.
  Contexts are `Target.createBrowserContext`, each with its own cookie jar and optionally its own
  `proxyServer`. Proxy logins are answered through `Fetch.authRequired`, so `user:pass@` proxies
  work without extensions.
- **Snapshots** (`browser/js/snapshot.js`) turn the DOM into an outline of headings, text and
  interactive elements, each element tagged with a ref (`[ref=e12]`) that stays valid until the
  page navigates. Actions resolve the ref to the element's center and send real input events
  (`Input.dispatchMouseEvent`, `Input.dispatchKeyEvent`), so pages see a person-like click; `fill`
  sets the value and fires the input events frameworks listen for.
- **Extraction** (`browser/js/extract.js`) returns text, Markdown, HTML, links, or records: one
  per repeated item, with fields given as `NAME=SELECTOR[@attr]`.
- **Fan-out** (`browser.Run`) spreads URLs over desktops with a concurrency limit per desktop.
  Each page gets its own tab and, unless shared, its own context, so pages share no cookies; a
  failed page is retried once, through the next proxy when rotating.
- **Bring your own driver:** `/v1/desktops/{name}/cdp` proxies the raw DevTools protocol, so
  Playwright (`connectOverCDP`), Puppeteer and Playwright MCP connect to the desktop's Chromium
  through the daemon.

## Windows

- smolvm runs on the Windows Hypervisor Platform. `adf doctor` checks it through
  `WinHvPlatform.dll` and says how to turn it on.
- smolvm cannot keep a branch source running on Windows, so desktops branch with
  `--freeze-source`: the template is paused and each desktop starts from its checkpoint. A frozen
  template counts as a ready branch source and is never restarted (`Manager.FreezeSource`).
- Host memory and CPU come from `GlobalMemoryStatusEx` and `GetSystemTimes`, so capacity limits
  work. Windows has no load average; `load` is the number of busy cores.
- Every child process is started with `CREATE_NO_WINDOW` (`internal/proc`), so the daemon never
  flashes console windows.
- The daemon listens on loopback TCP with a bearer token rather than a Unix socket; the token is
  in `%AppData%\adf\daemon.json`, protected by the user profile's ACL.
- `install.ps1` installs adf and smolvm without administrator rights and verifies the SHA-256.

## API v1

All routes need `Authorization: Bearer TOKEN` (from `daemon.json`). Errors are
`{"error": "...", "kind": "..."}` with kinds such as `not_found`, `exists`, `no_capacity`,
`invalid_name`, `invalid_input`, `exit`, `runtime`, `transport` and `timeout`; the Go client turns
them back into errors that `errors.Is` and `errors.As` recognize.

| Route | |
|---|---|
| `GET /v1/info` | version, pid, OS, console and MCP URLs |
| `GET /v1/template`, `POST /v1/template/ensure`, `POST /v1/template/warm` | the desktop template |
| `GET /v1/capacity` | host memory and CPU, desktops by state, room left |
| `GET /v1/desktops`, `POST /v1/desktops {"name"}` | list, create |
| `DELETE /v1/desktops/{name}`, `POST .../start`, `.../stop`, `.../sleep` | lifecycle |
| `POST /v1/desktops/{name}/act` | one action: `{"action": "click", "x": 10, "y": 20}` and the others in `api.Action` |
| `GET /v1/desktops/{name}/screenshot?format=png\|jpeg&quality=N` | an image |
| `GET /v1/desktops/{name}/stream?fps=N&quality=N` | live MJPEG |
| `POST /v1/desktops/{name}/exec {"argv", "stdin"}` | run a command; a non-zero exit is `kind: exit` with stdout and stderr |
| `GET /v1/desktops/{name}/usage` | CPU and memory |
| `POST /v1/events`, `GET /v1/events?cursor=N`, `GET /v1/events/stream` | activity: record, read, live (SSE) |
| `GET /v1/agents` | guest agent connections |
| `GET`, `POST /v1/desktops/{name}/browser/tabs` | list tabs, open one `{"url", "context", "new_context": {"proxy"}, "wait"}` |
| `DELETE .../browser/tabs/{tab}`, `POST .../tabs/{tab}/navigate` | close a tab, load a URL |
| `POST .../tabs/{tab}/snapshot`, `.../act`, `.../extract`, `.../eval` | describe, act on, extract from, run JavaScript in a tab |
| `GET .../tabs/{tab}/screenshot?full_page=1` | a PNG of the page |
| `GET`, `POST /v1/desktops/{name}/browser/contexts`, `DELETE .../contexts/{id}` | isolated contexts, optionally with a proxy |
| `POST /v1/browser/run` | fan-out over many URLs and desktops |
| `/v1/desktops/{name}/cdp` (WebSocket) | the raw DevTools protocol, for Playwright and Puppeteer |
| `POST /v1/shutdown` | stop the daemon |
| `/mcp` | the MCP tools over streamable HTTP |

Long calls (`ensure`, `warm`, create, start) stream `{"progress": "..."}` lines when the request
sends `Accept: application/x-ndjson`, then one `{"result": ...}` or `{"error": ...}` line. API
clients that send `X-Adf-Source: NAME` have their actions recorded in the activity feed under that
name.

## Tested and not yet tested

Unit and end-to-end tests cover the daemon over real loopback HTTP (client, MCP over HTTP, the MCP
server on the client, events, single-instance lock, shutdown), the real agent server against the
real client over pipes (concurrency, exits, files, stats, streaming, dead connections), and the
admission race. The browser layer is tested against a real headless Chromium (Edge on Windows):
directly, through the agent tunnel, through an authenticating proxy, over the daemon's HTTP API
and Go client, through the CDP proxy the way Playwright uses it, and as MCP tools. On a real
Windows 11 PC: daemon autostart and detach, survival after the parent
exits, one daemon after concurrent first commands, the console and token scoping, WHP detection,
host stats, and `install.ps1` against a local release.

Measured on a Windows 11 laptop with smolvm 1.35.4 (`TestRealAgentOverSmolvmExec`, alpine guest): agent
install by `machine cp` in about 0.25 s, hello in 140 ms, a ping round trip in 0.2 ms, an exec
through the agent in 2 ms (a `smolvm machine exec` takes about 3 s there), and a tunnel at about
160 MiB/s. smolvm 1.37.0 to 1.37.7 cannot stop or restart machines on Windows (os error 1920,
smolvm issue #2473): adf works around it, `adf doctor` warns, and `install.ps1` installs 1.35.4.
`--freeze-source` branching with published ports works there; with an egress allow list set on
the template it does not (a DAX checkpoint error), so templates carry no allow list.

Not yet run against real smolvm VMs: the X11 capture path inside the guest (its pixel
conversion is unit tested; scrot is the fallback) and Chromium inside the guest (start script,
the Debian package). A full desktop needs about 2 GB of free memory per VM; run the integration
tests on a PC with 16 GB to confirm them.

## Next

1. **Egress gateway and proxies per desktop.** On Linux and macOS, smolvm's mediated egress hands
   every guest TCP flow to a host decider, which can allow, deny or redirect it through a per-desktop
   upstream proxy. Windows has no mediated egress yet, so there the agent installs a transparent
   redirect in the guest and smolvm's `--allow-cidr` allowlist permits only the proxy, so the guest
   cannot go around it.
2. **Recordings and trajectories**, from the event bus plus before-and-after frames.
3. **Fork any desktop and profiles** (log in once, branch many).
4. A **smolvm HTTP API backend** (`smolvm serve`) behind `fleet.Runtime`, to drop the remaining
   per-call CLI processes on Windows.
