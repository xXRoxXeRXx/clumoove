# 08 – Deployment & Operations

This document covers running Clumoove with Docker Compose (development and production), environment
configuration, scaling, and routine operational tasks.

## Cloud File Manager Streams

Downloads and raw uploads are streamed without API buffering. The frontend nginx template has a narrow `/api/files/profiles/{id}/content` location with `client_max_body_size 0`, `proxy_request_buffering off`, disabled response buffering, and 24-hour send/read timeouts; other API routes remain on the general proxy location. Any external reverse proxy must apply equivalent body-size, request-buffering, and timeout settings. The SPA CSP allows only local Blob image/media data and local workers for previews; it does not allow external viewer frames or scripts.

---

## 1. Prerequisites

- Docker and Docker Compose installed on the host.
- A `.env` file (copy from `.env.example`) with at least:
  - `ENCRYPTION_SECRET_KEY` and `JWT_SECRET_KEY` — each `openssl rand -base64 32`, **not identical**.
  - a non-default Redis password: `REDIS_PASSWORD` for the Compose Redis service, or a password embedded in `REDIS_URL` when connecting to an external Redis service.
- For remote installs: open ports `3001` (web UI) and `8001` (API) in the firewall.

---

## 2. Environment Variables

| Variable | Purpose | Default |
| :------- | :------ | :------ |
| `ENCRYPTION_SECRET_KEY` | AES-256-GCM key for credentials and for the temporary data keys of running restores (required). Keep a copy; see [Backing Up the Instance](#11-backing-up-the-instance). | – |
| `JWT_SECRET_KEY` | HMAC key for JWT signing (required, ≠ encryption key, ≥ 32 bytes). | – |
| `DB_USER` / `DB_PASSWORD` | PostgreSQL credentials. `DB_PASSWORD` is required by the production Compose files; an existing installation that never set it must use `postgres` or change the database role first. | `postgres` / – |
| `DATABASE_URL` | Full DB connection URL. If unset, defaults to `sslmode=require` localhost. | localhost fallback |
| `ALLOW_UNRESOLVED_DB_HOST` | `1` treats a database host whose name cannot be resolved as private, so that the default `postgres:postgres` credentials are accepted there. Not passed on by the Compose files; for special network setups only. | off |
| `REDIS_URL` | Redis connection (`redis://:pw@host:6379`). | `localhost:6379` |
| `REDIS_PASSWORD` | Redis password fallback; Docker Compose also uses it to configure its Redis service. The effective password must be non-empty, strong, and not a known default. | – |
| `CORS_ALLOWED_ORIGIN` | Origin of a frontend hosted separately from the API. When set, it replaces the built-in localhost origins. The API's own public origin is always accepted. | localhost development origins |
| `CLUMOOVE_API_URL` | Origin-only API URL injected by the frontend nginx container at startup; unset for same-origin proxying. | unset |
| `POSTGRES_MAX_CONNECTIONS` | PostgreSQL connection limit for the production Compose stack; increase when scaling workers. | `300` |
| `VITE_ALLOWED_HOSTS` | Allowed hosts for the Vite dev server. | – |
| `INDEXING_TIMEOUT_MINUTES` | Max duration of one indexing run, in minutes (1–10080); the API and worker refuse to start otherwise. | `20` |
| `WEBDAV_LISTING_TIMEOUT_SECONDS` | Per-PROPFIND listing timeout. | `120` |
| `MAX_THREADS` | Global max parallel tasks per worker process (also sizes DB pool). Integer from `1` to `256`; the worker refuses to start otherwise. | `16` (`50` in production Compose) |
| `MAX_BACKUP_PACK_WRITERS` | Worker-only limit for concurrent immutable backup-pack writers; values outside `1..4` refuse worker startup. | `1` |
| `MAX_RESTORE_PACK_READERS` | Concurrent full-pack readers shared by restore execution and repository checks; values outside `1..4` refuse worker startup. | `1` |
| `MIGRATION_BLOCK_PRIVATE` | If `1`/`true`, also block RFC1918/ULA and CGNAT (`100.64.0.0/10`) egress (SSRF). | off |
| `MICROSOFT_OAUTH_TENANT` | Microsoft sign-in tenant for OneDrive and SharePoint: `common`, or `consumers` for app registrations limited to personal Microsoft accounts. | `common` |
| `TRUSTED_PROXY` | Set to the number of trusted proxies (`1`, `2`, …; `true` means `1`) that append to `X-Forwarded-For` in front of the API. Count the bundled frontend nginx. Example: `2` for Traefik → frontend nginx → API. The client address is read that many entries from the right, so client-supplied entries are ignored. Too low a value makes all users share one rate limit; too high a value lets clients spoof their address. It also derives the OAuth callback host/scheme from the proxy context, so the proxy must set a trustworthy `X-Forwarded-Proto`. The API port must not be reachable except through the proxies (see `API_BIND_ADDRESS`). | off |
| `ALLOW_INSECURE_HTTP_COOKIES` | `1`/`true` issues session cookies without `Secure` (and with `SameSite=Lax`) for requests that arrive over plain HTTP. See [Plain-HTTP LAN access](#plain-http-lan-access). | off (on in the CasaOS, TrueNAS and Umbrel packages) |
| `API_BIND_ADDRESS` | Host address on which Compose publishes the API port `8001`. Use `127.0.0.1` when all traffic goes through the frontend or a local proxy. | `0.0.0.0` |
| `CLUMOOVE_VERSION` | Image tag used by `docker-compose.prod.yml`. Pin a release for reproducible deployments. | `latest` |
| `FRONTEND_URL` | Frontend base URL (used in reset/email-change links). | `http://localhost:5173` |
| `LOG_LEVEL` | Minimum JSON `slog` level. Valid values: `DEBUG`, `INFO`, `WARN`, `ERROR` (case-insensitive). | `INFO` |
| `LOG_ENVIRONMENT` | Optional deployment label included in each log record, such as `development`, `staging`, or `production`. | unset |
| `INSTANCE_ID` | Optional stable, distinct identifier for an API or worker replica; included in log records for correlation. | unset |
| `LOCAL_STORAGE_ROOT` | Internal container path for local filesystem storage profiles (e.g. `/clumoove`). | `/clumoove` |
| `LOCAL_STORAGE_HOST_PATH` | Host path mounted to `LOCAL_STORAGE_ROOT` in docker-compose. | `./local-storage` |

> **OAuth providers** (Google, OneDrive, Dropbox, HiDrive, Box) are configured by an administrator under **Administration → System**, not via environment variables. No `*_CLIENT_ID` / `*_CLIENT_SECRET` variables are read. The OAuth redirect URI is always `<scheme>://<host>/api/oauth/callback` and is shown read-only in the admin UI.

For OneDrive (personal accounts and OneDrive for Business) and SharePoint, register a confidential Microsoft Entra application configured for **Accounts in any organizational directory (Any Microsoft Entra ID tenant – Multitenant) and personal Microsoft accounts**. Operators upgrading from an earlier release must make this one-time change on their existing app registration; the same client ID and client secret continue to be managed under **Administration → System** (`onedrive`) and are shared automatically by SharePoint with no new environment variable (including on Docker Compose, Umbrel, TrueNAS, and CasaOS deployments). Add the exact callback URL shown in the admin UI (**Administration → System**, auto-derived from the server host as `<scheme>://<host>/api/oauth/callback`) as a web redirect URI.

OneDrive and SharePoint request the following delegated Microsoft Graph permissions:
- **Required for all OneDrive and SharePoint connections:**
  - `openid`, `profile`, `User.Read` — sign-in identity and display name for the connected account.
  - `offline_access` — refresh tokens for background migrations, sync jobs, and backups.
  - `Files.ReadWrite.All` — read/write access to the user's OneDrive and shared-folder shortcuts (required because `Files.ReadWrite` alone cannot access remote shared items).
- **Required for SharePoint connections only:**
  - `Sites.ReadWrite.All` — search SharePoint sites, list site document libraries, and read/write files inside the selected library.
- **Required for Outlook / Microsoft 365 mailbox connections only (`outlook`):**
  - `openid`, `email`, `offline_access` — sign-in identity (mailbox address from the OIDC `id_token`) and refresh tokens.
  - `https://outlook.office.com/IMAP.AccessAsUser.All` — IMAP access to the signed-in user's own mailbox over `outlook.office365.com:993` (SASL XOAUTH2). Requested only when connecting an `outlook` mailbox; existing OneDrive and SharePoint connections keep their Graph scopes and require no new sign-in, and the configured `MICROSOFT_OAUTH_TENANT` applies here as well.
- **Optional opt-in for Outlook calendars and contacts (read-only, OneDrive only):**
  - `Calendars.Read` — read-only access to the signed-in user's own Outlook calendars (used when migrating calendars out of Microsoft 365).
  - `Contacts.Read` — read-only access to the signed-in user's own Outlook contact folders (used when migrating contacts out of Microsoft 365).

These optional permissions are **never** requested unless the user explicitly enables the calendar/contact opt-in when connecting (or uses **Reconnect with calendars & contacts** on an existing OneDrive connection). File-only users never trigger additional admin consent, and Clumoove never requests calendar or contact write scopes (`Calendars.ReadWrite` / `Contacts.ReadWrite`). Granted scopes are stored per connection profile (`connection_profiles.oauth_scopes`) so existing connections continue working without any migration action.

**Limitations for Microsoft 365 tenants:**
- **Admin consent:** Organizations that block user consent require a tenant administrator to approve the app and its delegated permissions before users can connect. There is no narrower-scope fallback; blocked sign-ins fail with a dedicated translated error (`OAUTH_ADMIN_CONSENT_REQUIRED`). If the app registration still allows only personal accounts, work/school sign-ins fail with `OAUTH_ACCOUNT_TYPE_NOT_ALLOWED`.
- **Personal-only app registrations:** Microsoft rejects the default `/common` endpoint for registrations limited to "Personal Microsoft accounts only" (AADSTS9002331). Existing connections keep working after an upgrade because token requests are repeated against `/consumers`. New sign-ins need either the registration change above or `MICROSOFT_OAUTH_TENANT=consumers` on the API service, which disables work/school accounts and SharePoint.
- **Public cloud only:** Sovereign clouds (US Government, China/21Vianet, etc.) are unsupported. Microsoft authentication and API traffic remain pinned to `login.microsoftonline.com` and `graph.microsoft.com`.

For Box, register a Custom App with User Authentication (OAuth 2.0) in the Box Developer Console, add `<scheme>://<host>/api/oauth/callback` as the redirect URI, and grant the required read/write file and folder scopes. Clumoove omits the `scope` parameter during authorization so Box applies the scopes configured on the app.

SMTP is configured by an administrator in **Administration → System → Email server**. The configuration, including its password, is encrypted with `ENCRYPTION_SECRET_KEY` in PostgreSQL; no `SMTP_*` environment variables are used.

---

## 3. Compose Files

| File | Use | Build | Notes |
| :--- | :--- | :--- | :--- |
| `docker-compose.yml` | Production | Local multi-stage build (`target: prod`) | Builds api/worker/frontend from source; uses production restart policies, a 300-connection PostgreSQL limit, and `MAX_THREADS=50` by default. Run behind a reverse proxy. |
| `docker-compose.dev.yml` | Development | Local multi-stage build (`target: dev`) + source mounts | Air restarts API and worker after Go/locale changes; Vite provides frontend HMR. |
| `docker-compose.prod.yml` | Production release images | Published images | Pulls the api, worker, and frontend release images instead of building them locally. |

> `docker-compose.yml` and `docker-compose.dev.yml` build images locally from source. Use
> `docker-compose.dev.yml` for local development with source mounts and live reload;
> `docker-compose.prod.yml` is the release-image deployment option.

---

## 4. Port Allocation & Network Routing

| Service | Container | Internal port | External port | Notes |
| :------ | :-------- | :----------- | :----------- | :---- |
| Frontend | `migration-frontend` | `3000` | `3001` | http://localhost:3001 |
| API | `migration-api` | `8000` | `8001` | http://localhost:8001 |
| PostgreSQL | `migration-postgres` | `5432` | *not exposed* | internal only |
| Redis | `migration-redis` | `6379` | *not exposed* | internal, password-protected |
| Worker | `migration-worker-1` | – | – | internal network |

> PostgreSQL and Redis are deliberately **not** exposed on the host to prevent external attacks
> (e.g. the 2026-07-08 SLAVEOF incident that wiped the queue).

---

## 5. Starting the Stack

### Development (local build)

```bash
cp .env.example .env   # fill ENCRYPTION_SECRET_KEY / JWT_SECRET_KEY / REDIS_PASSWORD
docker compose -f docker-compose.dev.yml up --build -d
```

This builds local images, installs dependencies, mounts `./backend` and `./frontend`, restarts API and
worker with Air after Go or locale changes, and enables Vite frontend HMR. It also
initializes the PostgreSQL schema from `db/schema.sql`, and starts all services in the background.

### Production (local build)

```bash
docker compose up --build -d
```

This builds the api/worker/frontend `prod` images locally from source and starts all
services in the background. Suitable for running behind a reverse proxy with HTTPS. The
With `TRUSTED_PROXY=1`, the API derives the public OAuth host and scheme from trustworthy forwarding
headers, and accepts requests from that same origin. Set `CORS_ALLOWED_ORIGIN` explicitly for every cross-origin SPA.
Set `FRONTEND_URL` for reset and email-change links.

> Note: the first `docker compose up --build` compiles the Go binaries and the frontend
> bundle, so the initial build takes a few minutes. Subsequent runs reuse the layer cache.

### Production (release images)

```bash
docker compose -f docker-compose.prod.yml up -d
```

This pulls the published api, worker, and frontend images selected by `DOCKER_IMAGE_PREFIX` rather than
building them locally.

---

## 6. Runtime API URL and CSP (Frontend)

The production frontend is a pre-built Vite bundle: `VITE_*` variables set in its Compose service
environment cannot change that bundle. Configure a separate API origin with `CLUMOOVE_API_URL` instead.
The nginx startup hook validates it as an origin-only `http://` or `https://` URL, writes it to
`/runtime-config.js`, and emits it as the only additional `connect-src` source in the SPA CSP. Invalid
values (paths, credentials, query strings, fragments, or invalid origin syntax) prevent the frontend
container from starting.

Use one of these modes:

- **Same origin (recommended):** leave `CLUMOOVE_API_URL` unset and proxy `/api` through the public
  frontend origin. The CSP remains `connect-src 'self'`; no CORS configuration is needed. The API accepts
  its own origin by comparing the browser's `Origin` with the request's scheme and host. Proxies must
  therefore preserve `Host` including a non-default port (or set `X-Forwarded-Host`). Behind a TLS proxy
  they must also set `X-Forwarded-Proto: https`, and `TRUSTED_PROXY` must be set.
- **Cross origin:** set `CLUMOOVE_API_URL=https://api.example.test` on the frontend service and set
  `CORS_ALLOWED_ORIGIN=https://app.example.test` on the API. The browser permits fetch and authenticated
  SSE connections only to that API origin (and the frontend origin).

`VITE_API_URL` remains available for Vite development, but it is not a production runtime configuration
mechanism. When neither runtime nor Vite configuration is set, `App.tsx` falls back to same-origin
custom-domain proxying, then `http://<hostname>:8001` locally.

### Plain-HTTP LAN access

HTTPS is recommended. Browsers discard `Secure` cookies on `http://` addresses other than localhost, so
by default a plain-HTTP session ends when the 15-minute access token expires or the page is reloaded.

`ALLOW_INSECURE_HTTP_COOKIES=1` supports plain HTTP on a trusted LAN. The CasaOS, TrueNAS and Umbrel
packages set it because they are served at `http://<host>:8380`. Things to know:

- Passwords, backup passphrases, and session tokens cross the network unencrypted. Do not use it over the internet.
- Requests that arrive over HTTPS still get `Secure` cookies. Turn the option off once only HTTPS is used.
- After using HTTPS on the same hostname, sign out there first: browsers do not let an HTTP page replace
  a `Secure` cookie.
- Most OAuth providers accept `http://` redirect URIs only for localhost. Connecting such accounts needs
  an HTTPS address even though the authorization request itself starts over HTTP.

---

## 7. Scaling Workers

Restore and repository-check full-pack reads are bounded per worker by `MAX_RESTORE_PACK_READERS`. A pack is capped at 64 MiB in both repository formats, so the application-owned full-pack reader budget is at most `64 MiB * MAX_RESTORE_PACK_READERS` per worker, plus a 4 MiB block/range buffer per admitted restore reader. Cluster-wide capacity is the sum across worker replicas. Range-capable providers avoid full-pack reads for restore blocks; other providers deliberately use bounded rereads and can therefore incur physical-read amplification for deduplicated files.

Stateless workers can be scaled horizontally at runtime:

```bash
docker compose up --scale migration-worker=4 -d        # production (docker-compose.yml)
docker compose -f docker-compose.dev.yml up --scale migration-worker=4 -d   # development
```

Pending transfers are distributed atomically across workers via the PostgreSQL `SKIP LOCKED` queue.
`MAX_THREADS` controls per-process parallelism; raise it above the per-migration max (16) only when
running several migrations concurrently.

Each worker has a database pool of `max(50, 2 × MAX_THREADS)` connections plus one dedicated `LISTEN`
connection; the API uses up to 50. Set `POSTGRES_MAX_CONNECTIONS` to at least
`50 + worker count × (max(50, 2 × MAX_THREADS) + 1)`, plus operational headroom. The production default
of 300 is suitable for up to two 50-thread workers; set it to at least `500` before running four.

---

## 8. Operational Tasks & Notes

- **Structured logs:** API and worker logs are JSON `slog` records on stdout. Configure log collection to
  preserve JSON fields, including `environment`, `instance_id`, and API request IDs. API responses return
  the request ID as `X-Request-ID` for support correlation.
- **Log privacy:** logs redact credentials, session material, URL userinfo, and sensitive headers; they do
  not include request/response bodies. Paths are personal metadata and are omitted at normal levels.
  `LOG_LEVEL=DEBUG` may expose paths required for diagnosis, so use it only temporarily in environments
  where that privacy risk is accepted.
- **Error volume:** each failure is logged once at its handling boundary with its operation context and,
  for HTTP work, request ID. Repeated logs for wrapped or propagated copies of the same error are avoided.
- **Graceful shutdown:** API and worker catch `SIGINT`/`SIGTERM`; the worker drains in-flight tasks
  before exiting.
- **Completion notifications:** the worker's notifier loop (`cmd/worker/notifications.go`) drains durable per-channel deliveries for
  email, Gotify, ntfy, Telegram, and Discord. Each channel retries independently; it also cleans
  expired reset/email-change tokens hourly. Legacy SMTP settings are bridged into the email channel.
- **Migration retention:** the API's hourly garbage collector automatically deletes terminal migrations
  (`COMPLETED`, `COMPLETED_WITH_ERRORS`, `FAILED`, or `CANCELLED`) and their cascaded task/indexing-error
  history after 30 days. Manual deletion removes them earlier.
- **Manual recovery endpoints:** users can `retry-failed` (re-enqueue failed tasks) or `reindex`
  (re-run indexing for a `FAILED` migration).
- **Audit log:** accessible to ADMIN via `GET /api/audit/log` (filterable by action/user/target/time).
- **Health/availability:** if PostgreSQL or Redis is down at startup, both API and worker retry for ~10
  attempts (2s backoff) before failing.
- **Initial administrator:** when the user table is empty, open the Web UI and complete its interactive
  initial-administrator setup. The API accepts `POST /api/auth/setup-admin` only in that state; it never
  generates or logs a bootstrap password.

---

## 9. Reverse Proxy Recommendations

When fronting the API with a reverse proxy (e.g. nginx):

- Terminate TLS at the proxy and set `X-Forwarded-Proto: https` + strip client-supplied
  `X-Forwarded-For`, then set `TRUSTED_PROXY` to the number of proxies in front of the API so per-IP rate limiting and lockout
  accounting use the real client IP.
- Do **not** expose PostgreSQL/Redis; keep them on the internal Docker network.
- Preserve the `Host` header including its port, for example `proxy_set_header Host $http_host` in nginx.
- If the frontend is hosted on a different origin than the API, set `CORS_ALLOWED_ORIGIN` to it.
- For SSE routes, disable response buffering (for nginx: `proxy_buffering off`) and configure proxy
  read/send timeouts longer than the expected idle period; the API sends a 15-second SSE heartbeat.

---

## 10. Container Security & Storage Permissions (Non-Root UID 10001)

Clumoove production containers do not run as `root`:

- **API & Worker containers** run under the dedicated non-root user `clumoove` (`UID 10001`, `GID 10001`).
- **Frontend container** runs under the unprivileged `nginx` user (`UID 101`, `GID 101`).

### Linux Host Bind-Mount Permissions

When using local storage with bind-mounted directories on a native Linux host (e.g. `${LOCAL_STORAGE_HOST_PATH:-./local-storage}:/clumoove`), the host directory must be writable by UID `10001`:

```bash
# Create the local storage directory if it does not exist
mkdir -p ./local-storage

# Grant write ownership to the container user (UID 10001)
chown -R 10001:10001 ./local-storage
chmod 775 ./local-storage
```

> **Note for Docker Desktop (Windows / macOS):** Docker Desktop handles volume file permissions transparently through its virtualization layer; manual `chown` is typically not required there.

---

## 11. Backing Up the Instance

**If the database is lost, every unencrypted backup is lost**, even if the target is still there. The catalog, which says
which blocks make up which file, exists only in PostgreSQL.

Encrypted backups also keep an encrypted copy of their catalog at the target, so their users can restore on another or a new
instance; see [Restoring on another instance](#restoring-an-encrypted-backup-on-another-instance). The copy does not
replace a database backup: accounts, connections, schedules, and all other jobs are not in it.

Copy the database regularly and store the copy away from the server, for example:

```bash
docker compose -f docker-compose.prod.yml exec -T postgres-db pg_dump -U postgres -Fc cloud_migration_db > clumoove.dump
```

Use the value of `DB_USER` if it is not `postgres`.

- **Keep `ENCRYPTION_SECRET_KEY` too,** separate from the database copy. Together they reveal all stored provider
  credentials and, if the copy was made during an encrypted restore, the data keys of that restore.
- **Copy often.** Compaction replaces packs and retention deletes them. A copy that is older than such a change
  refers to packs that no longer exist at the target. After going back to an older copy, run a `METADATA` repository check on
  each backup job to find missing packs.
- **Protect the copies.** They contain file names and content hashes. A copy made before a passphrase change still
  accepts the old passphrase.

### Restoring an encrypted backup on another instance

Any instance can restore an encrypted backup with a catalog copy, including the one that made it. Its database, secret, and
user accounts are not needed, only access to the target and the passphrase:

1. Save a connection to the target storage.
2. Choose **Import existing backup** in the backup tab, and enter the target folder of the backup and the passphrase.
3. Once the import has finished, browse its snapshots and restore as usual.

The import cannot continue the backup. Create a new job with an empty target folder for that. Backups without a catalog
copy cannot be imported; the overview of a job shows when its last copy was stored.

### If `ENCRYPTION_SECRET_KEY` is lost or replaced

The secret does not protect the contents of encrypted backups; their passphrase does. But every backup job keeps its own
encrypted copy of its source and target credentials, and those can no longer be decrypted. Runs, checks, restores, and
the deletion of these jobs fail until the credentials are entered again. Jobs do not have to be created anew.

Two-factor authentication is affected too, because the TOTP secrets can no longer be decrypted. Authenticator apps stop
working for every user who had set them up before. Users get back in as follows:

- **With a backup code:** sign in with it as the second factor. Clumoove then asks the user to set up two-factor
  authentication again: disable it under **Settings → Account** with another backup code and set it up anew. Until then,
  it stays active and only accepts backup codes, each of them once.
- **Without a backup code, or with only one left:** the operator turns off two-factor authentication for the account on
  the server. This also works for the last administrator:

  ```bash
  docker compose exec api-backend /app/api reset-2fa user@example.com
  ```

  Add `-f docker-compose.prod.yml` when running the release images. The CasaOS and Umbrel packages keep the database
  address in a file, which has to be loaded first. Run this in the API container:

  ```bash
  sh -ec '. /run/clumoove/env; exec /app/api reset-2fa user@example.com'
  ```

  All sessions of the account end. It is then protected by its password only, until the user sets up two-factor authentication again. Verify that the
  request really comes from the owner of the account. The reset is recorded in the audit log as `2FA_DISABLED` without an
  actor.

If only the old secret was misplaced, put it back instead. Everything encrypted with it becomes readable again.

Then restore access to the storage providers:

1. An administrator enters the OAuth client secrets of the instance again, if OAuth providers are used.
2. Each user updates their connections under **Settings → Connections**: enter the password again, or sign in to the OAuth
   provider again. This alone does not change existing backup jobs.
3. For each backup job, the user chooses **Replace credentials** in its overview and assigns the updated connection, once for the
   source and once for the target. Imported backups only have a target.

Clumoove tests the connection first and only accepts the same provider, address, and account. For the target, it also
looks for the repository of this job. If anything does not fit, the job keeps its previous credentials. While a run, check,
restore, or deletion is using the credentials, they cannot be replaced. A deletion that failed because it could not read
its credentials continues by itself afterwards.

- **OAuth accounts** are recognized by the account ID of the provider, which is recorded during a run. Jobs that have not run
  since this was introduced are compared by the display name of the account. Because several accounts can have the same
  name, the user has to confirm the account then. If the name is missing or was changed, the
  source of such a job cannot be replaced, and a new job is needed. For the target, finding the repository is enough.
- **Connections to local storage** have no stored credentials and are not affected.
- **Running restores** lose their temporary data keys. Start them again after replacing the target credentials.

The same steps apply after a password was changed or access to an OAuth account was revoked, without the first one.

Encrypted backups with a catalog copy can be restored without any of these steps: [import
them](#restoring-an-encrypted-backup-on-another-instance) on this or any other instance. Still treat the secret as part of the backup: every user has to
act after it was replaced.

---

## 12. Upgrading to Encrypted Backups

Encrypted backups need no additional configuration or secret. Existing jobs stay unencrypted and keep working. See
[Moving from an unencrypted to an encrypted backup](./07-security.md#moving-from-an-unencrypted-to-an-encrypted-backup)
for how users switch.

**Upgrade the API and all workers together.** Do not do a rolling upgrade, and include workers on other hosts:

1. [Copy the database](#11-backing-up-the-instance).
2. Stop all API and worker containers.
3. Start the new version everywhere. The database schema is updated on startup.

Scripts that create backups with `POST /api/backup` must now state the encryption of the job; see
[Encryption of a new backup](./04-api-reference.md#encryption-of-a-new-backup). Reload open browser tabs after the upgrade.

An older worker does not know encrypted repositories:

- Its `BUDGETED` and `FULL` repository checks do not recognize the new pack format and mark the packs and their
  snapshots as damaged. Damaged snapshots can no longer be restored, and Clumoove has no function to undo this.
- It cannot run encrypted backups. The database rejects its claim, so that it never uploads unencrypted contents. The
  run stays queued until an upgraded worker takes it. Until then the old worker logs errors and may take no other
  backup work.

**Rolling back is not supported once an encrypted job exists**, for the same reasons. If a rollback is unavoidable,
restore the database copy from before the upgrade. The encrypted backups made since then are lost with it.

### Upgrading to catalog copies

Versions with [catalog copies](./07-security.md#catalog-copy-at-the-target) store one for every existing encrypted backup soon
after the upgrade. This puts the encrypted private key at the target, so users with a weak passphrase should change it before
the upgrade. Upgrade the API and all workers together: an older worker deletes packs without updating the copy, and it
cannot process imports. Workers need free space in their temporary directory for one catalog copy.
