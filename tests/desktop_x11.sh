#!/usr/bin/env bash
# Run with: bash tests/desktop_x11.sh path/to/novel-dl-desktop
# Requires Xvfb, xauth, D-Bus, Openbox, xdotool and ImageMagick.
set -eu
exec xvfb-run -a -s '-screen 0 1440x960x24' dbus-run-session -- bash -s -- "$1" <<'TEST'
set -euo pipefail
profile=$(mktemp -d)
export HOME="$profile" XDG_DATA_HOME="$profile/data" GDK_BACKEND=x11
export XDG_CONFIG_HOME="$profile/config" XDG_CACHE_HOME="$profile/cache"
openbox >"$profile/openbox.log" 2>&1 &
wm=$!
"$1" &
app=$!
cleanup() {
    if [[ -n ${window:-} ]]; then
        timeout 3 xdotool windowactivate --sync "$window" key alt+F4 || true
        timeout 5 tail --pid="$app" -f /dev/null || true
    fi
    kill "$app" 2>/dev/null || true
    kill "$wm" 2>/dev/null || true
    rm -rf -- "$profile"
}
trap cleanup EXIT
window=$(timeout 20 xdotool search --sync --onlyvisible --name '^Novel DL Desktop$' | head -1)

# A healthy backend can still leave the entire X11 client area blank (#20).
check_content() {
    for attempt in {1..30}; do
        sleep 0.5
        painted=$(import -window "$window" -colorspace Gray \
            -format '%[fx:standard_deviation > 0.04]' info:)
        if [[ $painted == 1 ]]; then
            return 0
        fi
    done
    echo "Desktop window is blank ($1)" >&2
    return 1
}
check_content startup
grep -q '/novel/api/general-config' "$XDG_DATA_HOME/go-novel-dl/logs/desktop-backend.log"
xdotool windowsize --sync "$window" 940 680
check_content resize
TEST
