# 02 – Backend

The backend is a single Go module (`backend/`) with two binary entrypoints that share the same
internal packages. It is written in Go 1.26 and uses the standard library `net/http` mux
(Go 1.22 method/pattern routing) — no external router dependencies.

Immich is a files-only, one-time-migration provider. Its API key is stored as the encrypted password, URLs use the normal SSRF-safe transport, and API handlers reject calendars, contacts, non-`SKIP` target conflicts, and sync/backup/restore job creation involving Immich.

## Cloud File Manager (Phase 1)

`cmd/api/file_profile_resolver.go` resolves an owned saved profile fail-closed, decrypts its credentials with the field-domain AAD, refreshes expiring OAuth access tokens, scopes Local access to the JWT user, and constructs the provider through `storage.NewProvider`. `file_handlers.go` seals user/profile-bound references and cursors with independent crypto domains, resolves stored quick-link paths to sealed breadcrumbs, issues Redis-backed one-time download tickets, and accepts raw `PUT` upload bodies only after metadata validation. `ExactSizeReader` rejects short or trailing bodies without buffering; an upload lease is acquired before the body is read and released on every exit path. The capability registry is separate from `StorageProvider`: deletion dispatches only to `ManagerDeleter`, checks the item-specific capability before provider resolution, rejects sealed root locators, and records only provider, item kind, and recursive mode in audits. The profile capability endpoint is the source of truth; Immich supports asset deletion by sealed native ID, and Local is unavailable on Windows.

---

## 1. Entrypoints

### `cmd/api` — API Gateway

Responsibilities (started in `main()`):

- Initializes PostgreSQL (`db.InitDB`) and Redis (`queue.NewQueue`).
- **Refuses to start** unless `ENCRYPTION_SECRET_KEY` and `JWT_SECRET_KEY` are set, are different, and
  the JWT key is ≥ 32 bytes.
- Supports initial administrator creation via Web UI when no users exist (`POST /api/auth/setup-admin`, see
  [Security](./07-security.md#11-admin-setup-wizard)).
- Registers all HTTP routes on `http.NewServeMux()` (Go 1.22 patterns, e.g. `POST /api/migration/start`,
  `GET /api/migration/{id}`, `POST /api/backup`, `GET /api/backup/{id}`).
- Wraps the mux with `securityHeadersMiddleware(corsMiddleware(mux))`.
- Applies Redis-backed rate limits with atomic `INCR` plus `PEXPIRE`; there is no process-local
  rate-limit eviction goroutine.
- Starts background goroutines:
  - `oauthRotationDaemon` (started via `server.backgroundDaemons()`) — proactive OAuth2 token rotation.
  - `sched.Run(ctx)` — the Core Scheduler Engine.
- Graceful shutdown on `SIGINT`/`SIGTERM` (5-second window).

- `migrationGarbageCollector` deletes terminal migrations and their cascaded task histories after 30 days; it runs hourly and stops with the API context.

Key server struct fields: `db`, `queue`, `indexer`, `encryptionKey`, `jwtSecret`, `rateLimiter`,
`streams` (shared per-user SSE stream pool), `oauthRotations` (shared OAuth rotation cache handed to the
profile-access component and the rotation daemon), `trustedProxy`.

### `cmd/worker` — Migration, Sync, Backup & Restore Engine

Responsibilities:

- Initializes the same DB and Redis connections.
- Builds a `processor.Processor`, backup and restore coordinators, and the runtime-owned maintenance,
  notification, verification, and control modules, then hands them to the runtime module (`cmd/worker/runtime.go`, `runWorker`).
- The runtime runs `proc.Start(ctx)` (transfer workers and periodic throttler pruning) together with every
  background loop (coordinators, maintenance schedulers, notifier, checksum verifier, and control-channel
  subscribers) under one shared context.
- On `SIGINT`/`SIGTERM`, cancels the shared context. `runWorker` waits for the processor drain and every
  loop to stop, then releases the worker lease; a loop that stops early is a terminal failure (exit 1).
- Worker ID format: `worker-<hostname>-<pid>`.

---

## 2. Package Overview

| Package | Purpose |
| :------ | :------ |
| `internal/auth` | JWT generation/validation (`auth.go`), TOTP helpers, HTTP middleware (`middleware.go`). |
| `internal/backup` | Backup coordinator, run execution, snapshot publishing, retention management, repository verification. |
| `internal/backuprepo` | Repository formats v1 (plaintext) and v2 (encrypted): repository marker, pack reader/writer, block encryption, repository key pairs, data keys, and the limit on simultaneous key derivations. |
| `internal/claim` | Renews a worker's claim on a work item and ends the work when the claim is lost or could soon expire. |
| `internal/config` | Shared process configuration defaults and environment-resolution helpers. |
| `internal/crypto` | AES-256-GCM `Encrypt`/`Decrypt` with SHA-256 key derivation. |
| `internal/db` | PostgreSQL access layer, `InitDB` schema migration, audit log, users, migrations, tasks, schedules, backup jobs/runs/snapshots/blocks/packs, restore previews/jobs/runs, SMTP, indexing errors, admin queries. |
| `internal/dbtest` | Gives each PostgreSQL test its own database. |
| `internal/email` | SMTP config + `SendMail`, localized HTML delivery rendering. |
| `internal/httpresp` | Shared JSON response envelope and machine-readable API error helpers. |
| `internal/i18n` | Backend view of the frontend delivery-translation catalog. |
| `internal/indexer` | BFS indexing of source paths/calendars/contacts → `PENDING` tasks. |
| `internal/jobrules` | Rules and defaults for creating and editing migration, sync, and backup jobs, without HTTP or database calls. Returns typed errors whose values are the API error codes. |
| `internal/megasecret` | Encryption and lifecycle helpers for reusable MEGA session material. |
| `internal/notify` | Validation and delivery for email, Gotify, ntfy, Telegram, and Discord notification channels. |
| `internal/oauth` | OAuth2 token refresh for Dropbox/Google/OneDrive/HiDrive/Box; `Configure`/`NewDBLoader` installs a DB-backed credential loader with a 30s ciphertext cache; secrets are decrypted only at token-request time. |
| `internal/observability` | Structured JSON logging, request IDs, and privacy-preserving redaction. |
| `internal/processor` | Transfer execution loop, conflict resolution, inline hash verification, throttling, and cancellation/bandwidth controls. |
| `internal/providerconn` | Turns stored connection credentials into a storage provider: decryption, optional OAuth refresh, MEGA session decoding. |
| `internal/queue` | PostgreSQL dequeue (through `db.TaskStore.DequeueTask`), Redis locks, Pub/Sub for cancel/bandwidth, liveness tracking. |
| `internal/restore` | Two-phase restore coordinator (read-only conflict preview + execute restore runs). |
| `internal/sanitize` | Filename sanitization + case-collision detection/resolution for target providers. |
| `internal/scheduler` | Core scheduler daemon (cron, overlap protection, multi-instance lock). |
| `internal/storage` | `StorageProvider` interface, provider implementations, `NewProvider` factory, SSRF egress guards. |
| `internal/sync` | API-owned, generation-fenced sync-pass coordinator: scans both sides, computes deltas, enqueues tasks, waits for workers, and commits `sync_state`. |
| `internal/targetpath` | Decides where an item ends up at the target for migration, sync, and restore: name rules, reserved paths, case collisions, path reservations, and conflict strategy. |
| `internal/throttle` | Per-migration bandwidth `MigrationThrottler` and throttled readers. |
| `internal/totp2fa` | TOTP secret generation, code verification. |
| `internal/transfer` | Moves one file from a source to a target for migration, sync, and restore: upload choice, staging, promotion, timeout, size verification. |
| `internal/version` | Release version and the HTTP `User-Agent` of outgoing requests. |

---

## 3. Database Layer (`internal/db`)

`InitDB(connStr)` opens the connection with up to 10 startup retries and runs **inline schema
migrations** so the schema self-heals on first boot:

- `CREATE TABLE IF NOT EXISTS` for `users`, `migrations`, `tasks`, `refresh_tokens`, `settings`, `schedules`, `audit_log`,
  `instance_smtp_settings`, `instance_oauth_providers`, `notification_channels`, `notification_events`,
  `notification_deliveries`, `password_reset_tokens`, `email_change_tokens`, `indexing_errors`, `migration_path_reservations`,
  `connection_profiles`, `sync_jobs`, `sync_state`, `backup_jobs`, `backup_runs`, `backup_snapshots`,
  `backup_packs`, `backup_data_keys`, `backup_blocks`, `backup_snapshot_items`, `backup_snapshot_item_blocks`,
  `backup_maintenance`, `backup_verify_targets`, `restore_previews`, `restore_jobs`, `restore_runs`,
  `restore_items`, `restore_path_reservations`, `restore_item_blocks`, `restore_pack_pins`, `oauth_token_rotations`.
- `ALTER TABLE … ADD COLUMN IF NOT EXISTS` for every new column added over time (e.g.
  `user_id`, `source_provider`/`target_provider`, `resource_type`, `threads`, OAuth token columns,
  `selected_paths`/`selected_calendars`/`selected_contacts`, `bandwidth_limit_mbps`, TOTP columns,
  `sync_job_id` on `tasks`, audit columns, etc.).
- Useful indexes include `idx_migrations_user_id`, `idx_tasks_migration_status`,
  `idx_tasks_sync_gen_status`, `idx_tasks_retry` (partial), `idx_schedules_next_run` (partial),
  `idx_conn_profiles_user`, `idx_sync_jobs_user_id`, `idx_sync_state_job`,
  `idx_backup_jobs_user_created`, `idx_backup_runs_job_created`,
  `idx_backup_snapshots_job_created`, `idx_backup_blocks_job_pack`,
  `idx_restore_previews_owner`, and `idx_audit_log_*`.
- Connection pool size is an explicit `InitDB(connStr, maxConns)` argument: the worker passes `db.MaxConnsForThreads(MAX_THREADS)` (`2×`, min 50); the API passes `db.DefaultMaxConns` (50).
- **Default-credential rejection:** if the DB host is publicly reachable and the DSN still contains
  `postgres:postgres@`, startup fails (local/private hosts are exempted).

All feature persistence outside `internal/db` goes through feature stores (`NewProfileStore`, `NewMigrationStore`, `NewTaskStore`, `NewSyncStore`, `NewScheduleStore`, `NewUserStore`, `NewSettingsStore`, `NewAuthTokenStore`, `NewAuditStore`, `NewNotificationStore`, `NewOAuthProviderStore`, `NewOAuthRotationStore`, `NewBackupStore`/`NewBackupAPIStore`, `NewRestoreStore`/`NewRestoreAPIStore` — issue #83). Package-level functions in `internal/db` remain unexported implementation details; multi-statement API operations (such as `AuthTokenStore.RotateRefreshToken`, backup create/pause/resume, and restore preview consumption) run as single store methods with their transactions inside `internal/db`. API handlers receive stores through their module dependencies, and scheduler, indexer, processor, queue, sync, and worker tests can swap in fake stores.

### `StringArray` & JSONB

`db.StringArray` (`[]string`) implements `sql.Scanner`/`driver.Valuer` for seamless JSONB ↔ Go slice
conversion (used for `selected_paths`, `selected_calendars`, `selected_contacts`,
`totp_backup_codes`).

---

## 4. Queue (`internal/queue`)

The queue is **PostgreSQL-native**. Each `db.TaskStore.DequeueTask` call uses one transaction to:

1. Mark a pending sync upload as `SKIPPED` when its required `conflict_copy` rename prerequisite
   has already failed, been cancelled, or been skipped.
2. Select one eligible pending migration or sync task with `FOR UPDATE SKIP LOCKED`. Migration tasks
   are candidates in `RUNNING` or `INDEXING`; sync tasks are candidates only in `RUNNING` and only for
   the current `run_generation`. A dependent rename upload is excluded until its exact prerequisite
   completed.
3. Lock the selected task's parent migration or sync job with `FOR UPDATE`, then re-check the parent
   status and its running-task capacity. Sync claims also re-check the selected task's generation.
4. Atomically set the claimed task to `RUNNING`, persist `worker_hash`, and increment `claim_epoch`.

Migration tasks are eligible while their migration is `RUNNING` or `INDEXING`.
Sync tasks are eligible only while their sync job is `RUNNING`: `INDEXING` is
reserved for listing both sides, draining and removing leftover tasks from the
previous pass, and building the new delta. Workers are notified after the sync
job transitions to `RUNNING`, so they can claim the freshly created tasks
only then. Each claimed sync pass increments `sync_jobs.run_generation`; every
task persists that value as `pass_generation`, and worker task/status/progress
updates require the matching generation. The coordinator keeps its PostgreSQL
advisory pass lock while its generation's running workers drain cancellation,
with a bounded 30-second grace period. Engine
lifecycle updates and the running-only progress reconciler compare that token,
so a stale coordinator/reconciliation read cannot finalize a successor pass without
waiting for a fallback poll. The coordinator commits final task statistics, the
reconciled `sync_state` baseline, and the transition back to `IDLE` in one
PostgreSQL transaction; a baseline-write failure rolls back the success result
and the pass is marked failed for a recoverable retry.

This guarantees at-least-once delivery and per-job thread caps.

After inserting pending tasks, `NotifyTaskAvailable` sends PostgreSQL `NOTIFY task_available`. Idle
worker threads keep a dedicated `LISTEN` connection and wake immediately when notified. The listener is
only a latency optimization: workers continue to poll every five seconds with a healthy listener and
every two seconds if `LISTEN` cannot be established.

Redis is used for:

- `RegisterActiveWorker` / `GetAbandonedWorkerQueues` — liveness heartbeats (TTL 120s).
- `TryClaimWorkerRecoveryLock` — distributed recovery lock (`worker:recovery-lock:{id}`, `SET NX`).
- `TryClaimScheduleLock` — schedule trigger lock (`schedule:lock:{id}`, `SET NX`, 2-min TTL).
- `TryClaimOrphanedSyncRecoveryLock` — orphaned sync-job recovery lock (`sync:orphaned-recovery-lock`, `SET NX`).
- `TryClaimOAuthLock` — per-job/role OAuth refresh lock (`oauth:lock:{type}:{id}:{role}`, `SET NX`).
- `PublishCancelEvent` / `SubscribeToCancelEvents` — cancel Pub/Sub with auto-reconnect backoff.
- `PublishBandwidthChange` / `SubscribeToBandwidthChanges` — migration and sync-job bandwidth Pub/Sub with auto-reconnect.
- The API's distributed rate limiter, using atomic Redis counters with key TTLs.
- File-manager one-time download tickets and per-user upload/download stream leases.

`NewQueue(redisURL, redisPassword)` receives the startup-loaded `REDIS_PASSWORD` explicitly and **rejects empty or known-default passwords** (`redis_secret`, `dev_redis_secure_pass_999`).

---

## 5. Processor (`internal/processor`) & Worker Runtime Loops (`cmd/worker`)

Before any loop starts, the worker runtime runs `workerMaintenance.RecoverStartupTasks(ctx)` (`cmd/worker/maintenance.go`) to requeue tasks this
worker left behind before a restart.

`Processor` owns transfer execution (`Start(ctx)`), stream cancellation (`CancelMigration`, `CancelSyncJob`), and live bandwidth limiting (`SetBandwidthLimit`) plus throttler cleanup. The surrounding background loops live in `cmd/worker/` and are supervised by `cmd/worker/runtime.go` alongside the processor: `worker_liveness`, `abandoned_worker_cleanup`, `retry_scheduler`, `connection_recovery`, `orphaned_task_recovery`, `progress_reconciler` (`cmd/worker/maintenance.go`), `notifier` (`cmd/worker/notifications.go`), `checksum_verifier` (`cmd/worker/verification.go`), and the cancel/sync-cancel/bandwidth Redis subscribers (`cmd/worker/control.go`).

1. Schedulers:
   On recovered sync connectivity, the worker atomically moves the job from
   `PAUSED_CONNECTION_LOSS` to `IDLE` and sets its active schedule's `next_run_at` to `NOW()`;
   it never starts a sync-pass coordinator itself. Connection recovery runs every 60 seconds and probes
   at most 10 paused migrations and 10 paused sync jobs per tick. Independent round-robin cursors
   distribute probes across each population, and any failed decrypt, provider creation, or connection
   check enters increasing recovery backoff.
2. Subscribers handle cancel & bandwidth events (cancel invokes `activeTaskInfo.cancel()`; bandwidth updates
   the per-migration or per-sync-job throttler).

`Processor.Start(ctx)` blocks until `ctx` is cancelled and in-flight tasks finish:

1. Starts the throttler cleanup loop and the `LISTEN task_available` watcher (both awaited on exit).
2. Spawns `maxThreads` worker goroutines (default 16, range 1–256, set by `MAX_THREADS` and validated at startup) that loop over
   `DequeueTask` and execute claimed migration/sync tasks.

### Transfer loop (`processTask`)

For each task:

1. Load migration + throttler (per migration, kept alive for the migration lifetime).
2. Guard against paused / terminal / cancelled / non-running states (requeue or skip accordingly).
3. Decrypt credentials **at the last moment**; refresh OAuth token inline if expired/near expiry.
4. Build source & target `StorageProvider` clients.
5. **Conflict resolution** (files): `SKIP` (with size-match short-circuit), `OVERWRITE` (upload to `.tmp`
   then atomic rename), `RENAME` (up to 100 suffix attempts). Calendars/contacts are always overwritten
   (dynamic data; a `SKIP` would silently leave stale entries). Filename **sanitization** and
   **case-collision** resolution run before conflict resolution for case-insensitive targets.
6. **Stream download → upload** through a RAM buffer (zero disk retention). Files > 50 MB use chunked
   upload. Bandwidth throttling wraps the stream.
7. **Hash & integrity verification** (see below).
8. Apply metadata (modification time, description) if the target supports `MetadataApplier`.
9. Update task → `COMPLETED` and increment migration progress.

### Integrity verification

- A `io.TeeReader` computes provider-specific hashes while streaming (`SHA1` default; `MD5`, `SHA256`,
  `DROPBOX`, or `QUICKXOR` per provider). For a target using a different native algorithm, its streaming
  hash is retained: `storage.NewHiDriveHasher` computes HiDrive's hierarchical `HIDRIVE` `chash`, and
  `storage.NewQuickXorHasher` computes OneDrive's `QUICKXOR`; the verifier compares either to the
  target's server-side hash.
  The target hash is queried after upload (retried 3× against transient
  Nextcloud errors).
- When hashes can't be compared (algorithm mismatch, WebDAV, missing target hash), the verifier falls back to
  **size comparison** (`storage.VerifyTargetSizeByResourceID`); transient size-query failures leave the task unverified for retry, while a missing target or size mismatch marks the task `FAILED` for re-copy.
- The worker verifies `VERIFYING` sync passes and refreshes an expiring OAuth target token before
  constructing its target provider. The sync engine is the sole owner of final run statistics,
  `sync_state`, and the transition back to `IDLE`; after its two-minute verification deadline it
  moves the job out of `VERIFYING`, which cancels the worker verifier across processes. Verifier
  task writes are conditional on that persisted status, so an in-flight provider call cannot mutate
  tasks after the engine has aborted the verification pass.
- Migration checksum verification is single-writer across worker processes. A PostgreSQL lease and
  monotonically increasing verification generation claim each `VERIFYING` migration; every task write
  requires the active generation, an unexpired lease, and an unverified `COMPLETED` task. A stale
  verifier therefore cannot overwrite a re-copy or mutate a cancelled migration, and only the lease
  holder may reconcile/finalize the pass.

### Failure handling

`taskFailures` in `task_failure.go` decides for migration and sync tasks whether to retry, refresh the OAuth
token, pause the job, or fail, and counts consecutive connection losses. `handleTaskFailure` and
`handleSyncTaskFailure` apply the decision to their own job states.

- **Shutdown** (`context.Canceled`) → requeue `PENDING`.
- **Outage of our own database** → retry with backoff. The attempt does not count unless the task met more
  than five outages in a row. The job is not paused, and healthy pooled provider connections are kept. Store errors are marked with `markDatabaseError` where the
  processor calls its stores, because a lost connection looks the same for PostgreSQL and a provider. Other
  database errors use the transient schedule below.
- **Connection loss** (network errors of a provider) → retry with backoff. After three consecutive losses of the job or
  the task, the job is set to `PAUSED_CONNECTION_LOSS` and the task to `PENDING`. A completed task resets
  the counters.
- **Auth error** (`storage.ErrAuth` or known Google strings) → the token of the rejected OAuth side is
  refreshed and the task retried. Without an OAuth side or if the refresh fails, job and task are `FAILED`
  and the open tasks cancelled; a migration also gets an audit log entry.
- **Permanent errors** (Google export limits, not-found, etc.) → `FAILED` immediately (no retry).
- **Transient** → exponential backoff `10, 30, 90`s, max 3 attempts; `FAILED` after exhaustion.

The worker notifier (`cmd/worker/notifications.go`) drains durable per-channel notification deliveries (email, Gotify, ntfy, Telegram, Discord), retries each channel independently, and cleans expired reset/email-change tokens (while `Processor` prunes terminal throttlers on its own loop). When an instance mailer exists, completion email is enabled by default unless a user has explicitly saved an email preference (including an opt-out). Email deliveries do not snapshot SMTP credentials: the worker loads the current instance mailer immediately before sending. The legacy `email_sent` column remains for compatibility; it no longer drives delivery. It selects the recipient's persisted `users.language` value for every channel.

### Restore and repository verification

Restore previews are worker-owned, read-only target-tree enumerations. They persist only aggregate
conflict statistics and at most 100 sanitized examples, expire after 30 minutes, and are consumed once.
Preview and run choose target paths with the same `targetpath.Resolve` rules. The preview answers them from one
listing of the target and keeps path reservations in memory. When two items get the same target name, the
first one in the order of the preview keeps it, and the second one counts as an expected rename, whatever the
conflict strategy is. Both decide this with `planPaths` before they look at the target. The run stores the result
in `restore_items` and `restore_path_reservations` while it is planned, so the number of threads does not matter.
Workers only rename because of files that already exist at the target; the contents of a renamed folder move
along and keep their planned names. Everything below a skipped folder
counts as an expected skip, but only the folder gets an example. Unavailable files count only as unavailable.
A preview may use an owned profile or a direct target connection; every direct password/access token,
refresh token, and MEGA session is encrypted immediately. Consumption copies those secrets into the
active `restore_runs` row only. Terminalization clears them atomically with pack-pin release and the
restore notification event. For an encrypted backup, `restore.StartRun` opens the private key with the
passphrase and stores only the data keys that the selected files need with the run, encrypted with
`ENCRYPTION_SECRET_KEY`. They are cleared with those secrets. A wrong passphrase leaves the preview ready,
and key errors (`RESTORE_KEY_UNAVAILABLE`) never mark packs or snapshots as damaged. Retry previews explicitly identify a terminal restore job and must reproduce
the server-computed configuration fingerprint.

Restore item claims carry a worker ID, epoch, and deadline. Item status/path/progress writes fence on
that epoch, stale claims are reclaimed, and path reservations serialize target names across
workers. They ignore case on providers that do (`targetpath.ReservationKey`, also used by the preview). On
WebDAV, SFTP, FTP and local storage only the server knows, so if the selection contains names that differ only in
case, the preview looks up existing entries of the target in another case (`previewKeepsCase`). It writes nothing.
The names are kept only if every existing folder that receives items keeps them apart; if one ignores case or a
needed answer is unclear, the second name is renamed. A link counts as unclear, because
the preview does not look into it. The answer, `target_case_sensitive`, goes from the preview to
the run. In an empty target folder the preview can only go by the name of the folder itself. Planning therefore
checks the target folder again, there with a temporary `.clumoove-case-check-*` file, and falls back to renaming if
it cannot confirm the answer. The run can then rename more than the preview announced, but never less. If the worker shuts down
meanwhile, the run stays in `PLANNING` until its lease expires and is then planned again; `coordinator_generation`
keeps a worker that lost the lease from ending it. The worker renews the two-minute claim every 10 seconds. It stops the upload when the claim is
lost or can no longer be renewed in time, and then leaves the target alone, including the staging file; only a
file swap that has already started is finished. Every claim uses its own staging name, and the next claim removes
old staging files and puts back an original that was moved aside. The
renewal also reports a cancelled run: the worker then stops the upload, removes the staging file, and ends the item
as `CANCELLED`. Files above 50 MiB use the chunked upload, as in migration and sync, except on Seafile, which would resume partial data of another snapshot. Repository checks similarly persist a maintenance lease plus a per-pack target epoch,
deadline, and cursor. An expired lease is resumable: copied locator evidence and live pack pins remain
until the check reaches a terminal state.

All workers renew their claims through `internal/claim`: migration and sync tasks, indexing, verification, backup
runs, repository maintenance, restore previews, and restore items. A failed renewal is tolerated, but the work stops
within three quarters of the lease. Its context then ends with `claim.ErrLost`, which tells a lost claim apart from a
shutdown or a cancellation. A worker without a claim writes no outcome, or only one that is fenced off when another
worker has the item. Migration and sync tasks pause the renewal while no bytes move, so that a hung transfer can be
reclaimed. A backup run that lost its claim discards its snapshot draft; if nobody ended the run, recovery fails it
after ten minutes of silence.

If the database is unreachable when a migration or sync task fails, the worker thread waits and tries to record the
outcome for up to five minutes (`processor/task_outcome_retry.go`). The task is thus released within seconds after the
database is back, instead of by orphan recovery after ten minutes. The retries are fenced by the claim epoch. A shutdown
ends them after one last attempt of at most three seconds, and errors that a repetition cannot fix are not retried.

Every repository maintenance task (retention, compaction, deletion, and checks) is claimed with a two-minute
lease that its worker renews every 30 seconds, also while it waits for the repository lock. When a worker dies,
another one takes the task over and resumes from the catalog. The claim generation fences off the previous owner,
which stops as soon as it cannot renew, and the repository lock keeps two workers from changing one repository at
once. These tasks open only the target, so they do not depend on the source credentials. A check is completed only when every pack has a result, so the new owner checks the packs again that
the dead worker had not finished. A check that was being cancelled when its worker died ends as `CANCELLED`. Deactivating a user cancels these
tasks; after reactivation, workers queue an unfinished repository deletion again.

Retention and compaction reserve a pack as `DELETE_PENDING` before they delete its remote object. That step
rechecks that nothing needs the pack and that the worker still holds its claim. Backups only reuse blocks of
`READY` packs, and a later task finishes an interrupted deletion. One gap remains: a provider cannot delete
conditionally. If a worker stalls between this step and its delete request until its claim lapses, and a v1
backup stores the same pack at the same path in the meantime, the late request removes the new object. The next
check reports the pack as missing. v2 packs never return to an earlier path.

Packs that a restore or check of an import on the same instance reads are kept as well, although the import has pack rows
of its own. They are matched by repository ID and checksum. Deleting the whole repository waits for them, too. An import
on another instance is not visible and gets no such protection.

---

## 6. Scheduler (`internal/scheduler`)

See [Architecture §6](./01-architecture.md#6-scheduler-engine-planned--periodic). Key points:

- `Run` ticks every 1 minute (and once on startup to catch overdue schedules).
- `processDueSchedules` claims each schedule via `TryClaimScheduleLock` (multi-instance safety).
- `processSchedule` applies overlap protection (`isJobActive`: `RUNNING`/`INDEXING`/`VERIFYING`/`PAUSED_CONNECTION_LOSS`), triggers the job,
  then advances `next_run_at` (recurring) or deactivates (one-shot / any trigger failure).
- `triggerMigration` verifies `SCHEDULED` state and delegates to the shared `indexer.Start` in a
  goroutine (indexing can take up to 20 min). `triggerSync` atomically claims an `IDLE`/`FAILED`
  job and starts the sync-pass coordinator; it is the exclusive starter, including after worker
  connection recovery. Backup triggers atomically create a queued backup run; credentials and repository
  access remain worker-only.
- `RunOrphanedMigrationIndexingRecovery` repairs API-crash leftovers: stale scheduled migrations are
  made due for a fresh `SCHEDULED` attempt, while stale immediate migrations become visibly `FAILED`.
- **Operations note:** connection recovery is detected by workers every 60 seconds; the API scheduler
  polls due schedules every minute. A recovered sync pass can therefore begin up to roughly one API
  scheduler interval after detection, plus normal claiming/indexing time.

---

## 7. Indexer (`internal/indexer`)

`Indexer.Start(serverCtx, migID)`:

1. Expects the migration to be `INDEXING` already: immediate migrations are created in this status, and the scheduler claims
   scheduled ones first (`ClaimScheduledMigrationForIndexingContext`). It then takes the indexing lease, or stops if it cannot.
2. Loads the migration (including persisted `selected_paths`/`calendars`/`contacts`),
    **decrypts source credentials at the last moment**.
3. Walks each selected path/calendar/contact with `indexFolder` (BFS, visited-map to prevent cycles), using up to four concurrent directory listings while the coordinator serializes task creation and totals.
4. **Resilient indexing:** a single folder/file error is recorded in `indexErrors` and skipped rather
   than aborting the whole migration. Per-folder errors appear in the final report.
5. Persists indexing errors, updates totals, and transitions `INDEXING → RUNNING` (or `COMPLETED` if 0
   files).
6. On any fatal error, `failMigration` marks `FAILED` (with a sanitized, credential-redacted message)
   and writes an audit log entry.

The indexing timeout is configurable via `INDEXING_TIMEOUT_MINUTES` (default 20, range 1–10080 minutes). `config.IndexingTimeout` validates it once at API and worker startup (invalid values stop startup) and it is passed to `indexer.NewIndexer`.
`sanitize.SanitizeError` redacts `user:pass@` from any URL embedded in error strings before persisting.

---

## 8. Storage Providers (`internal/storage`)

See [Storage Providers](./05-storage-providers.md) for the full interface and provider list.
`NewProvider` (factory) whitelists provider types, strips credentials from WebDAV/Nextcloud URLs,
applies SSRF egress validation for `nextcloud`/`opencloud`/`webdav`/`smb`/`sftp`/`ftp`/`immich`/`seafile`, and returns the concrete
implementation. `magentacloud` and `koofr` use fixed endpoints (URL ignored). Koofr selects its primary mount during connection, accepts only an email/username plus application password, is files-only, and uses its MD5 response hash for cryptographic verification.

`ftp` is a files-only FTPS provider. It accepts only explicit FTPS
(`ftp://host:21?tls=explicit`) and implicit FTPS (`ftps://host:990`); cleartext FTP, URL userinfo,
certificate-validation bypasses, and custom CAs are rejected. TLS uses the system trust store with
hostname/SNI validation. Every control and passive data connection uses the SSRF-safe egress dialer;
EPSV is preferred, and PASV may supply only the data port while the validated control host remains the
data-channel destination. FTP has no portable hash API, so integrity verification uses the existing
size-comparison fallback.

---

## 8.1 Backup & Restore Engines (`internal/backup`, `internal/backuprepo`, `internal/restore`)

### Backup Engine (`internal/backup` & `internal/backuprepo`)
- `backup.Coordinator` manages repository setup, run executions, and retention maintenance.
- `backuprepo.FormatForVersion` returns the format for the job's recorded `format_version`. All readers, writers, and checks use it. There is no detection from stored contents and no fallback: an unknown version fails with `BACKUP_REPOSITORY_FORMAT_UNSUPPORTED`.
- Blocks: files are split into blocks of 4 MiB (the last one may be shorter) and hashed with SHA-256. Identical blocks across the runs and files of a job are stored once, by looking up the plaintext hash in `backup_blocks`. This is the same for v1 and v2, because the hashes stay in the catalog.
- After uploading a pack, the run downloads it once and compares every block with the original, decrypting it in v2. It then records the pack. Before the snapshot is published, a random sample of up to 64 MiB of its packs is checked again, by checksum only in v2.
- An interrupted run is marked `FAILED` (`BACKUP_RUN_RECOVERED`), and the next run starts over with a new data key. Blocks from packs that were already recorded are reused.
- Only blocks in `READY` packs are reused. A block whose pack was found damaged, or was deleted while a damaged snapshot still references it, is stored again, and its catalog row moves to the new pack with that pack's block ID and data key. Damaged snapshots stay damaged; the next snapshot is intact. Because v1 pack IDs depend only on the contents, a new v1 pack can also take over the row of an identical pack that was deleted or damaged.
- Compaction copies live blocks in their stored form to a new pack. In v2 they keep their nonce, block ID, and data key, so no key is needed.
- Snapshots: atomic publishing of item catalog (`backup_snapshot_items`) and block mapping (`backup_snapshot_item_blocks`).
- Retention: FIFO snapshot pruning keeping `retention_count` latest snapshots. Reclaims unreferenced blocks and unlinks deleted packs. In v2 it also deletes wrapped data keys that no block, active run, or unfinished restore needs.
- Repository checks: `METADATA` compares existence and size only. `FULL`, and `BUDGETED` within its byte budget, also read packs and compare checksums; in v1 this includes each block hash. v2 checks never decrypt.

#### Pack Format

Each repository consists of a marker, `.clumoove-backup/<repository-id>/format-v1.json`, and immutable packs,
`.clumoove-backup/<repository-id>/packs/<pack-id>.pack`. The pack ID is the SHA-256 of the complete pack in hex, and
a pack is at most 64 MiB including framing. All integers are big-endian.

| Part | Field | v1 (plaintext) | v2 (encrypted) |
| :--- | :---- | :------------- | :------------- |
| Header, 16 bytes | Magic, 8 bytes | `CLMPACK1` | `CLMPACK2` |
| | Format version, 2 bytes | `1` | `2` |
| | Reserved (2 bytes) and header length (4 bytes) | zero | zero |
| Each block | Label | SHA-256 of the block, 32 bytes | Random block ID, 16 bytes |
| | Payload length, 4 bytes | up to 4 MiB | up to 4 MiB + 28 bytes |
| | Payload | plaintext | nonce (12 bytes), ciphertext, tag (16 bytes) |
| Footer, 20 bytes | Magic, 8 bytes | `CLMEND01` | `CLMEND02` |
| | Number of blocks, 4 bytes | | |
| | Offset of the footer, 8 bytes | | |

The label precedes each block, and the footer contains no index. Block offsets are recorded only in the catalog
(`backup_blocks.payload_offset`). A v2 pack contains neither content hashes nor references to data keys.

The marker states the format. It has the same file name in both versions on purpose: v1 workers look for it there and stop
when its content is not theirs. A run creates it if it is missing.

```json
{"repository_id":"<uuid>","format_version":1,"block_size":4194304,"target_pack_size":67108864,"compression":"none"}
{"repository_id":"<uuid>","format_version":2,"block_size":4194304,"target_pack_size":67108864,"compression":"none","encryption":"aes-256-gcm"}
```

#### Backup Keys

Only v2 uses keys. They are implemented in `internal/backuprepo/keys.go`.

| Key | Protection |
| :-- | :--------- |
| Block contents | AES-256-GCM with the run's data key and a random nonce. The associated data is a fixed label, the format version, the block ID, and the repository ID, but not the pack, so that compaction can move blocks. |
| Data key (256 bits, one per run that stores new blocks) | Wrapped with the repository's public key using HPKE (RFC 9180, base mode) with DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, and AES-256-GCM. The HPKE info contains the repository ID and the data key ID. |
| Private key (X25519) | AES-256-GCM with a key derived from the passphrase by Argon2id: 3 passes, 64 MiB, 4 threads, 16-byte random salt. The parameters are stored with each key, so the defaults can be raised later. |

The passphrase is normalized to Unicode NFC first, so that it works across keyboards and systems. Key errors
(`backuprepo.IsKeyError`) are separate from damaged data and never mark packs or snapshots as damaged. At most two key
derivations run at once per API process (`backuprepo.DerivationLimiter`).

#### Catalog Copies

Encrypted repositories also hold copies of their catalog, `.clumoove-backup/<repository-id>/catalog/<sequence>.catalog`
(18 digits), so that another instance can restore without this database. `backuprepo/catalog.go` implements the file
format, `backup/catalog.go` writes and imports copies, and `db/backup_catalog.go` exports and imports the rows.

| Part | Contents |
| :--- | :------- |
| Magic, 8 bytes | `CLMCAT01` |
| Header length (4 bytes) and header (JSON) | Versions, repository ID, sequence, protected private key with its Argon2id parameters, and the key of the copy, wrapped with the public key (HPKE). Readable by the target. The public key is omitted, because it would allow forging a copy; it follows from the private key. |
| SHA-256 of the header, 32 bytes | Tells a damaged header from a wrong passphrase. |
| Chunks of up to 1 MiB | Final flag, length, and AES-256-GCM ciphertext. The associated data covers the header, the position, and the final flag, so chunks cannot be changed, moved, or cut off. |

The plaintext is gzip-compressed JSON, one record per line: job, data keys, packs, blocks, then each snapshot followed by its
items. It covers visible snapshots that are not damaged. The list of blocks of a large file continues in further records
(`more_blocks`), so that no record needs much memory. File backups use catalog copy header version 1 (so copies written
before mail backups stay importable); mail backups use version 2 and include `resource_type: "mails"` on the job record
and the recorded mail fields in each item's `metadata`, so older instances that only accept version 1 refuse them with
`BACKUP_REPOSITORY_FORMAT_UNSUPPORTED`.

The size of a copy is limited to 4 GiB (`BackupCatalogSizeLimit`), counting its text and a fixed amount per row. The same limit
applies to all imports of a user together. If a catalog is larger, the copy leaves out the oldest snapshots, and
`catalog_copy_omitted` says how many.

- `RETENTION`, which follows every completed run and every passphrase change, and the last step of `COMPACTION` store a
  copy: export to a temporary file (ciphertext only), upload, read back, compare. Only then are packs deleted. If
  storing fails, the task is retried and no pack is deleted. A copy that would equal the last one is not stored again.
- If an old copy cannot be deleted, the task still succeeds and the next one tries again. After a passphrase change,
  `catalog_copy_outdated_at` stays set until no copy accepts the old passphrase, and queues a `RETENTION` task daily.
- The previous copy is kept, unless it accepts an old passphrase. Workers need free space for one copy in their temporary directory.
- Jobs without a copy, as after an upgrade, get a `RETENTION` task automatically.
- An import is a job with `imported = TRUE`. It does not depend on the job that writes to the repository, which can be on the
  same instance, even of another user. Each user can import a repository once. An `IMPORT` maintenance task fills its catalog in one transaction, falls back to
  the previous copy if the newest is damaged, and gives up after 20 attempts, also if these crashed the worker. Nothing in a copy is trusted. All other tasks
  except checks and deletion are skipped, and deletion removes only the rows.

### Restore Engine (`internal/restore`)
- `restore.Coordinator` executes two-phase restore operations.
- Preview phase: read-only evaluation of target tree conflicts (matching size/mtime, type collisions, directory merges).
- Restored files go through `transfer.Run`, with the file rebuilt from backup blocks (`restore/source.go`) as the source. The end of that stream confirms the SHA-256 of the file, so a wrong file never replaces one at a target that uses staging.
- If a failed promotion cannot be undone, the original stays next to the target as `<name>.clumoove-restore-backup-<item>`. The worker logs `restore_original_not_put_back` with that suffix, and with the full path at `LOG_LEVEL=DEBUG`. The next attempt puts the file back.
- Execution phase: reads required blocks from packs (via HTTP Range requests or bounded `MAX_RESTORE_PACK_READERS` buffers), decrypts v2 blocks one by one, checks the block and file hashes, recreates file hierarchies, and sets original modification timestamps.

---

## 9. Crypto (`internal/crypto`)

- `deriveKey(secret)` → SHA-256 of the secret → 32-byte AES-256 key (any-length secret accepted; the
  hash is the actual key).
- `EncryptWithDomain(plainText, secretKey, domain)` → random 12-byte nonce + AES-GCM seal with the
  stable persisted-field domain as authenticated additional data (AAD), stored as
  `v1:hex(nonce+cipher)`. The `v1:` prefix leaves room for future key-rotation formats.
- `DecryptBytesWithDomain(cipherText, secretKey, domain)` → reverse and returns the actual GCM
  plaintext buffer for callers to clear. It can read the legacy unversioned `hex(nonce+cipher)` envelope
  (which had no AAD) so existing rows remain usable. Empty strings round-trip to empty.
- Used **only** for credentials, sealed file-manager references, and the temporary keys of running restores and imports
  (never JWT signing). The keys of encrypted backups are handled in `internal/backuprepo`. See
  [Security](./07-security.md#1-key-segregation).

---

## 10. Auth (`internal/auth`)

- `GenerateAccessToken` — 15-minute HS256 JWT (issuer `clumoove-api`), claims: `sub`, `email`, `name`,
  `role`, `2fa_pending`, `must_change_password`.
- `Generate2FATempToken` — 5-minute JWT with `TwoFAPending = true` returned after password check when
  2FA is enabled; must be presented to `/api/auth/totp`.
- `ValidateToken` — parses/validates, rejects non-HMAC signing methods.
- `HashPassword`/`CheckPasswordHash` — bcrypt cost 12.
- `middleware.go` — `AuthMiddleware` (reads claims via `ClaimsKey`), ownership helpers, and
  `AuthMiddlewareAllowMustChange` (allows users with `must_change_password` to reach change-password).

### Additional auth guarantees

JWT validation also requires issuer `clumoove-api` and allows 30 seconds of clock skew. Passwords are limited to bcrypt's 72-byte input maximum at every API creation, reset, and change boundary, and in `HashPassword` for non-HTTP callers.

## 11. Sanitize (`internal/sanitize`)

- `SanitizeFilename` — strips/replaces characters invalid on the target filesystem (returns
  `Changed`/`SanitizedName`/`Reasons`).
- `IsCaseInsensitive(provider)` — whether the target treats `File.txt` and `file.txt` as the same.
- `MayIgnoreCase(provider)` — like `IsCaseInsensitive`, but also true where the file system of the server decides.
- `CheckCaseCollision` / `ResolveCollision` — detect and resolve case collisions on such targets.

---

## 12. Throttle (`internal/throttle`)

The configured limit applies independently and in full to download and upload traffic; `0` is
unlimited in both directions. Throttled readers wait before consuming source bytes and bound each
read to the limiter burst size.

- `MigrationThrottler` — token-bucket style limiter for a migration's bandwidth (`SetLimit` updates live).
- `NewThrottledReader` / `NewUploadThrottledReader` — wrap `io.Reader` to cap bytes/sec; used on both
  download and upload streams (throttling is applied before the `TeeReader` so it limits real network
  I/O).

---

## 13. Email (`internal/email`)

- `SMTPConfig` + `SendMail` — sends mail through the administrator-managed instance SMTP configuration.
- Password-reset, email-change, test, and outbox paths load the singleton configuration from the database and decrypt its password only immediately before sending.
- SMTP requires `tls` or `starttls`, rejects non-public destinations (including CGNAT and benchmarking ranges), and requires TLS 1.2 or later.

User-facing email and notification strings are not defined in Go. They are sourced from `delivery.*` in
`frontend/src/locales/{de,en}/translation.json`; `backend/internal/i18n/translations_gen.go` is generated
from those files and is checked in for API and worker builds. The Docker build stages run
`go generate ./internal/i18n` automatically before compiling.

---

## 14. TOTP 2FA (`internal/totp2fa`)

Generates TOTP secrets/QR data and verifies codes against a `crypto`/base32 secret. Wired into the auth
flow (`/api/auth/2fa/*`). Lockout after 5 failed attempts for 15 minutes is enforced in `db`
(`IncrementTOTPFailed`).

---

## 15. Configuration Contract (hard requirements)

Both API and worker refuse to start when `ENCRYPTION_SECRET_KEY` is empty, the effective Redis password
(from `REDIS_URL` or the `REDIS_PASSWORD` fallback) is empty or a known default, or the database DSN uses
`postgres:postgres@` on a publicly reachable host. The API additionally refuses to start when
`JWT_SECRET_KEY` is empty, equals `ENCRYPTION_SECRET_KEY`, or is shorter than 32 bytes; the worker does not
use a JWT key.

See [Deployment](./08-deployment.md) for the full environment-variable reference.
