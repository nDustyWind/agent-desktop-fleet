# Changelog

All notable changes to adf are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until 1.0, a minor version may
change behaviour or interfaces; each such change is listed under **Changed**.

Releasing: add a section for the new version below, then push a tag `vX.Y.Z` on `main`. The
release workflow builds adf for every platform and publishes that section as the release
notes. A tag with a suffix, such as `v0.3.0-rc.1`, publishes a prerelease that the installers
skip.

## [Unreleased]

## [0.3.0] - 2026-11-29

### Added

- `adf egress set --cname-check=local|doh` (`cname_check` in the MCP tool and rules) extends the
  `--block-trackers` CNAME-cloaking check to connections through an upstream proxy, opt-in
  because it needs DNS. `local` uses the computer's resolver (which then sees the names); `doh`
  asks a DNS-over-HTTPS JSON endpoint through the same upstream proxy, so the local resolver
  never sees the names. The endpoint is `--cname-doh` / `cname_doh` / `ADF_CNAME_DOH_URL`,
  default Cloudflare's. Same 1.5 s cap, 10-minute cache and fail-open behaviour as direct.
- `--block-ip-literals` (`block_ip_literals`) refuses connections to bare IP addresses unless an
  allow entry matches, for locked-down tasks.

### Fixed

- The idempotency journal wrote two lines for every activity event and kept rewriting itself when
  a compaction could not replace the file, and a compaction dropped the "started" mark of a
  cancelled request, so a replacement daemon could run it again. `/v1/events` and the browser
  snapshot and extract routes are no longer journaled (they still replay from memory), a failed
  compaction is retried only after the file has doubled and is logged once, and a request that
  left memory without an answer keeps a bare "started" mark through compactions until it expires.
- Windows installer follow-ups: uninstalling no longer removes PATH entries the user already had
  (when the install directory and `smolvm` were both on PATH before, the install records that it
  added nothing, and only entries it recorded are ever removed; the by-name removal remains only
  for installs by an older installer that left no record). Installing over an install in a
  different folder keeps the skill the installer added, and the old `daemon stop` and old
  uninstaller it runs are now time-limited (30 and 60 seconds) instead of able to hang Setup.
- Release dry runs: the two artifact uploads overwrite an earlier attempt, so re-running all jobs
  of the same dry run no longer fails on the artifact name. `scripts/build-release.sh` uses one
  hash tool and stops if it fails, instead of silently falling back to another.
- Egress, with `--cname-check=doh` and `--rotate round-robin`: the DoH query now uses the same
  proxy as the connection it belongs to, so one proxy sees the name instead of two.
- Egress CNAME check: cached answers are kept per mode and DoH endpoint, so a desktop's own
  `cname_doh` can no longer vouch for a name to other desktops or direct connections, and a
  failed lookup in one mode no longer suppresses another's. DoH requests do not follow
  redirects (a redirect fails open).
- `--block-ip-literals` also covers numeric host spellings such as `0x7f000001`, `2130706433`,
  `017700000001`, `127.1` and `0177.0.0.1`. They are matched by the address they denote (deny
  and allow lists) and are never sent to DoH.
- A request the old daemon had already started (`run_command`, create, fork, delete) could run a
  second time when the client retried it on a replacement daemon (crash, restart, `adf console
  --new-token`), because the idempotency keys lived in memory. The daemon now journals them in
  `idempotency.log` in its folder (user-only; hashed keys, responses up to 64 KB, 2 minutes for
  answers and 10 for started requests). A retry finds a finished answer and gets it, or, for a
  request that was started and never answered, HTTP 409 `replay_unknown` ("this request was
  started by a previous adf daemon and may have run; check its effect instead of repeating it")
  with `Idempotent-Replay: unknown`, which `adf exec` and the MCP `run_command` print as is.
- The Windows installer now undoes its PATH change exactly. It records the text it appended to the
  user PATH and cuts off just that on uninstall, so a trailing `;`, empty segments, unexpanded
  `%VARS%` and the value type (REG_SZ or REG_EXPAND_SZ) survive, and a PATH that did not exist
  is deleted again. Installing over an existing install into a different folder used to orphan
  the old folder's PATH entries and program files; it now removes both first.
- The release workflow can be started by hand (`workflow_dispatch`) with a `dry_run` option that
  defaults to on: it builds and tests everything, including the Windows installer, keeps the
  results as workflow artifacts, and creates no release and changes no formula. Pushing a tag
  works as before.
- `scripts/test-release-flow.ps1` executes the release workflow's real steps locally against a
  fake `gh` and a throwaway local origin, for a normal release, a prerelease, an installer rerun,
  a moved `main`, and failure injection.

### Fixed

- `scripts/build-release.sh` wrote `checksums.txt` lines as `<sha256> *name` when run with Git for
  Windows' `sha256sum` (binary mode), which `sha256sum -c` and `render-formula.sh` do not read;
  it now writes `<sha256>  name` everywhere. Found by running the release workflow locally.
- The release workflow's `publish` job would have written a Homebrew formula with empty checksums
  (it read `dist/checksums.txt`, which only exists on the build runner) and pushed it to main
  after the release was public. It now downloads the published checksums, `render-formula.sh`
  refuses to write a formula when a checksum is missing, and the formula push rebases onto the
  latest main and retries.
- `browser_eval` tidy-ups found by an independent check: a script that never settles (a promise
  that never resolves) now gives up after 60 seconds saying so, instead of two minutes blamed on
  the browser, and no longer blocks the tab's other calls for that long; `throw 'text'` and
  `throw 42` show their value instead of just "Uncaught"; functions, symbols, DOM nodes, NaN,
  Infinity and BigInts come back as readable strings instead of `{}` or null; the protocol's
  remote objects are released however the call ends.
- A desktop's "cannot pause" mark no longer lingers after the desktop is gone and a new one
  takes its name.
- `--block-trackers` now also refuses a name whose CNAME chain leads to a listed tracker host
  (CNAME cloaking) on direct connections; results are cached and a failed or slow lookup allows
  the connection. Not covered, and now documented: tracker IP literals, and any connection
  through an upstream proxy (adf does not resolve the name there). It no longer blocks
  `analytics.google.com` (the Analytics app itself) or `btloader.com`. A second built-in list,
  `cloaktargets.txt`, names vendors that real cloaked names point at (Adobe Analytics' `2o7.net`
  and `omtrdc.net`, Criteo's `dnsdelegation.io`, Eulerian, AT Internet), refused only when reached
  through an alias; checked against real DNS, where `smetrics.cnn.com` and `smetrics.target.com`
  resolve to Adobe hosts and Criteo's customers to `dnsdelegation.io`.
- Idempotent replays no longer keep a 5xx or an empty response for two minutes, so a retry after
  a transient server error runs again instead of replaying the failure.

### Changed

- Chromium in a desktop now runs lean: site isolation is off and renderers are capped. One
  ad-heavy front page went from 54 Chromium processes and 1.7 GB of a desktop's memory to 9
  processes and 1.3 GB, with the same content, and the desktop no longer hangs on such pages.
  Browser contexts still keep their own cookies and storage, and the VM is still the sandbox.
- `fleet_status` now shows each running desktop's memory and CPU and whether its browser
  answers (ok, off, unresponsive), with an `attention` list for desktops nearly out of memory or
  with a hung browser, so an orchestrator can replace them. It never wakes paused desktops.

### Added

- `--block-trackers` on `adf egress set` and `adf create` (and `block_trackers` in the
  `egress_set` tool) refuses a built-in list of ad, retargeting and audience-measurement hosts.
  The same ad-heavy page used 1.05 GB instead of 1.32 GB of a desktop's memory with the same
  content, and loaded faster.
- A real Windows installer, `adf-setup-windows-x64.exe`, built and tested by the release
  workflow. It installs adf and the smolvm it is tested with for the current user (no
  administrator rights), puts both on the PATH, adds a Start menu entry for the console and an
  uninstaller, and can add the adf skill and prepare the desktop template. `/VERYSILENT` installs
  work for scripts. `install.ps1` stays for command-line installs.

### Fixed

- Desktops created at the same time could fail, or branch from a half-booted template, when the
  template needed a restart: each caller restarted it while the others were branching from it.
  Branches now hold the template shared, a restart holds it exclusively, and a caller whose branch
  failed before another caller's restart finished does not restart it again.
- One desktop that smolvm could not checkpoint ("host-backed image layers") made every desktop
  stop instead of pause, and idle pausing stop, until the daemon restarted. The limit is now
  remembered per desktop (`no_pause` on that desktop in the list, so the console shows "Stop" only
  for it) and forgotten when a pause works or the desktop is deleted. `pause_unsupported` and the
  CLI's "idle desktops keep running" line now mean the whole platform cannot pause.
- A fork now holds the template shared while it branches, like a create, so a template restart
  cannot overlap it.
- A client that retried a POST after a reset connection could run `run_command`, create or fork
  twice. Every POST now carries an `Idempotency-Key` that the daemon honours for two minutes: a
  repeat gets the first response instead of running again. A daemon that replaces a dead one now knows the keys too (see Fixed).
- `adf mcp` started a second daemon (which exited after a 5 s wait) when the real one was only
  slow to answer. A daemon whose process is alive and whose port accepts connections is now
  treated as busy, after probing with backoff, not as gone.
- `PauseUnsupported` asked the daemon on every call (up to 5 s each, twice in `adf idle`) and
  claimed pausing works when the daemon did not answer. It now caches the answer for 30 s and
  reports that it could not tell.
- The console token never expired, and on Windows its file (and `daemon.json`) kept the folder's
  inherited access list. The files are now limited to the current user on Windows, the token
  is replaced automatically after 30 days, and `adf console --new-token` replaces it at once
  (it restarts the daemon; desktops keep running) so an old link is refused.
- Uninstalling the Windows installer removed the user's own copy of the adf skill when they had
  installed it themselves and ticked the skill task. The installer now asks the new
  `adf skill status` (exit 0 installed, 1 not) before installing and only remembers the skill as
  its own when it was not there. `scripts/test-installer.ps1` covers both cases and no longer
  lets its uninstall step stop a running daemon.
- `browser_eval` (and `adf browser eval`) failed on a script that used `await` at its top level, which
  agents write all the time. It now runs the script in the protocol's REPL mode, so statements
  and top-level `await` both work (`var a = 1; await 0; a`), the same `let` can be declared in
  two calls, and the last statement's value is returned. A browser that rejects the flag gets
  the old evaluation with an async wrapper.
- `press_key`, `key_down` and `key_up` lost xdotool's own message when it failed for a reason
  other than an unknown key name (such as no display), leaving "no output on stderr".
- A browser context whose close failed or timed out was still treated as gone, so its tabs
  were hidden from `browser tabs` and could not be closed. It is only forgotten once Chromium confirms.
- `fleet_status` reported a healthy browser as unresponsive when the caller's own deadline
  expired first. It now says nothing about the browser in that case.
- The release workflow now creates the release as a draft and publishes it, and updates the
  Homebrew formula, only after the Windows installer is built, tested and attached, so
  "latest release" links never lack the installer. Its checksums file has LF endings on every line.
- The installer's skill and template task texts matched what they do (any agent adf finds, a
  few minutes), and the README says the installer is unsigned and needs the Windows
  Hypervisor Platform.
- `--block-trackers` no longer blocks Google's consent messaging, Adobe's ID and Target hosts,
  or a RUM service, which sites use to work and show their consent dialogs.
- A long-running `adf mcp` server (or any client from `daemon.Connect`) stayed broken after the
  daemon stopped or crashed, failing with "actively refused" until some command line started
  a daemon again. Such a client now starts a new daemon on its next call, as the command line does.
- Browser calls waited forever when Chromium in a desktop hung or ran out of memory (a heavy page
  in a 512 MB desktop did this), so `browser tabs`, `browser_eval` and the like never returned.
  A call without a deadline of its own now fails after two minutes, saying the browser did
  not answer.
- When `browser_open` (or `adf browser open`) timed out waiting for a page to load, the error came
  back without the tab ID through the daemon, although the tab (and an isolated context made
  for it) was open. The caller could neither use nor close it. The tab now comes back with
  the error, as it already did when adf ran in one process.
- `adf exec` always exited with 1 when the guest command failed. It now exits with the
  guest command's own status, so scripts can test it.
- Closing an isolated browser context (or finishing `browser run`) left it in the context
  list as an empty ghost for good, because Chromium's last events for the closed tab
  registered the context again. A session now ignores events for contexts it closed.
- `key`, `press_key` and the Cua key commands reported success for a key name xdotool does
  not know (xdotool exits 0 and only warns on stderr). They now fail with an invalid-input
  error naming the key.
- The refusal to fork a desktop that once had strict egress now explains that smolvm cannot
  branch a machine that ever had an allow list.
- Creating a desktop failed on Windows with "Windows checkpoint cannot capture active
  virtio-fs DAX mappings" once the template had run for a while. `adf` now restarts and
  re-warms the template once and retries.
- A running `adf mcp` (or any long-lived client) failed with "refused the token" after the
  daemon restarted. Clients now follow the restarted daemon, and the error no longer gives
  the wrong advice.
- `adf browser` reported "Chromium did not start" for a healthy Chromium 156, which no
  longer writes `DevToolsActivePort`; the start script now also waits for "DevTools
  listening" and keeps dbus noise out of its failure log.
- After `adf fork` or `adf profile save` on Windows, every action on the source desktop
  (screenshot, click, exec, stats) failed with "machine is not running", and the daemon looped
  trying to wake the frozen base. Actions now reach the desktop's current machine.
- `adf pause` failed on Windows because smolvm 1.35 cannot checkpoint image-backed machines,
  and the idle pauser retried it on every sweep. adf now learns the limit and stops the desktop
  instead, as it does on Linux.
- The console's token changed on every daemon restart, so open tabs and saved links got 401 for
  good. It is now kept across restarts, and the page says when its link was refused.
- `adf browser run` extracted nothing (`data: null`) unless `--format`, `--selector` or
  `--field` was given; it now extracts text by default.

## [0.2.0] - 2026-11-28

The first release of this fork, which rebuilds
[CodeGeek04/agent-desktop-fleet](https://github.com/CodeGeek04/agent-desktop-fleet) 0.1.2 with
Windows as the primary platform.

### Added

- **The adf daemon**: one background process per user owns every desktop and serves capacity
  checks that can't overshoot, an HTTP API, MCP over HTTP, the console and a live event feed.
  `adf daemon status`, `stop` and `run`.
- **A guest agent in every desktop**: screenshots, input and commands in milliseconds instead
  of one runtime process each; on Windows over a published port with a per-desktop token.
- **Chromium driven over DevTools**: parallel tabs, isolated contexts with their own proxies,
  text snapshots with element refs, extraction, fan-out runs across desktops, and a CDP
  endpoint for Playwright and Puppeteer (`adf browser`, `browser_*` tools).
- **Egress per desktop**: upstream proxies with rotation and failover, allow and deny lists,
  named routes and a strict mode; proxy logins never enter the desktop (`adf egress`,
  `egress_*` tools).
- **Forks and profiles**: copy a running desktop in a second or two, or save it as a profile to
  start new desktops from (`adf fork`, `adf profile`, `fork_desktop`, `save_profile`).
- **Recordings**: every action on a desktop with the screen before and after it, exported as a
  zip (`adf record`, `recording_*` tools).
- **smolvm through its HTTP API**: the daemon runs `smolvm serve` behind mutual TLS and falls
  back to the CLI when it is unavailable.
- **`adf console --demo`**: the console on pretend desktops, with no VMs, for trying it and
  working on it; `--web DIR` serves the page from disk.
- **Windows support**: Windows Hypervisor Platform detection, frozen-template branching, host
  memory and CPU, no console windows, `install.ps1`, and workarounds for smolvm bugs on Windows.

### Changed

- **The console is redesigned**: two-line tile labels that never cut the CPU and RAM figures,
  2px corners, a 1px outline on desktops in use, flat notifications, and layouts for phones
  and tablets.
- **The desktop image is version 5** and adds Chromium. It is published with this fork's
  releases (`image-v5`); templates built from an older image are rebuilt by `adf init`.
- **Installers** install this fork's latest release and pick up each new release
  automatically. The Homebrew formula and the Claude Code plugin point at this fork.

### Fixed

- With the large wall size, the console scrolled sideways on phones.

## [0.1.2] - 2026-11-28

Released upstream as
[CodeGeek04/agent-desktop-fleet v0.1.2](https://github.com/CodeGeek04/agent-desktop-fleet/releases/tag/v0.1.2),
with 0.1.1 and 0.1.0 before it.

[Unreleased]: https://github.com/nDustyWind/agent-desktop-fleet/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/nDustyWind/agent-desktop-fleet/releases/tag/v0.3.0
[0.2.0]: https://github.com/nDustyWind/agent-desktop-fleet/releases/tag/v0.2.0
[0.1.2]: https://github.com/CodeGeek04/agent-desktop-fleet/releases/tag/v0.1.2
