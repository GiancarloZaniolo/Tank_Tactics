#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export STATE_DIRECTORY=$tmp CREDENTIALS_DIRECTORY=$tmp
printf 'https://discord.com/api/webhooks/123/test_only\n' > "$tmp/webhook"

# Stub all Docker and HTTP calls. No network or running daemon needed.
timeout() {
    case $3 in
        inspect) echo "${STATUS:-running 0 false 0 unused}" ;;
        logs) echo "${LOG:-}" >&2 ;;
        *) return 1 ;;
    esac
}
curl() {
    if [[ $* == *healthz* ]]; then return "${DOWN:-0}"; fi
    grep -q 'test_only?wait=true' || return 1
    [[ $* != *test_only* && $* != *SENSITIVE* ]] || return 1
    [[ ${FAIL:-0} == 0 ]] || return 1
    echo "$*" >> "$STATE_DIRECTORY/sent"
}
export -f timeout curl
bash alerts.sh
[[ ! -e $tmp/sent ]]
LOG='panic: SENSITIVE' bash alerts.sh
grep -q 'Panic' "$tmp/sent"
LOG='error: SENSITIVE' bash alerts.sh
[[ $(wc -l < "$tmp/sent") == 1 ]]
if DOWN=1 FAIL=1 bash alerts.sh; then exit 1; fi
[[ -f $tmp/last-check.pending ]]
bash alerts.sh
grep -q 'Health check failed' "$tmp/sent"
grep -q 'recovered' "$tmp/sent"
STATUS='exited 137 true 0 unused' bash alerts.sh
grep -q 'memory exhaustion' "$tmp/sent"
echo 'Alert checks passed'