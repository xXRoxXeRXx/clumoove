# 04 – API Reference

All paths are prefixed with `/api`. JSON responses are produced with `writeJSON`. Error responses carry
**only** a machine-readable `error_code` (localized on the client via `translateApiError`); raw
`err.Error()` strings are never forwarded to the client for connection failures.

**Response conventions**
- Success: `200 OK` JSON (`{ "success": true, … }` for action endpoints).
- Connection-test/browse/mkdir logical failures: `200 OK` with `{ "success": false, "error_code": "…" }`
  (so the frontend can localize the message). They do **not** return `4xx`.
- Auth/validation errors: `writeError`/`writeValidationError`/`writeConflictError` with the typed
  `APIErrorCode` and the correct HTTP status.

**Protection legend**
- `public` — no auth.
- `refresh` — requires the HTTP-only refresh-token cookie and a non-empty `Origin` in the server's trusted-origin whitelist.
- `JWT` — requires `Authorization: Bearer <access_token>`.
- `admin` — JWT + `role == ADMIN` (enforced inside the handler).

Conflict strategies are allowlisted as `SKIP`, `OVERWRITE`, or `RENAME`. Migration starts default an omitted strategy to `SKIP`; sync creation defaults it to `OVERWRITE`. Immich validation: migration start rejects calendar/contact selections when either endpoint is `immich`, and an Immich target requires `conflict_strategy: "SKIP"`. `POST /sync` rejects either Immich endpoint with `IMMICH_SYNC_UNSUPPORTED`. Backup jobs and restore targets reject Immich entirely. Immich endpoints use a server URL and API key supplied in the password field; no username is required. MEGA endpoints use an email address in the username field and a password, with no provider URL; reusable MEGA session material is persisted encrypted after connection. MEGA supports files only, excludes accounts requiring MFA, and verifies transfers by target existence and size. Koofr uses its fixed public endpoint with an email/username and application password, no provider URL, its primary mount only, and MD5-based verification.

---

## Cloud File Manager (Phase 1)

| Route | Protection | Purpose |
|---|---|---|
| `GET /files/profiles/{profileID}/capabilities` | JWT | Returns profile and explicit manager capabilities. |
| `POST /files/profiles/{profileID}/entries:list` | JWT | Lists `files` with optional opaque `parent_ref`, sealed cursor, default limit of 500, and a maximum limit of 1000. |
| `POST /files/profiles/{profileID}/entries:resolve` | JWT | Resolves a stored path to sealed breadcrumbs, returning the nearest existing parent when necessary. |
| `DELETE /files/profiles/{profileID}/entries` | JWT | Deletes an item from `{ "ref", "recursive" }`; only sealed refs are accepted and root locators are forbidden. |
| `POST /files/profiles/{profileID}/entries:rename` | JWT | Renames one item from sealed `{ "ref", "destination_parent_ref"?, "new_name"?, "conflict_strategy"? }`. |
| `POST /files/profiles/{profileID}/entries:copy` | JWT | Copies one item with the same sealed-reference request shape; native-capable providers copy server-side and approved fallbacks stream via the API without disk retention. |
| `POST /files/profiles/{profileID}/entries:move` | JWT | Moves one item with the same sealed-reference request shape. |
| `PUT /files/profiles/{profileID}/content` | JWT | Streams one raw file body. `Content-Length` is required; `X-Clumoove-File-Name` is Base64URL UTF-8, `X-Clumoove-Parent-Ref` is an optional sealed directory ref, and `X-Clumoove-Conflict-Strategy` is `SKIP`, `OVERWRITE`, or `RENAME`. |
| `POST /files/profiles/{profileID}/directories` | JWT | Creates a directory from a name and optional sealed parent reference. |
| `POST /files/profiles/{profileID}/download-tickets` | JWT | Creates a single-use, 60-second download ticket from an opaque file ref. |
| `POST /files/profiles/{profileID}/archive-tickets` | JWT | Validates sealed file/directory refs and creates a one-use ZIP archive ticket. |
| `POST /files/profiles/{profileID}/entries:batch-delete` | JWT | Deletes a bounded collection of sealed refs, returning each outcome. |
| `POST /files/profiles/{profileID}/entries:batch-copy` | JWT | Copies a bounded collection to one sealed destination directory. |
| `POST /files/profiles/{profileID}/entries:batch-move` | JWT | Moves a bounded collection to one sealed destination directory. |
| `GET /files/download/{ticket}` | ticket | Streams an attachment without a JWT or remote path in the URL. |
| `GET /files/archive/{ticket}` | ticket | Streams the requested ZIP archive without a JWT or remote path in the URL. |
| `POST /files/profiles/{profileID}/transfers` | JWT | Copies or moves items to another saved connection as a background job. Returns `202` with `transfer_id`. |
| `GET /files/profiles/{profileID}/transfers` | JWT | Lists up to 20 transfers from or to this connection: unfinished ones, and those that completed or failed within the last minute. |
| `POST /files/transfers/{id}/cancel` | JWT (own) | Cancels a transfer. Returns `404 FILES_NOT_FOUND` for an unknown one and `409` if it can no longer be cancelled. |
| `POST /files/profiles/{profileID}/thumbnail` | JWT | Streams a thumbnail for an opaque file reference when the profile supports thumbnails. |

The file manager returns normal HTTP errors. Its `FILES_*` error codes are localized by the frontend. Upload returns `201` for upload/rename and `200` for skip; it returns `411 FILES_UPLOAD_LENGTH_REQUIRED`, `400 FILES_UPLOAD_SIZE_MISMATCH`, or `409 FILES_CONFLICT` as applicable. Rename/copy/move accept only sealed same-profile source and directory-destination references, never paths or native IDs. Omitting `destination_parent_ref` resolves only to the source parent. A collision returns `409 FILES_CONFLICT` with the permitted `conflict_strategies`; clients retry unchanged references explicitly with `SKIP`, `OVERWRITE`, or `RENAME`. Roots, no-op moves, and copying/moving a directory into itself or a descendant are rejected. A partial recursive fallback returns `FILES_PARTIAL_OPERATION`; clients must refresh rather than optimistically update. Directory creation accepts `{ "name", "parent_ref"? }` and returns `201`, `409 FILES_CONFLICT`, or `501 FILES_UNSUPPORTED_OPERATION`. Deletion returns `204`, returns `409 FILES_DIRECTORY_NOT_EMPTY` when a non-recursive directory is populated, and never accepts a path or native ID from the client. Thumbnail requests accept `{ "ref", "width"?, "height"? }`, return an image stream on `200`, and return `415` for unsupported or non-raster media, `502` when the provider sends an empty or non-media body, or `501` when thumbnails are unavailable. Images over 10 MiB abort the connection mid-transfer. All actions are capability-gated per profile; `copy` is independent of `move`, and `native_copy` indicates server-side copy availability. Native pagination is available where the profile advertises it; all other providers use deterministic, emulated paging with a 10,000-entry safety limit and return `FILES_DIRECTORY_CHANGED` if a folder changes between pages.

Batch requests accept at most 200 sealed refs and are non-transactional. They normalize selected descendants below selected path-backed directories, process independent entries sequentially, and return `{ "results": [{ "ref", "status", "error_code"? }] }`. Statuses are `deleted`, `copied`, `moved`, `conflict`, `failed`, or `not_attempted`. Initial batch copy/move requests omit `conflict_strategy`; only returned `conflict` refs are retried with one explicit strategy. Clients refresh after every completed batch, including partial results. Archive tickets have the same one-minute, one-use, no-store lifecycle as download tickets but use an independent archive stream lease. Archive planning expands directories breadth-first and rejects more than 10,000 files, 20 levels, 20 GiB declared size, or ZIP names longer than 256 normalized characters. ZIP output is streamed with no disk staging. Expected member failures are omitted and represented only by `_clumoove-failures.json` machine-readable error codes; stream/setup failures terminate the response. The 20 GiB limit is also enforced on the bytes actually received: if a provider under-reports sizes, the connection is aborted and the ZIP is left unfinished, so the download fails instead of appearing complete.

Transfers between connections accept `{ "refs", "target_profile_id", "target_parent_ref"?, "operation", "conflict_strategy"? }`. `operation` is `COPY` or `MOVE`, `conflict_strategy` defaults to `SKIP`, and a missing `target_parent_ref` means the root of the target. `target_profile_id` must differ from the source connection. Transfers run as migrations in the worker but do not appear in `GET /migration`. Each list entry contains `id`, `operation`, `status`, `source_profile_name`, `target_profile_name`, `total_files`, `processed_files`, `failed_files`, and `skipped_files`.

---

## 1. Authentication

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `POST` | `/auth/register` | public | Create account (password ≥ 12 chars). |
| `GET` | `/auth/setup-status` | public, rate-limited | Returns `{ needs_setup }` for initial administrator bootstrap. |
| `POST` | `/auth/setup-admin` | public, rate-limited | Creates the sole initial `ADMIN` user and issues a session. Body: `email`, `password`, `display_name`, optional `language`. Returns `403 SETUP_ALREADY_COMPLETED` after bootstrap. |
| `POST` | `/auth/login` | public | Login → JWT access + refresh cookie. Returns `2fa_pending` token if 2FA enabled. |
| `POST` | `/auth/totp` | public | Verify TOTP code (2FA) or a backup code using the 5-min temp token; returns full JWT. `401 TOTP_SECRET_UNREADABLE` if the TOTP secret cannot be decrypted, in which case only backup codes are accepted. |
| `POST` | `/auth/refresh` | refresh | Rotate access token from refresh cookie. |
| `POST` | `/auth/logout` | refresh | Invalidate refresh token. |
| `GET` | `/auth/me` | JWT | Current user profile. `totp_setup_required: true` if 2FA is enabled but its TOTP secret cannot be decrypted; also part of `user` when signing in. |
| `GET` | `/auth/sessions` | JWT | List the caller's active renewable sessions (ID, device user-agent, created and expiry timestamps). |
| `DELETE` | `/auth/sessions/{id}` | JWT | Revoke one of the caller's renewable sessions; a session owned by another user is not disclosed. |
| `PUT` | `/auth/me` | JWT | Update display name. |
| `POST` | `/auth/change-password` | JWT (allow must-change) | Change password. |
| `GET` | `/auth/2fa/setup` | JWT | Begin TOTP setup (returns secret/QR). |
| `POST` | `/auth/2fa/enable` | JWT | Enable 2FA (verify first code + backup codes). |
| `POST` | `/auth/2fa/disable` | JWT | Disable 2FA with a TOTP or backup code. Invalidates all issued access tokens and returns a new `access_token` for the caller. `400 TOTP_SECRET_UNREADABLE` as for `/auth/totp`. |
| `GET` | `/auth/2fa/status` | JWT | 2FA enabled? |
| `GET` | `/auth/password-reset-available` | public | Whether the database-backed instance mailer is configured. |
| `POST` | `/auth/forgot-password` | public | Send reset email (rate-limited). |
| `PUT` | `/auth/me/language` | JWT | Persist the user's notification and email language (`de` or `en`). |
| `POST` | `/auth/reset-password` | public | Set new password via token. |
| `GET` | `/auth/email-change-available` | public | Whether email-change is available. |
| `POST` | `/auth/change-email` | JWT | Request email change (separate confirmation links to the current and the new address). Rate-limited per IP, account (5/hour), and new address (3/hour). |
| `POST` | `/auth/confirm-email-change` | public | Confirm one of the two email-change links. Returns `completed: false` until both addresses have confirmed. |

---

## 2. Migrations

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/migration` | JWT | List the user's migrations. |
| `GET` | `/migration/stream` | JWT | SSE migration-stream (rate-limited, capped per user). |
| `POST` | `/migration/connect` | JWT | Connection test for source **and** target; returns source listing. Rate-limited. |
| `POST` | `/migration/connect/test` | JWT | Rate-limited single-side connection test. Body uses the source or target provider/credentials (or saved profile) plus `role: "source" | "target"`; logical failures use `{ success: false, error_code }`. |
| `POST` | `/migration/browse` | JWT | Browse source directories/calendars/contacts. Rate-limited. |
| `POST` | `/migration/mail-folders` | JWT | Folders of the source and the target mailbox with their roles, plus the suggested folder mapping and selection. Rate-limited. |
| `POST` | `/migration/mail-folders/sizes` | JWT | Total message size of every source mail folder: `{ success, folders: [{ path, role, size_bytes }] }`. Takes the `source_*` fields of `/migration/browse` and serves the duration estimate under a daily provider limit. Logical failures use `{ success: false, error_code }`. Rate-limited. |
| `POST` | `/migration/target/browse` | JWT | Browse target directories. Rate-limited. |
| `POST` | `/migration/target/mkdir` | JWT | Create a target directory. Rate-limited. |
| `POST` | `/migration/start` | JWT | Create + start a migration (optional `scheduled_time`). |
| `GET` | `/migration/{id}` | JWT (own) | Migration status + resource stats. |
| `GET` | `/migration/{id}/stream` | JWT (own) | SSE detail stream. Sends `migration` immediately and only when its sanitized payload changes; terminal migrations send once and close. |
| `POST` | `/migration/{id}/pause` | JWT (own) | Pause (`RUNNING`/`INDEXING` only). |
| `POST` | `/migration/{id}/resume` | JWT (own) | Resume (`PAUSED`/`PAUSED_CONNECTION_LOSS`). |
| `POST` | `/migration/{id}/cancel` | JWT (own) | Cancel; marks tasks cancelled + publishes Redis cancel event. |
| `DELETE` | `/migration/{id}` | JWT (own) | Delete migration + cascading tasks. |
| `GET` | `/migration/{id}/report` | JWT (own) | CSV report (failed tasks + skipped indexing errors). |
| `GET` | `/migration/{id}/errors` | JWT (own) | Paginated JSON error list (final transfer failures + indexing errors); accepts `limit` (max. 100) and `offset`. |
| `POST` | `/migration/{id}/retry-failed` | JWT (own) | Re-enqueue failed tasks (`COMPLETED`/`FAILED` only). |
| `POST` | `/migration/{id}/reauth` | JWT (own) | Replaces OAuth tokens for `role` `source` or `target`. Body: `role`, `access_token`, `refresh_token`, optional `expires_in`; resets failed tasks for retry and returns the retried count. |
| `POST` | `/migration/{id}/reindex` | JWT (own) | Re-run indexing for a `FAILED` migration. |
| `PUT` | `/migration/{id}/threads` | JWT (own) | Live thread count (1–16). |
| `PUT` | `/migration/{id}/bandwidth` | JWT (own) | Live bandwidth limit (0–1000 Mbps); publishes Redis event. |

> **Ownership:** endpoints operating on a specific migration compare the JWT `sub` against
> `mig.UserID` and return `403 Forbidden` on mismatch. The authenticated detail SSE endpoint uses the
> same JWT middleware, so no credential is accepted in a query parameter.

---

## 3. Sync Engine

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/sync` | JWT | List the user's sync jobs. |
| `GET` | `/sync/stream` | JWT | SSE sync-stream for real-time progress. |
| `POST` | `/sync` | JWT | Create a new sync job. Omitted settings default to `direction` `one_way`, `conflict_strategy` `OVERWRITE`, `interval_minutes` 15, `threads` 8, `bandwidth_limit_mbps` 0 (unlimited), `target_dir` `/`, and the whole source root for `selected_paths`. Any other value must follow the same rules as the edit endpoints below. |
| `GET` | `/sync/{id}` | JWT (own) | Sync job status + stats. |
| `POST` | `/sync/{id}/start` | JWT (own) | Manually trigger a sync run. |
| `POST` | `/sync/{id}/pause` | JWT (own) | Pause a running sync job. |
| `POST` | `/sync/{id}/resume` | JWT (own) | Resume a paused sync job. |
| `POST` | `/sync/{id}/reauth` | JWT (own) | Replaces OAuth tokens for `role` `source` or `target`. Body: `role`, `access_token`, `refresh_token`, optional `expires_in`; returns the job to `IDLE`. |
| `DELETE` | `/sync/{id}` | JWT (own) | Delete sync job + cascading state/tasks. |
| `GET` | `/sync/{id}/report` | JWT (own) | Download CSV report for sync errors. |
| `GET` | `/sync/{id}/errors` | JWT (own) | Paginated JSON list of final transfer failures; accepts `limit` (max. 100) and `offset`. |
| `PUT` | `/sync/{id}/threads` | JWT (own) | Live thread count (1–16). |
| `PUT` | `/sync/{id}/bandwidth` | JWT (own) | Live bandwidth limit (0–1000 Mbps); publishes Redis event. |
| `GET` | `/sync/{id}/browse` | JWT (own) | Rate-limited browse of stored sync credentials. Query: `role=source|target` (source default), `path` (`/` default), `resource_type=files|calendars|contacts` (`files` default). Logical connection/listing failures use `{ success: false, error_code }`. |
| `POST` | `/sync/{id}/mkdir` | JWT (own) | Rate-limited. Creates a folder at the target with the stored sync credentials. Body: `role` (must be `target`), `path` (parent folder), and `name`. Logical failures use `{ success: false, error_code }`. |
| `PUT` | `/sync/{id}/schedule` | JWT (own) | Updates the interval. Body: `{ "interval_minutes" }`; allowed values are 5, 15, 30, 60, 360, and 1440, plus the current interval of a job that was created with another one. Other values return `400 SYNC_INTERVAL_INVALID`. |
| `PUT` | `/sync/{id}/scope` | JWT (own) | Updates an inactive job's scope. Body: `selected_paths` (required; an empty list means the whole source root, a missing or null one returns `400 NO_SOURCE_PATHS`), optional `target_dir`, `conflict_strategy`, `direction`, and `delete_propagation`; active jobs return `409 SYNC_INVALID_STATE`. |

---

## 4. Backup & Snapshot Catalog

All backup routes are JWT-protected and owner-scoped. Only creating an encrypted backup, starting a
restore of one, importing one, and testing or changing its passphrase take the passphrase.

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/backup` | JWT | List the user's backup jobs, with the same fields as `GET /backup/{id}`. |
| `GET` | `/backup/stream` | JWT | SSE stream of the caller's `backup_jobs` updates, with keepalives; this is not a WebSocket. |
| `POST` | `/backup` | JWT | Create a new backup job. Body: `source_profile_id`, `target_profile_id`, `selected_paths`, `target_dir`, `cron_expression`, `timezone`, `retention_count` (`1..365`), `threads` (`1..16`), and the [encryption choice](#encryption-of-a-new-backup). Answers `200` with `{ "id" }`. |
| `POST` | `/backup/import/find` | JWT | List the backup repositories in a folder of a saved connection. See [Importing a backup](#importing-a-backup). |
| `POST` | `/backup/import` | JWT | Import an encrypted repository to restore from it. See [Importing a backup](#importing-a-backup). |
| `GET` | `/backup/{id}` | JWT (own) | Get backup job details, status, latest run stats. `encrypted` says whether a passphrase protects the contents, or is `null` if this version does not know the repository format; key material is never returned. `catalog_copied_at` is the time of the last catalog copy at the target, `catalog_omitted_snapshots` the number of oldest snapshots that did not fit into it, and `imported` marks restore-only jobs. |
| `PUT` | `/backup/{id}` | JWT (own) | Update cron schedule, timezone, retention, and threads. Body: `cron_expression`, `timezone`, `retention_count` (`1..365`), `threads` (`1..16`). Encryption cannot be changed; other fields are ignored. |
| `GET` | `/backup/{id}/runs` | JWT (own) | List run history for a backup job. |
| `POST` | `/backup/{id}/run` | JWT (own) | Manually queue a backup run. |
| `POST` | `/backup/{id}/pause` | JWT (own) | Pause an active backup job/run. |
| `POST` | `/backup/{id}/resume` | JWT (own) | Resume a paused backup job. |
| `POST` | `/backup/{id}/passphrase/test` | JWT (own) | Check that a passphrase opens every data key of an encrypted backup, without downloading packs. Body: `{ "passphrase" }`. |
| `PUT` | `/backup/{id}/passphrase` | JWT (own) | Change the passphrase of an encrypted backup. Body: `{ "current_passphrase", "new_passphrase" }`. The new one needs at least 12 characters and must not be too simple. |
| `PUT` | `/backup/{id}/credentials` | JWT (own) | Replace the source or target credentials of an existing job with those of a saved connection to the same account. Body: `{ "role": "source" \| "target", "profile_id", "account_confirmed"? }`. |
| `DELETE` | `/backup/{id}` | JWT (own) | Queue the deletion of a backup job, its snapshots, and its recorded packs at the target (`202`). Needs no passphrase. For an imported job, only the import is removed and the target stays unchanged. |
| `GET` | `/backup/{id}/snapshots` | JWT (own) | List completed point-in-time snapshots for the backup job. |
| `GET` | `/backup/{id}/snapshots/{snapshotID}/items` | JWT (own) | Browse files and directories within a specific point-in-time snapshot. |

### Encryption of a new backup

`POST /backup` requires exactly one of these, because the choice is permanent:

- **Encrypted:** `"passphrase"` with at least 12 characters and `"passphrase_loss_acknowledged": true`, which confirms
  that a lost passphrase cannot be reset.
- **Unencrypted:** `"unencrypted": true`, without the other two fields.

A request with neither is rejected, so clients written before encrypted backups existed cannot create unencrypted jobs
by accident. No job is created when the request ends with one of these errors:

| Status | `error_code` | Meaning |
| :----- | :----------- | :------ |
| `400` | `BACKUP_PASSPHRASE_REQUIRED` | Neither a passphrase nor `"unencrypted": true` was sent. |
| `400` | `BACKUP_PASSPHRASE_TOO_SHORT` | The passphrase has fewer than 12 characters, counted as described below. |
| `400` | `BACKUP_PASSPHRASE_TOO_SIMPLE` | The passphrase has only digits, fewer than 6 different characters, or repeats a shorter text. |
| `400` | `BACKUP_PASSPHRASE_LOSS_NOT_ACKNOWLEDGED` | `passphrase_loss_acknowledged` is missing or `false`. |
| `400` | `BACKUP_ENCRYPTION_CHOICE_INVALID` | `"unencrypted": true` was combined with a passphrase or the acknowledgement. |
| `503` | `BACKUP_PASSPHRASE_BUSY` | Too many passphrases are being processed at once. Try again. |

### Testing and changing the passphrase

Both requests answer `200` with `{ "success": true }`. A request that ends with an error
listed here has not changed the passphrase itself:

| Status | `error_code` | Meaning |
| :----- | :----------- | :------ |
| `400` | `BACKUP_PASSPHRASE_REQUIRED` | The passphrase, or the current one for a change, is missing. |
| `400` | `BACKUP_PASSPHRASE_TOO_SHORT` | The new passphrase has fewer than 12 characters. Characters are Unicode code points after NFC normalization, not bytes. |
| `400` | `BACKUP_PASSPHRASE_TOO_SIMPLE` | The new passphrase is too easy to guess, as for a new backup. |
| `400` | `BACKUP_PASSPHRASE_WRONG` | The passphrase, or the current one for a change, is wrong. |
| `404` | `BACKUP_NOT_FOUND` | The job does not exist or belongs to someone else. |
| `409` | `BACKUP_NOT_ENCRYPTED` | The job is not encrypted. |
| `409` | `BACKUP_INVALID_STATE` | The job is being deleted. |
| `409` | `BACKUP_IMPORT_RESTORE_ONLY` | The passphrase of an imported job cannot be changed here. |
| `409` | `BACKUP_PASSPHRASE_CONFLICT` | Another change was stored, or the deletion started, during this change. This one was not applied. |
| `409` | `BACKUP_KEY_INVALID` | Stored keys are unusable. |
| `429` | `RATE_LIMITED` | Too many attempts; the limit is shared with starting restores and importing. |
| `503` | `BACKUP_PASSPHRASE_BUSY` | Too many passphrases are being checked at once; nothing was tried. |

If a change gets no answer or `INTERNAL_ERROR`, test which passphrase works.

### Replacing the credentials of a backup job

A job keeps its own encrypted copy of the credentials, so updating a saved connection does not change it.
`PUT /backup/{id}/credentials` tests the saved connection, checks that it leads to the same account and, for the target, to
the repository of the job, and then takes its credentials over. It does not need the stored credentials to be readable. It
answers `200` with `{ "success": true }`. After any error, the stored credentials are unchanged:

| Status | `error_code` | Meaning |
| :----- | :----------- | :------ |
| `400` | `MISSING_REQUIRED_FIELDS` | `role` is not `source` or `target`, or `profile_id` is missing. |
| `400` | `PROFILE_URL_REQUIRED` | The URL of the connection is not allowed. |
| `400` | `URL_CONTAINS_CREDENTIALS` | The URL of the connection contains a username or password. |
| `404` | `BACKUP_NOT_FOUND` / `PROFILE_NOT_FOUND` | The job or the connection does not exist or belongs to someone else. |
| `409` | `BACKUP_ACCOUNT_MISMATCH` | The provider, address, or account differs, or the OAuth account could not be confirmed. |
| `409` | `BACKUP_ACCOUNT_UNCONFIRMED` | Only the display name of the OAuth account could be compared, and it matches. Ask the user and repeat the request with `"account_confirmed": true`, which has no effect on any other check. |
| `409` | `BACKUP_REPOSITORY_MISMATCH` | The repository of the job is not in its target folder. |
| `409` | `BACKUP_REPOSITORY_FORMAT_UNSUPPORTED` | This version does not know the repository format. |
| `409` | `BACKUP_CREDENTIALS_IN_USE` | A run, check, restore, or deletion is using the credentials. |
| `409` | `BACKUP_PROFILE_UNREADABLE` | The credentials of the saved connection cannot be decrypted. Enter them again there first. |
| `409` | `BACKUP_IMPORT_RESTORE_ONLY` | An imported job has no source. |
| `429` | `RATE_LIMITED` | Too many attempts. |
| `502` | `BACKUP_CONNECTION_FAILED` | The connection test failed. |

### Importing a backup

An encrypted backup of another or a lost instance can be imported from its target. The import can only be used to
restore, and it never changes the target.

1. `POST /backup/import/find` with `target_profile_id` and `target_dir`, the folder that was chosen for the backup.
   Answers `200` with a list of `{ "repository_id", "importable", "copied_at" }`. `importable` is `false` without a
   catalog copy, as for unencrypted backups.
2. `POST /backup/import` with the same fields plus `repository_id` and `passphrase`. Answers `202` with `{ "id" }`.
3. The new job has the status `IMPORTING` until a worker has read the catalog. It then becomes `IMPORTED`, or
   `IMPORT_FAILED` with `BACKUP_IMPORT_DAMAGED`, `BACKUP_IMPORT_FAILED`, `BACKUP_IMPORT_INTERRUPTED`,
   `BACKUP_IMPORT_OUTDATED` (the copies were replaced meanwhile), `BACKUP_IMPORT_TOO_LARGE` (all imports of a user together
   are limited to 4 GiB), `BACKUP_CONNECTION_FAILED`, or `BACKUP_REPOSITORY_FORMAT_UNSUPPORTED`. To try again, delete the job first.

| Status | `error_code` | Meaning |
| :----- | :----------- | :------ |
| `400` | `BACKUP_PASSPHRASE_REQUIRED`, `BACKUP_PASSPHRASE_WRONG` | As for testing the passphrase. |
| `400` | `BACKUP_IMPORT_NO_COPY` | `repository_id` is not a repository ID. |
| `409` | `BACKUP_IMPORT_NO_COPY` | The repository has no usable catalog copy. |
| `409` | `BACKUP_IMPORT_EXISTS` | You have already imported the repository. The job that writes to it does not prevent an import. |
| `409` | `BACKUP_REPOSITORY_FORMAT_UNSUPPORTED` | The copy was written by a newer version. |
| `429` | `RATE_LIMITED` | Too many attempts; the limit is shared with the other passphrase operations. |
| `502` | `BACKUP_CONNECTION_FAILED`, `BACKUP_IMPORT_READ_FAILED` | The target could not be reached or read. |

---

## 5. Restore Engine

All restore routes are JWT-protected and owner-scoped. An unknown or foreign preview, run, or job returns a non-leaking `404`.

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `POST` | `/backup/{id}/snapshots/{snapshotID}/restore/previews` | JWT (own) | Queues a mandatory async preview. Body accepts up to 1000 selected paths, target profile/credentials, root, conflict strategy, `threads` (`1..16`), `bandwidth_mbps` (`0..1000`). |
| `GET` | `/restore/previews/{previewID}` | JWT (own) | Reads preview status and conflict counts. Ready previews expire after 30 minutes. |
| `POST` | `/restore/previews/{previewID}/cancel` | JWT (own) | Cancels an unconsumed preview. |
| `POST` | `/restore/previews/{previewID}/consume` | JWT (own) | Consumes one ready preview and creates a queued restore run. For an encrypted backup the body must be `{ "passphrase" }`; unencrypted ones need no body. `BACKUP_PASSPHRASE_REQUIRED` and `BACKUP_PASSPHRASE_WRONG` (`400`), `RATE_LIMITED` (`429`), and `BACKUP_PASSPHRASE_BUSY` (`503`) leave the preview ready for another attempt. `BACKUP_KEY_INVALID` (`409`) means that the stored keys are unusable. |
| `GET` | `/restore` or `/restore/runs` | JWT | Lists restore-run history for the caller. |
| `GET` | `/restore/runs/{runID}` | JWT (own) | Reads one restore run and progress counters. |
| `GET` | `/restore/runs/{runID}/stream` | JWT (own) | SSE stream for owner-scoped live run progress, including initial event and keepalives. |
| `GET` | `/restore/runs/{runID}/items` | JWT (own) | Lists immutable run item outcomes. |
| `POST` | `/restore/runs/{runID}/cancel` | JWT (own) | Requests durable cancellation. A file that is being uploaded stops within seconds and its staging file is removed; files already in place are not rolled back. |
| `DELETE` | `/restore/jobs/{jobID}` | JWT (own) | Deletes a retained terminal restore job. |
| `GET` | `/restore/runs/{runID}/report` | JWT (own) | Downloads a terminal run CSV report. |

The server computes a versioned SHA-256 restore configuration fingerprint from the immutable snapshot, normalized selected paths, target provider/profile identity/root, and conflict strategy. Resource limits and credentials are excluded, so future retry runs can require the same data-placement configuration while receiving fresh credentials.

A run of an encrypted backup that lacks a usable data key fails with `RESTORE_KEY_UNAVAILABLE`, for example after
`ENCRYPTION_SECRET_KEY` was replaced during the restore. This does not mean that the backup is damaged. A new attempt needs a
new preview and the passphrase again.

---

## 6. Repository Verification

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `POST` | `/backup/{id}/verify` | JWT (own) | Creates a metadata, byte-budgeted, or full repository check. `BUDGETED` requires `byte_budget` from 64 MiB through 1 TiB; `FULL` requires `confirm_full: true`. |
| `GET` | `/backup/{id}/verify` | JWT (own) | Lists check history and progress. |
| `GET` | `/backup/{id}/verify/{verifyID}` | JWT (own) | Reads one owner-scoped repository check. |
| `GET` | `/backup/{id}/verify/{verifyID}/stream` | JWT (own) | SSE stream for owner-scoped repository-check progress and keepalives. |
| `POST` | `/backup/{id}/verify/{verifyID}/cancel` | JWT (own) | Cancels a queued or running repository check. |

`METADATA` compares only the existence and size of packs. `FULL` also reads every pack and compares checksums, and
`BUDGETED` does so until its byte budget is used up. None of them needs the passphrase of an encrypted backup or proves
that the user still has the right one.

---

## 7. Connection Profiles

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/profiles` | JWT | List stored connection profiles for the current user. |
| `POST` | `/profiles` | JWT | Create a reusable connection profile. |
| `GET` | `/profiles/{id}` | JWT (own) | Profile details. |
| `PUT` | `/profiles/{id}` | JWT (own) | Update connection profile. |
| `DELETE` | `/profiles/{id}` | JWT (own) | Delete connection profile. |
| `POST` | `/profiles/{id}/test` | JWT (own) | Perform connection test using saved profile credentials. |

### SharePoint discovery

Both routes are used to choose a document library before a connection is saved. They are rate-limited and take either an
`access_token` or the `profile_id` of a saved SharePoint connection.

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `POST` | `/sharepoint/sites` | JWT | Searches sites by `query`. Returns `sites` with `id`, `display_name`, `name`, and `web_url`. |
| `POST` | `/sharepoint/libraries` | JWT | Lists the document libraries of `site_id`. Returns `libraries` with `id`, `name`, `web_url`, `drive_type`, and the `connection_url` to save. |

Errors: `400 SHAREPOINT_SITE_ID_INVALID`, `401 SHAREPOINT_AUTH_REQUIRED`, `403 SHAREPOINT_PERMISSION_DENIED`, and `502`
with `SHAREPOINT_SITES_FAILED` or `SHAREPOINT_LIBRARIES_FAILED`.

---

## 8. Schedules

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/schedule` | JWT | List the user's schedules. |
| `GET` | `/schedule/{id}` | JWT (own) | Schedule detail. Returns `404 Not Found` (not `403`) if not owned. |
| `DELETE` | `/schedule/{id}` | JWT (own) | Delete schedule (returns `404` if not owned). |

---

## 9. Settings

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/settings` | public | Read instance setting(s). |
| `PUT` | `/settings` | admin | Update the instance registration setting. Body: `{ "key": "registrations_enabled", "value": "true" | "false" }`. |
| `GET` | `/settings/notifications` | JWT | List notification preferences; includes `email_available` and returns the email channel only when the instance mailer is configured. |
| `PUT` | `/settings/notifications` | JWT | Update a channel. The `email` channel accepts only `{ type, enabled }`; other channels retain their user configuration. |
| `POST` | `/settings/notifications/test` | JWT | Send a test through a configured non-email notification channel. Instance-mailer tests are admin-only. |
| `POST` | `/user/avatar` | JWT | Upload avatar. |
| `DELETE` | `/user/avatar` | JWT | Remove avatar. |

---

## 10. Admin (ADMIN only)

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `POST` | `/admin/users` | admin | Create a user with role + must-change flag. |
| `POST` | `/admin/users/{id}/suspend` | admin | Deactivate user (pauses active migrations, syncs, and backups, cancels active work, disables schedules). |
| `POST` | `/admin/users/{id}/reactivate` | admin | Reactivate user (re-enables schedules). |
| `DELETE` | `/admin/users/{id}` | admin | Delete user (cascade). |
| `PUT` | `/admin/users/{id}/role` | admin | Change role (`USER`/`ADMIN`). |
| `GET` | `/admin/users` | admin | Paginated user list. |
| `GET` | `/admin/stats` | admin | Global stats (users, migrations/tasks by status). |
| `GET` | `/admin/migrations` | admin | All migrations across users (with owner email). |
| `GET` | `/admin/syncs` | admin | All sync jobs across users (with owner email). |
| `GET` | `/admin/settings/smtp` | admin | Read the instance SMTP configuration without its password; includes `configured` and `smtp_password_set`. |
| `PUT` | `/admin/settings/smtp` | admin | Create or update the instance SMTP configuration. Password may be omitted after initial setup; only `tls` and `starttls` are accepted. |
| `POST` | `/admin/settings/smtp/test` | admin | Send a localized test email to the authenticated administrator. |
| `DELETE` | `/admin/settings/smtp` | admin | Remove the instance SMTP configuration. |
| `GET` | `/admin/settings/oauth` | admin | List all five OAuth providers with `configured`/`client_id`/`client_secret_set` and the read-only `redirect_uri`. |
| `PUT` | `/admin/settings/oauth/{provider}` | admin | Create or update the client credentials for one provider (`google`, `onedrive`, `dropbox`, `hidrive`, `box`). `client_secret` may be omitted to keep the existing secret. |
| `DELETE` | `/admin/settings/oauth/{provider}` | admin | Remove the stored credentials for one provider. |
| `GET` | `/audit/log` | admin | Paginated/filtered audit log. |

If a user suspension commits but a Redis sync-cancellation event cannot be published, the endpoint still returns `200` with `partial: true`; the affected job IDs are recorded in the suspension audit entry for operator follow-up.

---

## 11. OAuth

| Method | Path | Protection | Description |
| :----- | :--- | :--------- | :---------- |
| `GET` | `/oauth/auth` | public | Begin OAuth2 flow (Dropbox/Google/OneDrive/HiDrive/Box); redirects to provider. |
| `GET` | `/oauth/callback` | public | Provider callback; sets tokens, posts result to opener via `postMessage`. |

---

## 12. Start Request Shape (reference)

`POST /api/migration/start` accepts a `StartRequest`:

```jsonc
{
  "source_url": "https://…",
  "source_username": "…",
  "source_password": "…",            // encrypted server-side
  "source_refresh_token": "…",       // OAuth (encrypted)
  "source_token_expires_in": 3600,
  "target_url": "https://…",
  "target_username": "…",
  "target_password": "…",
  "target_refresh_token": "…",
  "target_token_expires_in": 3600,
  "source_provider": "nextcloud",    // whitelisted
  "target_provider": "webdav",
  "conflict_strategy": "SKIP",        // SKIP | OVERWRITE | RENAME
  "paths": ["/Documents"],
  "calendars": [],
  "contacts": [],
  "target_dir": "/",
  "threads": 8,                       // 1–16
  "bandwidth_limit_mbps": 0,          // 0–1000
  "scheduled_time": null              // RFC3339; if set → SCHEDULED + one-shot schedule
}
```

Validation rules applied server-side:
- At least one of `paths`/`calendars`/`contacts`/`mails` required.
- Provider values must be in the whitelist (`nextcloud`, `opencloud`, `webdav`, `dropbox`, `google`, `onedrive`, `sharepoint`, `hidrive`, `smb`, `s3`,
   `sftp`, `ftp`, `magentacloud`, `koofr`, `local`, `immich`, `seafile`, `mega`, `box`, `imap`, `gmail`, `outlook`).
- `imap`, `gmail`, and `outlook` transfer only `mails`.
- `ftp`, `magentacloud`, `koofr`, `onedrive`, `hidrive`, `local`, `seafile`, `immich`, `mega`, and `box` are files-only (reject calendars/contacts on source or target).
- `ftp` accepts only `ftp://host:21?tls=explicit` for explicit FTPS or `ftps://host:990` for implicit FTPS. Plain FTP,
  URL userinfo, certificate-validation bypasses, and custom CAs are not supported. Credentials belong in the encrypted
  username/password request fields, not the URL.
- An Immich target requires `conflict_strategy: "SKIP"`; Immich relies on native duplicate detection and does not support overwrite or rename. Immich can be used only for one-time migrations, not sync jobs or backup/restore operations.
- MEGA uses its personal Cloud Drive over HTTPS. Accounts requiring MEGA MFA are unsupported. Same-name sibling nodes are rejected as ambiguous rather than selected by path.
- Per-user cap of `maxActiveMigrations` (10) simultaneous active migrations. It also applies to `retry-failed`, `reindex`,
  `catch-up`, and re-authorization, which return `409 TOO_MANY_ACTIVE_MIGRATIONS`.
- `mails` entries must not contain `.` or `..` segments (`400 FOLDER_PATH_INVALID`).
- `threads` must be 1–16 (omitted or `0`: 8) and `bandwidth_limit_mbps` 0–1000. Other values return `400 THREADS_OUT_OF_RANGE` or
  `400 BANDWIDTH_OUT_OF_RANGE`; they are not adjusted.
- `scheduled_time`, when present, must parse as RFC3339 and be in the future.

---

## 13. Allowed Actions

Migration, sync and backup list, detail and stream payloads carry `allowed_actions`: the user actions
(`start`, `pause`, `resume`, `cancel`, and for sync jobs `edit_scope`) the job's current status allows. The backend is the single source
of truth (`backend/internal/db/job_actions.go`); the same status sets are bound into the SQL guard of each
transition, and the dashboards render their controls from this field instead of hard-coded status lists.

| Kind | `start` | `pause` | `resume` | `cancel` | `edit_scope` |
| :--- | :------ | :------ | :------- | :------- | :----------- |
| Migration | - | `RUNNING`, `INDEXING` | `PAUSED`, `PAUSED_CONNECTION_LOSS` | `PENDING`, `SCHEDULED`, `INDEXING`, `RUNNING`, `VERIFYING`, `PAUSED`, `PAUSED_CONNECTION_LOSS` | - |
| Sync job | `IDLE`, `FAILED` | `IDLE`, `INDEXING`, `RUNNING`, `VERIFYING` | `PAUSED` | - | `IDLE`, `PAUSED`, `FAILED` |
| Backup job | `IDLE`, `FAILED` | `IDLE`, `FAILED`, `QUEUED`, `SCANNING`, `RUNNING`, `VERIFYING` | `PAUSED` | - | - |

`PAUSED_CONNECTION_LOSS` is deliberately different per kind. A migration may be resumed by the user early,
because its task queue and progress are preserved. A sync job in `PAUSED_CONNECTION_LOSS` has no user
action: the worker's connection recovery releases it to `IDLE` and makes its schedule due, and the status
counts as an active pass, so a manual pause, resume or start would race that recovery.

---

## 14. Error Codes

Error codes are typed constants (`APIErrorCode`). Examples include `ErrMigrationNotOwned`,
`ErrMigrationNotFound`, `ErrMigrationInvalidState`, `ErrProviderUnsupported`, `ErrSourceConnectionFailed`,
`ErrTargetConnectionFailed`, `ErrRateLimited`, `ErrThreadsOutOfRange`, `ErrBandwidthOutOfRange`,
`ErrCorsOriginUntrusted`, `ErrInvalidBody`, `ErrNoSourcePaths`, `ErrEncryptionFailed`,
`ErrTooManyActiveMigrations`, `ErrBackupNotFound` (`BACKUP_NOT_FOUND`), `ErrBackupNotEncrypted`
(`BACKUP_NOT_ENCRYPTED`), `ErrBackupPassphraseTooShort` (`BACKUP_PASSPHRASE_TOO_SHORT`),
`ErrBackupPassphraseLossNotAcknowledged` (`BACKUP_PASSPHRASE_LOSS_NOT_ACKNOWLEDGED`),
`ErrBackupEncryptionChoiceInvalid` (`BACKUP_ENCRYPTION_CHOICE_INVALID`),
`ErrBackupPassphraseConflict` (`BACKUP_PASSPHRASE_CONFLICT`), `ErrRestoreNotFound`
(`RESTORE_NOT_FOUND`), `ErrRestorePreviewInvalidState` (`RESTORE_PREVIEW_INVALID_STATE`),
`ErrRestorePreviewExpired` (`RESTORE_PREVIEW_EXPIRED`), and `ErrRestoreTypeConflict`
(`RESTORE_TYPE_CONFLICT`). Each must be added to **both** locale files under `errors.*`. The frontend
maps unknown codes to `errors.UNKNOWN`.
