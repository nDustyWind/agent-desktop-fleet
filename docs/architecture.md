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

## The smolvm API

The daemon runs `smolvm serve` and reaches smolvm through its HTTP API, instead of starting a CLI
process for each call (`internal/smolvm/server.go`, `api.go`). Commands run without the daemon
(`ADF_DAEMON=off`) still use the CLI.

- **What goes through it:** machine lists, start, stop, pause, resume, branch, delete, and execs,
  including execs with stdin (the CLI does not forward stdin on Windows) and detached ones. The
  CLI still creates machines, sets labels, reads stats, copies files and changes egress, which the
  API does not cover or which take labels.
- **Labels:** the API does not report labels, and adf finds desktops by label. The client keeps
  the labels from the CLI's last list and uses them for API lists. Every change adf makes forgets
  the machine's entry, a machine it has not seen sends the next list to the CLI, and the labels
  are refreshed at least every 30 s (`labels.go`).
- **Security:** the API has no authentication of its own, allows browser origins on localhost by
  default, and accepts any `Host` header, so a web page could reach it through DNS rebinding. On
  Windows it cannot listen on a Unix socket. So adf runs it with mutual TLS: a new CA, server
  certificate and client certificate at every start, the server requires the client certificate
  (`--mtls-client-cn adf`), and the CA's and client's keys never touch the disk. A client without
  the certificate is refused at the handshake. The server also opens a plain status port (the API
  port plus one, health and in-flight counts only) and a rollout port, both on loopback; adf gives
  it free ports for all three.
- **Failure:** machines are separate processes and keep running when the server stops. If the
  server cannot be reached, or dies, calls go to the CLI and the daemon starts the server again
  (`Server.supervise`). A call that loses its connection to a server that has exited is retried
  through the CLI. `adf daemon status` shows which is in use. `ADF_SMOLVM_API=0` turns the API off.

Measured on Windows with smolvm 1.35.4, alpine guests (`TestRealAPIServer`): the server is up in
0.3 to 3.5 s, a list takes 1 to 7 ms (70 ms through the CLI), an exec 9 to 35 ms (70 ms through the
CLI), and a branch 0.6 to 0.8 s. `TestRealForkAndProfile` also passes
through the API (`ADF_TEST_SMOLVM_API=1`). macOS and Linux use the same code, but it has not been
run against a real smolvm there yet; if the server does not start, adf uses the CLI.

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

## Egress

Each desktop's outbound connections can go through the host, where its rules decide them
(`internal/egress`). The design works the same on every OS and needs nothing from the runtime but
a loopback-only switch for strict mode.

- **In the guest:** the agent runs a local proxy (`internal/egress/proxy`: SOCKS5 and HTTP
  `CONNECT` and absolute-URL forwarding, on `127.0.0.1:3128`). It decides nothing and holds no
  secrets: each connection becomes an `open` request from the agent to the host over the agent's
  existing stream (`agentproto.MethodOpen`, with guest-side channel IDs, `GuestIDBit`), and the
  bytes flow over a channel with half-close (`TypeEOF`). The proxy code avoids `net/http` and
  `crypto/tls`, so the agent stays at 1.5 MB gzipped.
- **On the host:** `egress.Gateway` applies the desktop's `Rules`: allow and deny lists (names
  with their subdomains, IPs, CIDR ranges), then a route (the default proxies, or a named one),
  then rotation (`sticky`, hashed per desktop and route, or `round-robin`) with failover: an
  upstream that cannot be reached is skipped for 30 s. Direct dials resolve on the host and never
  reach loopback, link-local or unspecified addresses; `BlockPrivate` adds the private ranges.
  Upstreams are HTTP, HTTPS or SOCKS5, with logins. Every connection is a `Flow` in a ring per
  desktop, with counters.
- **Who uses it:** the agent adds `http_proxy`, `https_proxy`, `all_proxy` and `no_proxy` to
  every exec while egress is on; Chromium is relaunched with `--proxy-server` and WebRTC limited
  to proxied UDP (`disable_non_proxied_udp`). A browser context with its own proxy gets a named
  route and a port of its own on the local proxy (`EgressParams.Routes`), so neither the browser
  nor the guest sees the proxy's login.
- **Strict mode** sets the machine's allow list to its loopback only (`--outbound-localhost-only`),
  so the local proxy, which reaches the host through the agent, is the only way out. Published
  ports keep working. smolvm can change an allow list live only on a machine started with one, so
  the first time, a running desktop is stopped, given an allow-all list, started, and then
  narrowed: one restart. Verified on smolvm 1.35.4 on Windows. Templates carry no allow list,
  since branching from one fails there.
- **Persistence:** rules are saved in `egress.json` in adf's data folder (mode 0600) and loaded
  when the daemon starts; a change that cannot be saved is rolled back. Rules are dropped with
  their desktop. Clients see them with passwords as `****`, and rules sent back that way keep the
  saved passwords (`Rules.KeepSecrets`).

## Forks and profiles

Desktops are created as branch sources (`smolvm machine branch --branchable`, `Manager.Forkable`),
so smolvm can branch them into copy-on-write children that start with their memory and disks
(`internal/fleet/fork.go`).

- **Where the runtime keeps a source running** (macOS, Linux), a fork is one branch.
- **On Windows** smolvm cannot: "source continuation after a branch is not implemented", and a
  frozen source can be neither resumed nor deleted while it has children. So a fork branches
  twice from the frozen desktop: the fork, and a continuation that takes over the desktop's
  name. The frozen machine is relabeled as a hidden base (`adf.role=base`).
- **Names:** because a continuation is a new machine, desktops are found by their `adf.name`
  label rather than by machine name. Continuations are called `adf-NAME-2`, `-3` and so on
  (smolvm refuses `--` in names). Everything that reaches a desktop's agent resolves the
  machine by name (`Manager.Machine`, `Manager.DesktopName`).
- **Profiles:** a profile is the same freeze on every host. The frozen machine is kept as
  `adf.role=profile` with `adf.profile=NAME`, and `Create` with a profile branches from it
  (`--freeze-source`, which reuses its checkpoint).
- **Clean-up:** deleting a profile with desktops still on it turns it into a base. After every
  delete, `collectBases` walks up `parent_machine` and deletes bases that nothing branches from
  any more.
- **A fork that stops half way** leaves the source frozen under its name. `adf start` then
  continues it.
- **Strict egress:** smolvm stalls when it boots a branch source that has an allow list. So
  strict mode marks the machine (`adf.allow-list=1`), it boots as a plain machine from then on,
  and forking it is refused with that reason. Branching a machine with an allow list also fails
  on Windows (a DAX checkpoint error).
- **Guest agent:** the agent keeps running in each copy. Its token is derived from the machine
  name, so the first connection to a copy fails authentication. The dialer then writes the new
  token, which the agent rereads, and connects.
- **Egress rules:** forks get their source's rules (`Manager.Forked`).

Verified with real smolvm 1.35.4 VMs on Windows (`TestRealForkAndProfile`, alpine guests):

- the fork and the continued source both keep the source's files and running processes;
- a change in the fork does not reach the source;
- bases are deleted with their last child;
- a fork took 2.0 s, saving a profile 1.3 s, and a desktop from a profile 0.9 s.

## Recordings

A recording keeps every action on a desktop with a frame of the screen before and after it
(`internal/recording`). It is a folder under `recordings/` in the adf folder:

```
recording.json   desktop, note, start and stop, counts, options
steps.jsonl      one step per line: n, time, source, kind, action, params, ok, error,
                 duration_ms, before, after, result
frames/N.jpg     the frames steps point to
```

- **Where actions are caught:** the daemon wraps the fleet service it gives the API, MCP server
  and console, so `Computer(name)` and `ExecStdin` pass through the recorder, and wraps the
  browser manager the same way (opening tabs, navigating, `act`, `eval`, closing tabs; reading a
  page is not a step). A desktop that is not recorded costs one map lookup per action.
- **Who acted:** the API marks each request with its `X-Adf-Source` header or `api`, the MCP server
  marks every call `agent` (server middleware), and the console marks its input `console`. Calls
  with no source, such as the console's live previews and the daemon's own work, are not steps.
- **Frames:** a step takes a before frame (a JPEG through the guest agent) as it starts. Its after
  frame is the next step's before frame if that comes within 500 ms, and otherwise a frame taken
  500 ms after it ended. A screenshot is a step whose image is the frame. So a quick run costs
  about one frame per action.
- **Privacy:** `redact_text` keeps typed text out (its length is kept). Proxy passwords in browser
  steps are redacted. Results are capped at 16 KiB per step.
- **Lifetime:** recording ends with `stop`, when the desktop is deleted, or when the daemon stops.
  A daemon that finds a recording still marked active at start marks it interrupted.
- **Forks:** recordings follow the desktop name, so they continue across a Windows fork's
  continuation machine. A fork of a recorded desktop is not recorded unless it is recorded too.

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
`invalid_name`, `invalid_input`, `not_forkable`, `no_profile`, `profile_exists`, `recording`, `not_recording`, `no_recording`, `exit`, `runtime`, `transport` and `timeout`; the Go client turns
them back into errors that `errors.Is` and `errors.As` recognize.

| Route | |
|---|---|
| `GET /v1/info` | version, pid, OS, console and MCP URLs |
| `GET /v1/template`, `POST /v1/template/ensure`, `POST /v1/template/warm` | the desktop template |
| `GET /v1/capacity` | host memory and CPU, desktops by state, room left |
| `GET /v1/desktops`, `POST /v1/desktops {"name", "profile"}` | list, create (from the template or a profile) |
| `POST /v1/desktops/{name}/fork {"names"}` | running copies of a desktop |
| `GET /v1/profiles`, `POST /v1/profiles {"name", "desktop"}`, `DELETE /v1/profiles/{name}` | profiles: list, save a desktop, delete |
| `POST /v1/desktops/{name}/recording {"note", "redact_text"}`, `DELETE .../recording` | start recording a desktop, stop |
| `GET /v1/recordings`, `GET /v1/recordings/{id}`, `DELETE /v1/recordings/{id}` | recordings: list, one with its steps, delete |
| `GET /v1/recordings/{id}/frames/{frame}`, `GET .../export` | a frame (JPEG), the recording as a zip |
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
| `GET`, `PUT`, `DELETE /v1/desktops/{name}/egress` | egress status, replace the rules (`egress.Rules`), remove them |
| `GET /v1/desktops/{name}/egress/flows?n=N` | recent connections, newest first |
| `/v1/desktops/{name}/cdp` (WebSocket) | the raw DevTools protocol, for Playwright and Puppeteer |
| `POST /v1/shutdown` | stop the daemon |
| `/mcp` | the MCP tools over streamable HTTP |

Long calls (`ensure`, `warm`, create, start, fork, saving a profile, egress changes) stream `{"progress": "..."}` lines when the request
sends `Accept: application/x-ndjson`, then one `{"result": ...}` or `{"error": ...}` line. API
clients that send `X-Adf-Source: NAME` have their actions recorded in the activity feed under that
name.

## Tested and not yet tested

Unit and end-to-end tests cover the daemon over real loopback HTTP (client, MCP over HTTP, the MCP
server on the client, events, single-instance lock, shutdown), the real agent server against the
real client over pipes (concurrency, exits, files, stats, streaming, dead connections), and the
admission race. The browser layer is tested against a real headless Chromium (Edge on Windows):
directly, through the agent tunnel, through an authenticating proxy, over the daemon's HTTP API
and Go client, through the CDP proxy the way Playwright uses it, and as MCP tools. Egress is tested end to end through the daemon with real agents over pipes: an
app's connection through the local proxy, an authenticating upstream, allow-list refusals, flows,
strict mode's one restart (against a fake runtime), hidden passwords kept, and clean-up on delete;
the gateway, upstream dialers and proxy server against real loopback servers; and a browser
context's proxy login kept on the host, against real Edge. Recordings are tested through the daemon's API (steps, sources, redaction, frames, export, deletion with the desktop) and as MCP tools, and the recorder on its own (shared frames, interrupted recordings, paths that escape). On a real
Windows 11 PC: daemon autostart and detach, survival after the parent
exits, one daemon after concurrent first commands, the console and token scoping, WHP detection,
host stats, and `install.ps1` against a local release.

Measured on a Windows 11 laptop with smolvm 1.35.4 (`TestRealAgentOverSmolvmExec`, alpine guest): agent
install by `machine cp` in about 0.25 s, hello in 140 ms, a ping round trip in 0.2 ms, an exec
through the agent in 2 ms (a `smolvm machine exec` takes about 3 s there), and a tunnel at about
160 MiB/s. With egress on, busybox `wget` in the guest loads a page from the host through the
agent's local proxy in 3 ms, and a refused destination fails. smolvm 1.37.0 to 1.37.7 cannot stop or restart machines on Windows (os error 1920,
smolvm issue #2473): adf works around it, `adf doctor` warns, and `install.ps1` installs 1.35.4.
`--freeze-source` branching with published ports works there; with an egress allow list set on
the template it does not (a DAX checkpoint error), so templates carry no allow list.

Not yet run against real smolvm VMs: the X11 capture path inside the guest (its pixel
conversion is unit tested; scrot is the fallback) and Chromium inside the guest (start script,
the Debian package). A full desktop needs about 2 GB of free memory per VM; run the integration
tests on a PC with 16 GB to confirm them.

## Next

1. A **redesigned console**, with a recording viewer.
2. Run the smolvm API, recordings and the full desktop on macOS and on a PC with 16 GB.
