#!/bin/bash
set -euo pipefail

# Only send fixed labels, never log lines, request data or stack traces.
notify() {
    local url label=${TANK_ALERT_LABEL:-server}
    [[ $label =~ ^[a-zA-Z0-9._-]{1,64}$ ]] || label=server
    url=$(<"${CREDENTIALS_DIRECTORY}/webhook")
    if [[ ! $url =~ ^https://discord\.com/api/webhooks/[0-9]+/[a-zA-Z0-9_-]+$ ]]; then
        echo 'Invalid Discord webhook configuration' >&2
        return 1
    fi
    # Feed the URL on stdin so the credential never appears in process arguments.
    printf 'url = "%s?wait=true"\n' "$url" | curl -q --config - --silent --fail \
        --max-time 10 --output /dev/null --header 'Content-Type: application/json' \
        --data "{\"content\":\"Tank Tactics ($label): $1\",\"allowed_mentions\":{\"parse\":[]}}" || {
        echo 'Discord delivery failed; retrying on next check' >&2
        return 1
    }
}

if [[ ${1:-} == --test ]]; then
    notify 'Test notification.'
    exit 0
fi

state=${STATE_DIRECTORY}/last-check
now=$(date +%s)
since=$((now - 60))
previous=unknown
last_alert=0
if [[ -f $state ]]; then
    read -r since previous last_alert < "$state"
fi

# Retry even if the outage already ended before the next check.
if [[ -f $state.pending ]]; then
    notify "$(<"$state.pending")"
    rm "$state.pending"
    last_alert=$now
fi

health=healthy
event=''
if ! status=$(timeout 6 docker inspect -f '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.RestartCount}} {{.State.StartedAt}}' tanktactics); then
    health=missing
    reason='Docker unavailable or container missing.'
else
    read -r phase code oom restarts started <<< "$status"
    if [[ $oom == true ]]; then
        health=oom
        reason='Container killed due to memory exhaustion.'
    elif [[ $phase != running ]]; then
        health=stopped
        reason="Container $phase (exit $code, $restarts restarts)."
    elif ! curl -q --silent --fail --max-time 5 --output /dev/null http://127.0.0.1:18083/healthz; then
        health=unavailable
        reason='Health check failed. Check storage and server logs.'
    fi
    if (( restarts > 0 )) && [[ $(date -d "$started" +%s) -ge $since ]]; then
        event="Docker restarted the server ($restarts total restarts)."
    fi
    # Consume the whole stream, including stderr, without retaining its contents.
    if ! label=$(timeout 10 docker logs --since "$since" --until "$now" tanktactics 2>&1 | awk '
        /panic:|panic serving|fatal error:/ { panic=1 }
        /[Ee]rror|[Ff]ail|[Ff]atal|cannot |unavailable|Avatar cleanup deferred/ { error=1 }
        END { if (panic) print "Panic or fatal runtime error."; else if (error) print "Server error logged." }'); then
        event='Cannot read container logs.'
    elif [[ -n $label ]]; then
        event="$label $event"
    fi
fi

# Queue before advancing the cursor. Limit repeated log alerts to
# one per five minutes, but always report a change in availability immediately.
message=''
if [[ $health != "$previous" && $health != healthy ]]; then
    message="$reason $event"
    last_alert=$now
elif [[ $health == healthy && $previous != healthy && $previous != unknown ]]; then
    message="Health check recovered. $event"
elif [[ -n $event ]] && (( now - last_alert >= 300 )); then
    message=$event
    last_alert=$now
fi
if [[ -n $message ]]; then
    printf '%s\n' "$message" > "$state.pending"
fi
printf '%s %s %s\n' "$now" "$health" "$last_alert" > "$state.tmp"
mv "$state.tmp" "$state"
if [[ -n $message ]]; then
    notify "$message"
    rm "$state.pending"
fi