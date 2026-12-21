# Tank Tactics deployment templates

Keep this directory generic. Copy site-specific configurations into the Git-ignored
sibling `deploy-private/` before editing. Back up private configuration separately
and keep credentials outside the repository. Run commands from `impl/`.

## Backend (choose one)

**Docker:** The sample mount unit expects an already formatted ext4 filesystem
image at `/var/lib/tanktactics.img`. Its size determines the data limit; Docker
images and logs are separate. Never format an existing volume. Check that UID/GID
10001 are available before creating the private directory.

```sh
sudo install -m 0644 deploy/srv-tanktactics.mount /etc/systemd/system/ &&
  sudo systemctl daemon-reload && sudo systemctl enable --now srv-tanktactics.mount &&
  mountpoint -q /srv/tanktactics &&
  sudo install -d -o 10001 -g 10001 -m 0700 /srv/tanktactics/data &&
  docker compose -f deploy/compose.yaml up -d --build
```

**Native systemd:** Build with Go and CGO, install the binary at
`/usr/local/bin/tanktactics` and the supplied `tanktactics.service` under
`/etc/systemd/system/`. Reload systemd and enable the service with `--now`.
Its private state directory is `/var/lib/tanktactics`.

Both options bind the host endpoint to `127.0.0.1:18083`. Verify `/healthz`,
keep that port private, and monitor disk space. Stop the server before backing
up its data directory; preserve the original master key separately and securely.

## HTTPS

Point a dedicated DNS name at the host. Replace `games.example.com` in private
copies of both nginx templates. Enable only the HTTP bootstrap template first.
Create `/var/www/letsencrypt`, verify public TCP port 80 and use Certbot's
`certonly --webroot -w /var/www/letsencrypt -d games.example.com` with your name.
Verify certificate paths, replace the bootstrap site with the HTTPS template,
test with `nginx -t` and reload nginx. Enable Certbot renewal and install
`reload-nginx` as an executable deploy hook. Test with `certbot renew --dry-run`.
Verify HTTPS health and live game updates. Registration is open by default.

## Optional Docker alerts

Install `alerts.sh` as `/usr/local/libexec/tanktactics-alerts` and the alert
service and timer under `/etc/systemd/system/`. Optionally set `TANK_ALERT_LABEL`
in a private systemd service override. Run `sudo systemctl daemon-reload` then
`sudo bash deploy/enable-alerts.sh` interactively. The helper tests a hidden
webhook URL before storing it in a root-only file and enabling the timer.
Use an external monitor for whole-host outages.