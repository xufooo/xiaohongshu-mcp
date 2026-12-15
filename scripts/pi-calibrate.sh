#!/usr/bin/env bash
# Offline control-plane smoke test. Does not launch Chromium or call any tool.
set -euo pipefail

fail() { printf '%s\n' "$*" >&2; exit 1; }
[[ $# == 1 && -x "$1" ]] || fail "Usage: PORT=18160 $0 <executable>"
command -v jq >/dev/null || fail "jq is required to check response structure"
command -v curl >/dev/null || fail "curl is required"
port="${PORT:-18160}"
[[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] && (( port <= 65535 )) || fail "Invalid PORT"
bin="$(cd -- "$(dirname -- "$1")" && pwd -P)/$(basename -- "$1")"
url="http://127.0.0.1:$port"
# -q must be the first argument: ignore ~/.curlrc and never traverse a proxy.
request() { curl -q --noproxy '*' -fsS --max-time 2 "$@"; }
status=0
curl -q --noproxy '*' -s --max-time 1 -o /dev/null "$url/health" || status=$?
# Only connection refusal establishes availability; a slow peer is not free.
[[ "$status" == 7 ]] || fail "PORT $port is occupied or could not be checked; choose an unused port"

work="$(mktemp -d)"
pid=''
cleanup() {
    if [[ -n "$pid" ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cd "$work"
mkdir home
SECONDS=0
env -i PATH="$PATH" HOME="$work/home" XDG_CACHE_HOME="$work/home/cache" \
    XDG_CONFIG_HOME="$work/home/config" COOKIES_PATH="$work/cookies.json" \
    "$bin" -port "127.0.0.1:$port" >server.log 2>&1 &
pid=$!

until request "$url/health" 2>/dev/null | jq -e '.success == true and .data.status == "healthy"' >/dev/null; do
    kill -0 "$pid" 2>/dev/null && (( SECONDS < 15 )) || {
        cat server.log >&2
        fail 'Service did not become ready'
    }
    sleep 0.2
done
health_seconds=$SECONDS
request -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    --data '{"jsonrpc":"2.0","id":"pi3-smoke","method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"pi-calibrate","version":"1"}}}' \
    "$url/mcp" | jq -e '.jsonrpc == "2.0" and .id == "pi3-smoke" and .error == null and (.result.protocolVersion | type == "string" and length > 0) and .result.serverInfo.name == "xiaohongshu-mcp"' >/dev/null
kill -0 "$pid" 2>/dev/null || fail 'Service exited during MCP initialization'

peak=''
if [[ -r "/proc/$pid/status" ]]; then
    peak="$(awk '/^VmHWM:/ { print $2 " " $3 }' "/proc/$pid/status")"
fi
kill -TERM "$pid" || fail 'Service exited before shutdown'
status=0
wait "$pid" || status=$?
pid=''
[[ "$status" == 0 ]] || fail "Service exited with status $status during shutdown"

printf 'Loopback HTTP ready: %ss; MCP initialization and clean shutdown passed\n' "$health_seconds"
if [[ -n "$peak" ]]; then
    printf 'Go service peak RSS (no browser): %s\n' "$peak"
fi
printf '%s\n' 'Browser, live-site performance and whole-system RAM were not measured.'
