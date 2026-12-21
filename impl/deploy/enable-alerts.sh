#!/bin/bash
# Run interactively on the Docker host. Never pass a webhook on the command line.
set +x
set -euo pipefail
if (( EUID != 0 )) || [[ ! -t 0 && ${1:-} != --stdin ]]; then
    echo 'Run as root interactively or use --stdin with a private credential stream.' >&2
    exit 1
fi
umask 077
dir=/etc/tanktactics
install -d -m 0700 "$dir"
tmp=$(mktemp "$dir/.webhook.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
while true; do
    IFS= read -rs -p 'Paste Discord webhook URL (hidden), then press Enter: ' webhook
    echo
    if [[ $webhook =~ ^[[:space:]]*https://(canary\.|ptb\.)?discord(app)?\.com/api/(v[0-9]+/)?webhooks/([0-9]+)/([a-zA-Z0-9_-]+)/?[[:space:]]*$ ]]; then
        printf 'https://discord.com/api/webhooks/%s/%s\n' "${BASH_REMATCH[4]}" "${BASH_REMATCH[5]}" > "$tmp"
        unset webhook BASH_REMATCH
        break
    elif [[ -z $webhook ]]; then
        echo 'No input received. Use Ctrl+Shift+V to paste.' >&2
    else
        echo 'Unexpected format. Use Copy Webhook URL in Discord, without quotes or extra text.' >&2
    fi
done
systemd-run --wait --pipe --collect -p "LoadCredential=webhook:$tmp" \
    /bin/bash /usr/local/libexec/tanktactics-alerts --test
mv -T "$tmp" "$dir/discord-webhook"
systemctl enable --now tanktactics-alerts.timer
systemctl start tanktactics-alerts.service