package browser

// DevToolsPort is where Chromium serves DevTools inside each desktop. It listens on the
// desktop's loopback only; the host reaches it through the guest agent's tunnel.
const DevToolsPort = 9222

// exitNotInstalled is the start script's exit code when Chromium is missing.
const exitNotInstalled = 3

// startScript starts Chromium on the desktop's display with DevTools on 127.0.0.1:$1, if
// it is not running yet, and waits until DevTools answers. It is run with sh -s -- PORT MODE
// FLAGS...: MODE "restart" replaces a running Chromium, and so does a change in FLAGS (extra
// Chromium flags, such as a proxy), which are kept in the profile to compare. MODE "reload"
// relaunches Chromium only if it runs with other flags, and starts nothing otherwise.
//
// Flags: the VM is the sandbox (and Chromium's own sandbox needs a non-root user), so
// --no-sandbox; windows that are covered or in the background keep rendering and running
// timers at full speed, so tabs that run in parallel are not throttled.
//
// Memory: a desktop has little of it, and Chromium's site isolation starts a process for every
// site and frame, so one ad-heavy page took about 54 processes and most of the desktop's
// memory, after which Chromium stopped answering. Site isolation is therefore off and the
// renderers are capped (tabs share them beyond the cap). The VM is still the security
// boundary, and browser contexts keep their own cookies and storage.
const startScript = `set -eu
PORT="${1:-9222}"
MODE="${2:-start}"
if [ $# -ge 2 ]; then shift 2; else shift $#; fi
DIR=/root/.config/adf-chromium
export DISPLAY=:1
FLAGS="$*"
# Newer Chromium builds do not write DevToolsActivePort for a fixed port, so DevTools is
# also ready once Chromium has logged that it listens.
ready() {
  [ -f "$DIR/DevToolsActivePort" ] || grep -q "^DevTools listening on" /tmp/chromium.log 2>/dev/null
}
if [ "$MODE" = reload ]; then
  pgrep -f -- "--remote-debugging-port=$PORT" >/dev/null || { echo idle; exit 0; }
  [ "$(cat "$DIR/adf-flags" 2>/dev/null)" = "$FLAGS" ] && { echo running; exit 0; }
  MODE=restart
fi
if [ "$MODE" != restart ] && ready && pgrep -f -- "--remote-debugging-port=$PORT" >/dev/null &&
  [ "$(cat "$DIR/adf-flags" 2>/dev/null)" = "$FLAGS" ]; then
  echo running
  exit 0
fi
BIN=$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)
if [ -z "$BIN" ]; then
  echo "Chromium is not installed in this desktop" >&2
  exit 3
fi
pkill -f -- "--remote-debugging-port=$PORT" 2>/dev/null || true
mkdir -p "$DIR"
rm -f "$DIR/DevToolsActivePort" "$DIR/SingletonLock" "$DIR/SingletonSocket" "$DIR/SingletonCookie" /tmp/chromium.log
printf %s "$FLAGS" > "$DIR/adf-flags"
nohup "$BIN" --remote-debugging-port="$PORT" --remote-debugging-address=127.0.0.1 \
  --user-data-dir="$DIR" --no-first-run --no-default-browser-check --no-sandbox \
  --disable-dev-shm-usage --password-store=basic --use-mock-keychain \
  --disable-background-timer-throttling --disable-backgrounding-occluded-windows \
  --disable-renderer-backgrounding \
  --disable-features=Translate,MediaRouter,OptimizationHints,IsolateOrigins,site-per-process \
  --disable-site-isolation-trials --renderer-process-limit=4 \
  --disable-extensions --disable-background-networking \
  --disable-component-update --disable-sync --metrics-recording-only --no-pings \
  --window-position=0,0 --window-size=1280,800 "$@" about:blank >/tmp/chromium.log 2>&1 &
i=0
until ready; do
  i=$((i + 1))
  if [ "$i" -ge 600 ]; then
    echo "Chromium did not start; its log:" >&2
    grep -v "dbus/\|DBus" /tmp/chromium.log | tail -n 20 >&2
    exit 1
  fi
  sleep 0.05
done
echo started`

// installScript installs Chromium in a desktop whose template predates it.
const installScript = `set -eu
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends chromium >/dev/null
apt-get clean
rm -rf /var/lib/apt/lists/*
echo installed`
