# Tank Tactics

A playable asynchronous Tank Tactics prototype: a Go authoritative server and an embedded, dependency-free browser interface. The implementation lives here; the source rules and transcript remain in the parent workspace.

## Requirements and running

- Go 1.25 or newer with CGO enabled and a C compiler. The Go SQLite driver bundles SQLite; no separate database service is required.
- Linux (the server uses an OS advisory file lock to prevent concurrent writers).
- A modern browser. Remote play requires HTTPS; localhost works for development.

From this directory, run `go run .` or use the **Tank Tactics: Run** VS Code task. Open http://localhost:8080 in your browser. No npm install or frontend build is needed. `go build .` produces the self-contained server binary with its frontend embedded.

Run the **Tank Tactics: Test** task or `go test -race ./...` to test the rules, API privacy, authentication, retries, storage failure, and encryption. `go vet ./...` runs additional static checks.

## Accounts and invitations

Choose **Create account**. Usernames are case-insensitive (3–32 ASCII letters, digits, hyphens or underscores). Passwords are 12–256 characters. Save the five single-use recovery codes in a password manager. There is no email reset or admin recovery. If you lose both the password and all unused codes, the account cannot be recovered.

The **My games** dashboard lists current games and previous matches. Each account can play once per match, under a separate display name. Account usernames are not shared with other players unless you choose to use yours as a display name. Open games in separate tabs; use separate browser profiles to test different accounts.

Hosts can copy a match code or a `/join/{code}` invitation link. The link previews the match, survives sign-in or registration, and still requires an explicit join with a player name. Existing members return to their match. Anyone with the code can spectate without an account. Share a reachable HTTPS address for remote games, not a localhost link.

In **Account settings**, change the password, replace all unused recovery codes, revoke individual sessions or log out everywhere. **Forgot password?** takes a username, an unused recovery code and a new password. Password changes and recovery revoke all previous sessions and issue a new one. Logout does not resign or stop income. Leaving a lobby removes only that membership.

Once at least two players join, the host can start the match. Select an empty adjacent cell to move, or select another tank to shoot or transfer. The browser highlights your Manhattan range and receives live updates over Server-Sent Events (SSE). AP transfers use shooting range, not just adjacency. Range upgrades cost 2 AP.

## Player appearance

In **Host controls** or **Lobby controls**, choose **Edit appearance**. Each player gets an unused default icon and can select one of 32 emoji presets, choose a marker color or upload a picture. Use zoom and the two position sliders to frame the square crop. **Save appearance** updates the roster for everyone. Appearance belongs to that match only and locks when the host starts it.

Pictures are public to anyone with the match code. The browser accepts PNG, JPEG and WebP up to 5 MiB and 4096 × 4096. It sends only a square crop. The server independently validates size and decoded dimensions, resizes and re-encodes to a static 128 × 128 PNG without original metadata. Browser caches may retain previous pictures.

## Rules and implementation

[The rules](../RULES.md) are the gameplay specification:

- Choose a square board (5–30 cells per side) and daily income time in the host's lobby controls. The suggested size tracks the roster using the recorded game's density (14 players on 15 × 15). Edit it to override, or select **Use recommended size** to resume automatic updates. Both settings lock only on successful start. Up to 32 players can join; the final board must fit everyone. Tanks start at random positions with three health, range three (maximum five), and zero AP.
- Day 0 is for diplomacy. Select a daily UTC income time (default 22:00). At the first scheduled time strictly after start and every 24 hours thereafter, each living tank gets 1 AP unless paused, including offline players.
- Orthogonal movement and Manhattan shooting/transfer distance.
- Unlimited saved AP, represented as arbitrary-precision integers and serialized as decimal strings.
- Nonlethal attacker identity is omitted from the target's notifications. Only a lethal shot identifies the final attacker publicly.
- Health, range, transfers and AP balances are private, including from the host. Positions and survival status are public.
- Host start/pause/resume/cancel controls; lobby leaving transfers hosting to the next joined player if needed.
- Paused boundaries grant no AP and preserve the open ballot and its votes. Resuming neither shifts the schedule nor makes up missed grants. Recovery after a service outage processes elapsed boundaries according to match status.
- Eliminated players join the current jury immediately. Jurors see one another’s current selections and can change or withdraw their own. Each living tank earns 1 private bonus AP per three votes at close (six votes earn 2 AP). Living players and spectators cannot see the ballot. Terminal matches never reveal secrets.
- **Jury activity** is available only to current jurors during active or paused matches. Each entry lists the recipients and who voted for them. The live ballot appears first, followed by completed ballots in reverse chronological order. Scroll down to load older ballots. Previously discarded ballots cannot be reconstructed.

Each action is ordered under one server mutex, validated against current state, persisted, and only then published in memory. Each gameplay request has an idempotency identifier. Successful **and failed** receipts survive restarts; retrying returns the original result even after elimination. A different payload cannot reuse an identifier. The browser offers an explicit same-request retry after uncertain network failures; a reload loses the browser's pending order, so resolve uncertain orders before reloading.

## Live updates

Each open game tab subscribes to `GET /api/events?code=…` using its browser cookie. Actions still use HTTP POST. The server registers the subscriber and captures an authorized snapshot under one lock. After persistence, it wakes affected subscribers and compares each viewer's permitted state with the last state delivered. Private changes produce no gameplay message for uninvolved viewers. Changes to the local countdown do not trigger updates.

- `snapshot`: full permitted state on connection, reconnection or player identity change. Replaces local history; no replay cursor is needed.
- `update`: replace supplied fields, merge `changedPlayers` by ID or replace `players` on roster changes, append `appendPublic`, `appendPrivate` and `appendJuryHistory` to separate histories. A gap in activity event IDs triggers resynchronization. Null `jury` and `juryHistory` clear the ballot and its history.
- `heartbeat`: idle keepalive every 30 seconds. Sessions are rechecked on wakeups and heartbeats. Slow connections have one pending wakeup and a 10-second write deadline; network writes do not hold the game lock.
- `unavailable`: 404 stops retries for a missing match; 503 indicates unavailable storage. Finished and cancelled games close after the last update.

The browser disables gameplay while disconnected, retries with backoff, and requests a fresh snapshot after reconnecting. If streaming is unsupported or fails to open, it uses the ordinary state endpoint and retries streaming every five seconds while fallback snapshots succeed. The server schedules the next day boundary even without any connected clients.

For deployment, disable reverse-proxy buffering and caching on `/api/events`, allow long-lived connections, and use an idle timeout comfortably above 30 seconds (e.g. 90 seconds). The server sets `X-Accel-Buffering: no`. Prefer HTTP/2 for multiple tabs to avoid browser HTTP/1.1 connection limits. The broker is process-local, matching the single-writer storage model.

## Configuration

| Flag | Default | Purpose |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8080` | HTTP bind address |
| `-data` | `data` | Private directory for SQLite, avatars and process lock |
| `-key-file` | data directory's master key | Local key-provider file |
| `-secure-cookies` | false | Secure-only cookies and HTTPS origin checks |
| `-debug-next-day` | false | Local testing only: lets the host advance an active match by one day immediately |

With `-debug-next-day`, the host's **Skip to next day (debug)** button closes the ballot, grants daily AP and any qualifying jury bonuses, and opens the next ballot. Skipping advances the day counter without changing the countdown to the next automatic payout. The change is saved with the match. Use a disposable data directory and do not expose this mode through a reverse proxy. Restart without the flag to remove the button.

For remote play, put the server behind a TLS reverse proxy and enable `-secure-cookies`. Configure the proxy to preserve the external Host header, and do not expose the backend HTTP port publicly. The backend should bind to localhost when the proxy runs on the same machine. No TLS termination is built in. HTTPS also enables the browser's random UUID and clipboard APIs.

## Encryption and future Azure Key Vault support

Persistence uses **envelope encryption**, implemented in [internal/securestore](internal/securestore/store.go):

1. Each record write gets a fresh random 256-bit data-encryption key.
2. AES-GCM encrypts the record and authenticates its format version and wrapping-key identity.
3. A `KeyWrapper` provider wraps the data key.
4. Each SQLite payload stores the wrapped key, provider key ID, nonce, and ciphertext. Row IDs use HMAC with a random key stored in encrypted metadata. Table names, row counts, sizes and access patterns are not hidden.

The `KeyWrapper` interface has `Wrap(context.Context, []byte)` and `Unwrap(context.Context, string, []byte)` methods. The persistence layer knows nothing about key files or cloud credentials. [The local provider](internal/securestore/local.go) uses an AES-GCM master key stored in a 0600 file. The data/key parent directories must be private; the server creates its data directory with mode 0700. Key files are never served over HTTP.

A future Azure provider can implement the same interface with Key Vault `wrapKey`/`unwrapKey` operations, using an appropriate supported wrapping algorithm and managed identity. Store the full **versioned** Key Vault key ID returned by wrapping; unwrap must select that version rather than blindly using the latest key. Configure this provider at startup in [main.go](main.go), not in the game engine or storage code. Azure integration is **not implemented** in this prototype.

Switching providers requires migrating every encrypted record, including metadata, or using a routing provider that supports old and new key IDs during rotation. Do not simply replace the local key file or discard old cloud key versions.

## Security boundaries

**Encryption at rest does not hide secrets from the server operator.** The running server decrypts complete state in memory, and an operator controlling the process or local master key can read it. A Key Vault provider can make its master key non-exportable, but an operator who can modify authorized server code may still request decryption. This is deliberately the weaker prototype guarantee discussed before implementation.

- Player and host responses use explicit public/private projections, not frontend-only field hiding.
- Passwords are salted and hashed with Argon2id (64 MiB, three passes, one lane). Random session and recovery credentials are stored as SHA-256 digests. Cookies are HttpOnly, SameSite=Strict and expire after 30 days; enable Secure in production.
- Credential requests are limited in memory to ten attempts per username and 60 per connecting IP per five minutes. Success clears the username counter. At most two password operations run concurrently. Behind a reverse proxy clients share its IP limit; apply per-client limits at the proxy too.
- Mutations require JSON and a custom request header; browser Origin is checked when supplied. No cross-origin access is enabled.
- The frontend inserts player-controlled text with `textContent`, and the server serves a restrictive content-security policy.
- Logs do not include action bodies, balances, identities of private attackers, cookies, passwords or recovery codes.
- Accounts are local. One membership per account cannot enforce one real person per tank.
- Small trusted groups are the intended audience. There are no internet-scale rate limits, invitation approval, account moderation, or distributed coordination; add these before an untrusted public deployment.
- Timing, traffic sizes, voluntary disclosure, and logical inference can reveal information. This is not traffic-analysis-resistant anonymity.

## Storage, recovery, and limits

Run one process per data directory; its OS lock is held for the process lifetime. [SQLite storage](sqlite.go) keeps one encrypted row per user, session and match in `state.sqlite3`. Each mutation commits all affected rows in one transaction with `synchronous=FULL` before publishing the changes. The server still loads the full state into memory and serializes mutations under one mutex. A match includes its history and receipts, so an action rewrites that match, not every match. The 64 MiB plaintext limit now applies per record; very long matches may eventually need archival.

**Upgrade:** Stop the old server and back up the private data directory and original key before starting the new build. With no SQLite file, startup imports a version 3 `state.enc.json` using the original key, validates the result, publishes the database and renames the old snapshot to `state.enc.json.migrated`. Pre-account snapshots are not supported. A fresh directory starts empty. An existing SQLite file always takes precedence; startup does not fall back to stale data on errors. The archived snapshot is not updated. To roll back, restore the complete pre-upgrade backup in a separate directory with the old server; later changes will not be present.

**Backup:** Stop the server cleanly and copy the entire private directory, including `state.sqlite3`, any SQLite sidecars and `avatars/`. Preserve the original master key separately and securely, including when using `-key-file`. Losing it makes the database unreadable. Never commit the data or key. Restore the matching files together before startup, with private permissions (0700 directory, 0600 database and key). Avatars are **unencrypted**, processed public pictures, not originals. Startup removes unreferenced generated PNGs.

Any persistence failure makes the server fail closed and return unavailable responses until restarted. It does not publish the candidate state. Fix the storage issue before restarting, then retry the **same** request identifier and payload so persisted receipts can resolve uncertain actions.

## API overview

All mutation endpoints require `X-Tank-Tactics: 1`. Use `Content-Type: application/json` except for raw avatar uploads.

| Endpoint | Purpose |
| --- | --- |
| `POST /api/auth/register` | `{username, password}`; signs in and returns five recovery codes once |
| `POST /api/auth/login` | `{username, password}`; establishes a browser session |
| `GET /api/auth/me` | Username and remaining recovery code count |
| `POST /api/auth/recover` | `{username, code, newPassword}`; consumes one code |
| `POST /api/auth/password` | `{password, newPassword}`; changes password |
| `POST /api/auth/codes` | `{password}`; replaces all recovery codes |
| `GET /api/auth/sessions` | Session IDs, creation and expiry times, and current session indicator |
| `POST /api/auth/revoke` | `{id}`; revokes a session belonging to this account |
| `POST /api/auth/logout`, `POST /api/auth/logout-all` | Sign out here or everywhere |
| `GET /api/matches` | Private dashboard summaries for this account |
| `POST /api/create` | `{name, matchName}`; creates a host membership. Optional `boardSize` and `rollover` are lobby defaults only. |
| `POST /api/join` | `{code, name}`; adds a membership to an open lobby |
| `GET /api/presets` | Available icons and suggested colors |
| `POST /api/appearance` | `{code, icon, color}`; choose a preset and hex color, or use an empty icon to retain the current upload |
| `POST /api/avatar?code=…&color=%23RRGGBB` | Raw PNG, JPEG or WebP; replaces the signed-in lobby player's picture |
| `GET /api/avatar/{id}?code=…` | Fetch a processed PNG referenced by this match |
| `GET /api/state?code=…` | Public snapshot plus the authenticated player's permitted private view |
| `GET /api/events?code=…` | SSE snapshot and incremental changes for a player or spectator |
| `POST /api/action` | `{code, id, kind, x?, y?, targetId?, ballotDay?}`; move/shoot/transfer/upgrade/resign/vote. Votes name the open ballot's day; an empty `targetId` withdraws a vote. |
| `POST /api/manage` | `{code, kind}`; start/pause/resume/cancel/leave. For `start`, send numeric `boardSize` and `HH:MM` UTC `rollover`; omitted fields use lobby defaults. |
| `GET /healthz` | Availability only, no game information |

Game rejections return `{ok:false,message}` without spending AP. Authentication, malformed input, and persistence errors use HTTP errors and `{error}`. The backend never accepts client balances, tank health, range, acting identity, or game timestamps.