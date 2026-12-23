# 07 – Security Model

Clumoove is built for handling third-party credentials and cross-service data movement, so security is
defense-in-depth. This document summarizes the controls; see linked sections for implementation detail.

## Cloud File Manager

File-manager routes accept only owned saved profile IDs. Item references and pagination cursors are AES-GCM sealed with dedicated domains and bind user ID, profile ID, resource type, item kind, name, and provider locator; cross-user, cross-profile, and tampered values are rejected. Delete, rename, copy, and move consume only those references. Mutations reject roots, invalid destination kinds, no-ops, and directory cycles; destinations must belong to the same profile. They report a collision before accepting an explicit `SKIP`, `OVERWRITE`, or `RENAME` retry. Native copies remain within the resolved provider profile and do not acquire a stream lease; approved streamed-copy fallbacks (Local, SMB, SFTP, FTP, and MEGA) acquire the per-user Redis lease and never retain data on disk. A move never deletes its source until copying has succeeded. Audit events record only provider, item kinds, conflict choice, execution mode, and outcome, never paths, names, IDs, or references. Download URLs hold only a cryptographically random, Redis-backed ticket with a 60-second TTL and atomic single use. Four download and four upload stream leases per user are enforced independently in Redis, fail closed on Redis errors, renew both their member and key TTL while streaming, and are released after streaming. Upload metadata is header-only, filename headers are Base64URL UTF-8, and the raw body must exactly match its declared length. Blob previews fetch the ticket rather than navigating to it; preview parser workers are terminated on close and generated Blob URLs are revoked. Paths, item names, opaque references, tickets, and credentials are excluded from normal logs and audit details.

---

## 1. Key Segregation

Two unrelated secrets are required and **must differ**:

- `ENCRYPTION_SECRET_KEY` — used **exclusively** for AES-256-GCM encryption/decryption of stored
  credentials (`crypto.EncryptWithDomain`/`DecryptBytesWithDomain`). Each persisted field type supplies
  stable AAD, preventing ciphertext from one secret category being replayed into another. The raw secret is SHA-256-hashed inside `crypto.deriveKey`
  to produce the actual 32-byte key, so any-length secrets are accepted.
- `JWT_SECRET_KEY` — used **exclusively** for HS256 JWT signing/validation (`auth.GenerateAccessToken`).

The API server **refuses to start** if either is missing, if they are equal, or if the JWT key is < 32
bytes. This prevents key reuse and weak signing keys.

---

## 2. Credential Handling (Zero Plaintext)

- Usernames/passwords/OAuth tokens are encrypted with AES-256-GCM **before** being written to
  PostgreSQL.
- Plaintext credentials are **never** passed to background goroutines. The worker queries them from the
  DB by `MigrationID` or `BackupJobID` and decrypts **at the last moment** (inside `processTask` / `indexer.Start` / `backup.Coordinator` / `restore.Coordinator`) using
  the domain-bound crypto API, which clears its temporary GCM plaintext buffer before returning a
  string required by an integration. APIs that can retain bytes use `DecryptBytesWithDomain` and clear
  the returned buffer themselves; Go strings cannot be reliably scrubbed without unsafe memory writes.
- The frontend holds secrets **in memory only** and clears them (`setCredentials(null)`) once the
  job is created or when navigating away from selection/dashboard screens.
- Transfers, backups, and restores are streamed through RAM buffers (zero on-disk retention of file contents).

---

## 2.5 Backup Repository Confidentiality

Backup repository format v1 is **not encrypted by Clumoove**. Packs under
`.clumoove-backup/<repo-id>/packs/` contain the plaintext file contents, split into blocks of up to 4 MiB.

- The SHA-256 block and pack hashes detect corruption. They provide no confidentiality, and because they
  are unkeyed they do not authenticate a pack on their own.
- Anyone who can read the target storage, including its provider, can read the backed-up contents.
  Provider-side encryption at rest does not change this for anyone with account access.
- File names, paths, and the block-to-file mapping are kept in the PostgreSQL catalog, not in the
  repository. This is not a safeguard: contents are readable without them.
- Credentials are unaffected: they are encrypted as described in section 2. `ENCRYPTION_SECRET_KEY` is
  not applied to pack contents.

Use a target that is trusted with the data, restrict access to it, and enable the provider's encryption at
rest where available. The backup setup form shows this warning too. The position on an encrypted v2 format is
recorded in [ADR 0001](./adr/0001-encrypted-backup-repository-v2.md).

---

## 3. Error Message Hygiene

Connection failures can embed URLs with credentials (`https://user:pass@host/…`). The backend:

- Logs the error through structured `slog` (server-side only) after applying log-field redaction.
- Returns **only** a machine-readable `error_code` to the client — never raw `err.Error()` text.
- `indexer.sanitizeError` and `db`-level sanitizers redact `user:pass@` from any error string
  **before** persisting it to `migrations.error_message` / `indexing_errors`, so the report and DB
  never leak credentials.

---

## 3.5 Refresh-Token Sessions

- Refresh tokens are stored only as hashes and rotate on each refresh; their seven-day expiry bounds a
  renewable login session.
- Each row has a random public session ID plus a capped User-Agent label. `GET /api/auth/sessions` exposes
  only the caller's active session metadata, never token hashes or token values.
- `DELETE /api/auth/sessions/{id}` scopes deletion to the caller's user ID and returns no cross-account
  existence information, allowing a user to revoke a lost-device session.
- The HTTP-only refresh cookie is `Secure; SameSite=None` so a separately hosted SPA can include it.
  Consequently, `POST /api/auth/refresh` and `POST /api/auth/logout` require a non-empty `Origin` that is
  either the API's own public origin (same scheme, host and port) or in the `allowedOrigins` whitelist before
  they read the cookie. CORS response headers alone are not CSRF protection.
- The only exception is `ALLOW_INSECURE_HTTP_COOKIES`, off by default: for requests that arrive over plain
  HTTP, the refresh and OAuth state cookies are then issued without `Secure` and with `SameSite=Lax`.

---

## 4. OAuth2 & Token Rotation

- OAuth2 access/refresh tokens are stored AES-GCM encrypted on migrations, sync jobs, backup jobs, and active restore runs
  (`source_refresh_token_encrypted`, `target_refresh_token_encrypted`).
- `oauthRotationDaemon` (API gateway) proactively refreshes Dropbox, Google, OneDrive, HiDrive, and Box tokens before expiry for migrations, sync jobs, and restore runs. Backup runs use their own coordinated refresh logic.
- OAuth provider responses are limited to 1 MiB. Provider-controlled error descriptions are never returned or logged; only a rejected refresh credential (`invalid_grant`/equivalent) is terminal, while transient refresh failures remain eligible for the next rotation or task retry pass.
- The worker also refreshes inline when a token is expired or within 2 minutes of expiry, using a
  per-migration mutex (`getOrCreateRefreshLock`) to serialize refreshes.
- **Token rotation:** the new token pair is encrypted and persisted **atomically** before the old
  refresh token is considered consumed. A single-use refresh token that fails to persist would otherwise
  cause a permanent auth failure, so encryption failure is fatal (aborts the task).
- The OAuth callback posts tokens to `window.opener` via `postMessage`; the receiver validates
  `event.origin` against the API origin.
- **OAuth client secrets (administrator-managed):** Google/OneDrive/Dropbox/HiDrive/Box client credentials
  live in the `instance_oauth_providers` table, with `client_secret_encrypted` AES-256-GCM encrypted using
  `ENCRYPTION_SECRET_KEY`. They are **never** configured via `*_CLIENT_ID`/`*_CLIENT_SECRET` environment
  variables and are **never** serialized to the frontend (the admin endpoints return only
  `client_id` + `client_secret_set`). The process-local cache holds only ciphertext (30 s TTL in workers);
  the plaintext secret is decrypted **at the moment a token request is made** and never retained.

---

## 5. SSE Authentication & Detail Protection

All SSE stream routes (`/api/migration/stream`, `/api/migration/{id}/stream`, `/api/sync/stream`, `/api/backup/stream`, `/api/backup/{id}/verify/{verifyID}/stream`, `/api/restore/runs/{runID}/stream`) are protected by `AuthMiddleware` and accept the JWT exclusively through the `Authorization: Bearer` header. They validate ownership (`job.UserID == claims.sub`) before opening the stream. No realtime endpoint accepts access tokens in query parameters.

---

## 6. CORS & Cookie Security

- `allowedOrigins` is a **static whitelist**: `CORS_ALLOWED_ORIGIN` when set, otherwise the localhost
  development origins. Unknown origins receive **no** `Access-Control-Allow-Origin` header.
- `corsMiddleware` reflects credentials (`Access-Control-Allow-Credentials: true`) **only** for
  whitelisted origins; it never reflects the incoming `Origin` for unknown hosts (no wildcard +
  credentials). Same-origin requests need no CORS headers and get none.

---

## 7. Redis Security

- Redis requires a non-empty, non-default password in `REDIS_URL` or, if the URL omits one, in the
  `REDIS_PASSWORD` fallback. Connection fails fast if the effective password is empty or a known default
  (`redis_secret`, `dev_redis_secure_pass_999`).
- Redis is **not** exposed to the host network (internal Docker network only).
- Used only for heartbeats, `SET NX` locks, rate limiting, and cancel/bandwidth Pub/Sub — never as primary storage.

---

## 8. Rate Limiting & Lockouts

Redis-backed fixed-window limiter keyed by endpoint group and client IP (honoring `X-Forwarded-For` only
behind a trusted proxy — see below). This keeps limits consistent across API instances and prevents one
endpoint group from consuming another group's request budget. Limits:

| Endpoint group | Max / window |
| :------------- | :----------- |
| Login | 10 / 1 min |
| Register | 5 / 5 min |
| Connect/browse/mkdir | 30 / 1 min |
| Session list/revoke | 30 / 1 min |
| Migration/sync create or start | 10 / 1 min |
| Backup create / trigger run | 10 / 1 min |
| Restore preview / consume | 10 / 1 min |
| Backup passphrase attempts (per user) | 10 / 5 min |
| TOTP | 10 / 1 min |
| Change password (per user) | 5 / 5 min |
| Email change (per IP) | 3 / 1 min |
| Email change (per user) | 5 / 1 h |
| Email change (per new address) | 3 / 1 h |
| SSE streams (migration / sync / restore / verify) | 60 / 1 min, max 10 concurrent streams per user |

All JSON request bodies pass through `http.MaxBytesReader` before decoding. Normal API requests are limited to 1 MiB; avatar JSON is limited to 3 MiB to support its existing 2 MiB decoded-image cap; authentication and TOTP requests are limited to 64 KiB. Malformed, oversized, trailing-data, and otherwise invalid JSON bodies return `INVALID_BODY`, except password-reset requests preserve their generic success response for anti-enumeration.

The API's normal HTTP timeouts are read 30 seconds, write 60 seconds, and idle 120 seconds. Migration, sync, restore, and verify SSE handlers explicitly clear their per-response write deadline through `http.ResponseController`, so the normal write timeout does not terminate healthy long-lived streams; 15-second SSE comment heartbeats keep intermediary proxies from treating them as idle.

Deriving a key from a backup passphrase (Argon2id) takes 64 MiB. Each API process therefore runs at most two
derivations at once; other requests wait up to 10 seconds and then get `BACKUP_PASSPHRASE_BUSY`.

**Account lockouts** (mirror the TOTP lockout): 5 failed logins → 15-minute lockout; 5 failed TOTP
attempts → 15-minute lockout. Both are enforced in `db` with single-statement atomic increments.

Each TOTP code is accepted once: the last used time step is stored per user and earlier or equal steps are
rejected.

**Token revocation:** JWTs carry the account's `token_version`. Password changes, password resets and
email changes increment it, which immediately invalidates all issued tokens. Logout and revoking a single
session delete the refresh token only; an access token already issued stays valid for up to 15 minutes.

**Key warnings:** the API and worker log `insecure_key_configuration` at error level when a key is a
publicly known manifest default or `ENCRYPTION_SECRET_KEY` is shorter than 32 bytes. They still start,
because replacing the encryption key makes stored credentials unreadable.

TOTP setup returns recovery backup codes only once and stores bcrypt hashes. They are single-use: a code presented to disable TOTP is removed before the disable flow continues.

---

## 9. SSRF Protection

User-supplied provider URLs are validated before any egress (`storage/ssrf.go`):

- Loopback and link-local (incl. cloud metadata `169.254.169.254`) are **always** blocked.
- RFC1918/ULA private ranges are blocked when `MIGRATION_BLOCK_PRIVATE=1` (permitted by default because
  the tool migrates internal servers).
- DNS-rebinding (TOCTOU) is closed by re-resolving and re-validating the address inside the transport's
  `DialContext` immediately before each connection, while keeping the real hostname for TLS SNI/cert
  validation. The transport is bound to the configured hostname or literal IP and rejects a different
  dial target.
- User-configured provider, S3, and notification clients do not follow redirects. Configure canonical
  HTTPS and S3 regional endpoints directly.
- User-configured HTTP providers and custom S3 endpoints require HTTPS; plaintext HTTP and the former S3 `insecure=true` exception are rejected.
- `providerRegistry` is the source of truth for user-configured provider URL requirements: it marks the
  HTTPS-only providers and the providers that require SSRF egress validation. Custom S3 endpoint
  validation remains in the S3 provider because its endpoint is encoded in the `s3://` URL query.

---

## 10. Multi-Tenancy & Ownership

- Migrations, sync jobs, and backup jobs are owned by a user; `status`/`start`/`pause`/`cancel`/`delete`/report endpoints enforce a
  strict ownership check via `JWT sub` vs entity owner → `403 Forbidden` or `404 Not Found` (to avoid leaking existence).
- Schedule endpoints (`GET`/`DELETE /schedule/{id}`) and restore previews/runs use `VerifyOwnership` (EXISTS-based); a
  non-owning result returns `404 Not Found` to avoid leaking existence/ownership.
- **Roles:** `USER` (default) and `ADMIN`. ADMIN gains instance-wide oversight (user list, all
  migrations, all syncs, audit log). There is intentionally no separate `AUDITOR` role.
- Deactivating a user pauses their active migrations, sync jobs, and backup runs, and disables their schedules;
  reactivating re-enables schedules.

---

## 11. Admin Setup Wizard

On a fresh installation where no users exist in the database (`COUNT(*) == 0`), Clumoove automatically prompts for initial administrator setup via the Web UI.

### 11.1 Workflow

1. The Web UI checks `/api/auth/setup-status` (or `/api/settings`), receiving `needs_setup: true`.
2. The user enters their Display Name, Email, and Password directly in the Web UI.
3. Submitting sends a `POST /api/auth/setup-admin` request.
4. The API server verifies `IsSetupRequired(db) == true`, creates the account with role `ADMIN`, issues access/refresh tokens, and logs the administrator in immediately.
5. Once created, any subsequent calls to `/api/auth/setup-admin` return `403 Forbidden` (`SETUP_ALREADY_COMPLETED`).

---

## 12. Security Headers & Hardening

`securityHeadersMiddleware` sets on every response:

- `X-Content-Type-Options: nosniff`
- `X-Frame-Options: DENY`
- `Referrer-Policy: no-referrer`
- `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'` (all JSON responses; the OAuth
  callback sets its own nonce-based CSP)
- `Strict-Transport-Security` (over TLS, or over `X-Forwarded-Proto: https` when
  `TRUSTED_PROXY` is enabled for a proxy that strips client-supplied forwarding headers)

API server timeouts: read 30s, write 60s, idle 120s.

---

## 13. Audit Logging

A best-effort `audit_log` captures security-relevant events (logins, migration lifecycle, backup/restore actions, user
management, 2FA changes and login verification, password resets, email changes, settings updates). Entries never contain
tokens, TOTP codes, or backup codes. `ip` values are sanitized (control/CR-LF stripped) to
prevent log injection (CWE-117). Writes never block the primary request.

---

## 14. CSV Formula Injection

The migration and restore reports (`/migration/{id}/report`, `/restore/runs/{runID}/report`) neutralize spreadsheet formula-trigger characters
(`=`, `+`, `-`, `@`, tab, CR) by prefixing cells with a single quote, since file paths/error messages
originate from the (attacker-influenced) source server.

---

## 15. Structured Logging & Request Correlation

API and worker processes write one JSON record per log event to stdout through `slog`. Operators should
collect stdout as structured JSON rather than parsing rendered text. Each record includes the log level,
message, timestamp, `environment` from `LOG_ENVIRONMENT`, and `instance_id` from `INSTANCE_ID` when it
is configured.

- `LOG_LEVEL` controls the minimum emitted level. Valid values are `DEBUG`, `INFO`, `WARN`, and `ERROR`
  (case-insensitive); it defaults to `INFO`.
- `LOG_ENVIRONMENT` is an optional operator-defined deployment label, such as `development`, `staging`,
  or `production`. It identifies the emitting environment and does not change the configured log level.
- `INSTANCE_ID` is an optional stable identifier for one API or worker instance. Set a distinct value for
  each replica so events can be correlated with a process/container during incident response.
- Every API request receives a request ID. The ID is included in that request's structured logs and is
  returned in the `X-Request-ID` response header so support and operators can correlate a client report
  with server-side events.

Logs must never contain plaintext credentials or session material. Redact URL userinfo, `Authorization`
and `Cookie` headers, passwords, API keys, access/refresh tokens, client secrets, and equivalent values in
structured fields or error text. Do not log request or response bodies. File paths are personal metadata;
do not emit them at normal levels. `DEBUG` may include paths needed for diagnosis, so it must be enabled
only temporarily and only where operators accept that path-privacy risk.

An error is logged once at the boundary that handles it with the available operation context and request
ID. Callers propagate or wrap errors without logging the same failure again; the client still receives only
the machine-readable `error_code` described above.
