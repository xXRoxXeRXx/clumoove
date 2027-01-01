# Database & Multi-Tenancy

## Schema Migrations & Queries
- **Dual-Update Contract**:
  - Every schema change must be added to [db/schema.sql](../db/schema.sql) for clean installs.
  - The same change must also be added as an idempotent `CREATE TABLE IF NOT EXISTS` or `ALTER TABLE … ADD COLUMN IF NOT EXISTS` statement inside `InitDB()` in [backend/internal/db/db.go](../backend/internal/db/db.go) for automatic startup migrations.
  - `TestSchemaSQLAndInitDBCreateTheSameSchema` compares both results in PostgreSQL. A changed type, default or constraint also needs an upgrade step for existing databases, because `IF NOT EXISTS` skips them (see `schema_align.go`).
  - `InitDB()` runs next to active processes: a step must not lock a table that is already up to date, and must change one table per transaction. Use the helpers in `backend/internal/db/schema_steps.go` instead of a bare `ALTER TABLE`, `CREATE INDEX` or `CREATE TRIGGER`.
- **Parameterized SQL**: All database operations must use parameterized placeholders (`$1`, `$2`, …). Never format or concatenate untrusted inputs into SQL strings.

## Domain Stores
- Backup, restore, and sync orchestration persist through `db.BackupStore`, `db.RestoreStore`, and `db.SyncStore` (`NewBackupStore(sqlDB)` etc. in `backend/internal/db/*_store.go`). They delegate to the package-level functions; fencing, ownership, and claim-epoch predicates stay in those functions, never in the store wrappers.
- Add a new orchestration persistence call to the store interface and its delegating method in the same change, so consumers can fake it.
- Backup persistence is split by role: `db.BackupStore` is the worker/scheduler seam above, and `db.BackupAPIStore` (`NewBackupAPIStore(sqlDB)`) is the owner-facing API seam for jobs, runs, snapshots and repository checks. The package-level backup functions in `backups.go` are unexported; multi-statement API operations (create, pause, resume) are single store methods so their transactions live in `db`, never in handlers. Restore is split the same way: `db.RestoreStore` for planning and execution, `db.RestoreAPIStore` (`NewRestoreAPIStore(sqlDB)`) for the owner-facing previews, runs, items and jobs, with the package-level functions in `restore.go` unexported.
- Connection profiles, the migrations table, task rows, sync jobs, schedules, users, instance settings, auth tokens, the audit log, notifications (channels and the delivery outbox), instance OAuth provider credentials and OAuth token rotations are unexported: outside `internal/db` they are reached only through `db.ProfileStore`, `db.MigrationStore`, `db.TaskStore`, `db.SyncStore`, `db.ScheduleStore`, `db.UserStore`, `db.SettingsStore`, `db.AuthTokenStore`, `db.AuditStore`, `db.NotificationStore`, `db.OAuthProviderStore`, `db.OAuthRotationStore`, and for backups and restores the role-split `db.BackupAPIStore` and `db.RestoreAPIStore` (`NewProfileStore(sqlDB)` etc.). Notification outbox events are written inside `db` by the transactions that finalize the job, so `NotificationStore` has no event-creation method. Callers must verify ownership (`VerifyProfileOwnership`, `GetOwnedMigrationContext`, `GetOwnedSyncJobContext`, `VerifyScheduleOwnershipContext`) before mutating by id, and take user ids from the validated JWT claims; token stores take hashes, never raw tokens. Other store calls are keyed by id alone, and claim-fenced calls take the lease or generation the caller captured. Consumers keep a store field next to their `*sql.DB` and tests embed the interface in a fake. Migrate other tables the same way, one feature at a time (issue #83), and never call a migrated feature's queries from outside `db`.
- Scheduler stale-INDEXING recovery goes through `db.MigrationStore` (`RecoverStaleScheduledIndexingMigrations`, `ReactivateMigrationSchedules`, `ListStaleUnscheduledIndexingMigrations`, `FailStaleIndexingMigration`); `Scheduler` holds no `*sql.DB`.
- Worker maintenance (`cmd/worker`: retry and orphaned-task sweeps, progress reconciler, connection-recovery probe) and the checksum verifier poll through `db.TaskStore` (`RequeueDueFailedTasks`, `RequeueOrphanedRunningTasks`), `db.MigrationStore` and `db.SyncStore` (`ListRunning…`, `ListVerifying…`, `ListPausedConnectionLoss…`). Queue dequeue, abandoned-worker recovery and `pg_notify` wake-ups (`internal/queue`) also route through `db.TaskStore` (`DequeueTask`, `RecoverAbandonedTasks`, `ListRunningWorkerHashes`, `NotifyTaskAvailable`), so `workerMaintenance` holds no `*sql.DB`. Sync engine pass polling, task cleanup/draining, final outcome reads and stale-pass recovery (`internal/sync`) route through `db.SyncStore` and `db.TaskStore`, leaving `*sql.DB` on `Engine` only for session advisory locks and OAuth token refresh. Listings skip an unreadable row and return the rows read before a failure together with the error; every caller logs the error and still works through the rows it got, so one bad row never hides the rest or stalls the recovery cursor. The checksum verifier keeps a `*sql.DB` only for the OAuth token refresher until that moves.
- `BackupRepositoryCredentials` is shared by the backup and restore stores.
- Naming note: "repository" in the backup domain means the pack repository, so the persistence modules are called stores.

## Multi-Tenancy & Ownership Enforcement
- **Resource Ownership**:
  - Migration endpoints (`GET /api/migration/{id}`, `DELETE /api/migration/{id}`, `GET /api/migration/{id}/report`, SSE stream) must retrieve the caller's ID via `auth.GetUserIDFromContext(r.Context())` and compare with `migration.UserID`. Return `403 Forbidden` on mismatch.
  - The User ID must always originate from validated JWT claims (`auth.ClaimsKey`).
- **Schedule Anti-Enumeration**:
  - Schedule endpoints (`GET /api/schedule/{id}`, `DELETE /api/schedule/{id}`) verify ownership with `db.ScheduleStore.VerifyScheduleOwnershipContext` (which uses SQL `EXISTS`).
  - If ownership fails or the row does not exist, return `404 Not Found` in both cases. Never return `403 Forbidden` for schedules, preventing cross-tenant existence enumeration.
- **Profile References**: Persist `source_profile_id` and `target_profile_id` foreign keys with `ON DELETE SET NULL`.

## Directory Indexing (BFS)
- **Traversal Algorithm**: Use queue-based Breadth-First Search (BFS) with an in-memory `visited` map to safely traverse nested hierarchies without looping on symlink cycles or circular WebDAV mounts.
- **Deduplication**: Track indexed items with a `resourceType:path` composite key in an `indexedPaths` map to guarantee task uniqueness.
- **Error Resilience**:
  - Individual folder/file read errors are recorded in `indexing_errors` and skipped; a single inaccessible path must never abort the overall migration.
  - Errors are surfaced in the final migration report.
  - `sanitize.SanitizeError` must redact credentials (`user:pass@`) from embedded URLs before persisting to `migrations.error_message` or `indexing_errors`.
