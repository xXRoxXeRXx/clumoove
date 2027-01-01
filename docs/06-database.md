# 06 – Database Schema

Clumoove persists all metadata in **PostgreSQL 15**. There are two sources of truth for the schema:

1. `db/schema.sql` — the canonical DDL, loaded on first `docker compose` up.
2. `backend/internal/db/db.go` `InitDB()` — **inline** `CREATE TABLE IF NOT EXISTS` /
   `ALTER TABLE … ADD COLUMN IF NOT EXISTS` / `CREATE INDEX IF NOT EXISTS` statements that run on every
startup, so the schema self-heals (new columns/tables are added automatically without a manual
migration step).

`InitDB()` also performs idempotent data cleanups needed by schema semantics. For example, it clears
legacy `cron_expression` values from `sync` schedules because sync cadence is stored in the linked
job's `interval_minutes`.

Adding the `ftp` provider requires no schema migration: existing provider, endpoint, username, and
encrypted-password fields persist its FTPS connection details.

Migration and sync job rows have nullable `source_profile_id` and `target_profile_id` foreign keys to `connection_profiles(id)` with `ON DELETE SET NULL` and indexes. They are not backfilled: encrypted credential snapshots remain the execution source of truth after a profile is changed or deleted.

> **Rule:** Any schema change must be added to `db/schema.sql` **and** as an inline statement inside
> `InitDB()` for automatic migration on startup. `TestSchemaSQLAndInitDBCreateTheSameSchema` compares both
> results in PostgreSQL (types, defaults, constraints, indexes, triggers) and fails when they differ.

`InitDB()` also runs while other processes use the database, so a start on an up-to-date schema must not lock
any table. `ALTER TABLE`, `CREATE INDEX` and `CREATE TRIGGER` lock theirs even when `IF NOT EXISTS` finds
nothing to do. Use the helpers in `backend/internal/db/schema_steps.go` (`execIfMissing`, `replaceConstraint`,
`dropConstraints`, …): they check the catalog first and change one table per transaction.
`TestInitDBTakesNoLocksWhenUpToDate` fails for a step that locks a table on every start.

Databases that an older `InitDB()` created alone had shorter `VARCHAR` columns and lacked some checks and
`updated_at` triggers. `alignLegacySchema()` (`backend/internal/db/schema_align.go`) brings them to the state
of `db/schema.sql` on startup.

A shared trigger function `update_updated_at_column()` keeps `updated_at` current on tables that install
the trigger, including `migrations`, `tasks`, `schedules`, `connection_profiles`, SMTP/OAuth settings,
notification deliveries, and the backup/restore tables. `users` deliberately has no such trigger.

---

## 1. Tables

> The tables below are a functional, grouped schema reference rather than a duplicate of every DDL column
> and constraint. `db/schema.sql` remains the exhaustive source of truth; security-sensitive credential
> snapshots and coordination/fencing fields are called out explicitly where they apply.

### `users`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | `gen_random_uuid()` |
| `email` | TEXT UNIQUE NOT NULL | login identity |
| `language` | TEXT NOT NULL DEFAULT `en` | User-facing delivery language (`de` or `en`) for emails and notifications. |
| `password_hash` | TEXT NOT NULL | bcrypt |
| `display_name` | TEXT NOT NULL | |
| `role` | TEXT NOT NULL DEFAULT `USER` | `USER` or `ADMIN` |
| `avatar` | BYTEA | |
| `avatar_mime` | TEXT | |
| `active` | BOOLEAN NOT NULL DEFAULT TRUE | |
| `must_change_password` | BOOLEAN NOT NULL DEFAULT FALSE | |
| `totp_secret_enc` | TEXT | AES-GCM |
| `totp_enabled` | BOOLEAN NOT NULL DEFAULT FALSE | |
| `totp_backup_codes` | JSONB | hashes |
| `totp_failed_attempts` | INTEGER NOT NULL DEFAULT 0 | |
| `totp_locked_until` | TIMESTAMPTZ | |
| `totp_last_used_step` | BIGINT NOT NULL DEFAULT 0 | last accepted TOTP time step (replay protection) |
| `token_version` | BIGINT NOT NULL DEFAULT 0 | raised when credentials change; invalidates issued access tokens |
| `login_failed_attempts` | INTEGER NOT NULL DEFAULT 0 | |
| `login_locked_until` | TIMESTAMPTZ | |
| `last_login_at` | TIMESTAMPTZ | indexed for administrator activity queries |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `refresh_tokens`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `token_hash` | TEXT PK | SHA of refresh token |
| `id` | UUID UNIQUE NOT NULL | Public session identifier; never a token value |
| `user_id` | UUID FK → `users` ON DELETE CASCADE | |
| `user_agent` | TEXT NOT NULL | Device display metadata, capped at 512 bytes when issued |
| `expires_at` | TIMESTAMPTZ NOT NULL | |
| `created_at` | TIMESTAMPTZ | |

### `migrations`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | |
| `user_id` | UUID → `users` ON DELETE CASCADE | owner (multi-tenancy) |
| `source_url` / `target_url` | TEXT | Provider endpoint only; for `ftp`, FTPS-only canonical URL (no userinfo) |
| `source_username` / `target_username` | TEXT | |
| `source_password_encrypted` / `target_password_encrypted` | TEXT | AES-GCM |
| `source_refresh_token_encrypted` / `target_refresh_token_encrypted` | TEXT | OAuth (AES-GCM) |
| `source_token_expires_at` / `target_token_expires_at` | TIMESTAMPTZ | |
| `source_mega_session_id_encrypted` / `source_mega_master_key_encrypted` / `target_mega_session_id_encrypted` / `target_mega_master_key_encrypted` | TEXT | MEGA reusable-session credential snapshots (AES-GCM) |
| `source_profile_id` / `target_profile_id` | UUID FK → `connection_profiles` | nullable, `ON DELETE SET NULL`; snapshots remain authoritative |
| `source_provider` / `target_provider` | TEXT NOT NULL DEFAULT `nextcloud` | whitelisted, including files-only `ftp` |
| `target_dir` | TEXT NOT NULL DEFAULT `/` | |
| `status` | TEXT | `PENDING`, `SCHEDULED`, `INDEXING`, `RUNNING`, `VERIFYING`, `PAUSED`, `PAUSED_CONNECTION_LOSS`, `COMPLETED`, `COMPLETED_WITH_ERRORS`, `FAILED`, `CANCELLED` |
| `conflict_strategy` | TEXT NOT NULL DEFAULT `SKIP`, CHECK | `SKIP`, `OVERWRITE`, `RENAME` |
| `selected_paths` / `selected_calendars` / `selected_contacts` | JSONB | persisted for deferred re-index |
| `picker_session_id` | TEXT | marks transfers of the file manager (`file-manager-transfer:copy` or `:move`), which are left out of the migration list |
| `discovery_complete` | BOOLEAN NOT NULL DEFAULT FALSE | whether indexing has finished; independent of `status`, because a paused migration can be partly indexed |
| `discovery_generation` / `indexing_lease_until` | BIGINT / TIMESTAMPTZ | fences each indexing run |
| `total_files` / `processed_files` / `verified_files` / `skipped_files` / `failed_files` | INTEGER | |
| `total_bytes` / `processed_bytes` / `live_bytes` | BIGINT | |
| `error_message` | TEXT | sanitized, credential-redacted |
| `threads` | INT NOT NULL DEFAULT 8 | 1–16 |
| `bandwidth_limit_mbps` | INT NOT NULL DEFAULT 0 | 0–1000 |
| `email_sent` | BOOLEAN NOT NULL DEFAULT FALSE | legacy completion-email flag; no longer drives delivery |
| `notification_generation` | INT NOT NULL DEFAULT 0 | increments for each retry/reindex run, making terminal notifications pass-scoped |
| `verification_generation` / `verification_lease_until` | INT / TIMESTAMPTZ | fences each post-transfer verification pass |
| `failed_retry_done` | BOOLEAN NOT NULL DEFAULT FALSE | prevents repeated automatic failed-task retry handling |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### Notification outbox

`notification_channels` stores one encrypted, global configuration per user and channel (`email`,
`gotify`, `ntfy`, `telegram`, `discord`). If the instance mailer is configured, email defaults to enabled until a user saves an explicit email preference; a saved disabled row is an opt-out. `notification_events` snapshots a terminal migration or
sync pass; migrations are unique by `(migration_id, run_generation)` and sync runs by
`(sync_job_id, run_at)`. `notification_deliveries` copies the encrypted channel configuration and
tracks `PENDING`, `RUNNING`, `SENT`, or `FAILED`, attempts, retry time, and a non-sensitive error
code. This keeps channel changes from altering already-created events. At delivery time, the worker joins
the event owner and uses `users.language`; message text comes from the generated backend catalog derived
from `delivery.*` locale keys. Migration terminal-state transitions write the final task-derived counters
and their event/delivery rows in one transaction. A worker repair sweep also backfills any terminal
migration whose current notification generation has no event, protecting historical or interrupted data.

### `tasks`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | |
| `migration_id` | UUID → `migrations` ON DELETE CASCADE | Nullable (either `migration_id` OR `sync_job_id` set via `chk_task_job_type`) |
| `sync_job_id` | UUID → `sync_jobs` ON DELETE CASCADE | Nullable |
| `file_path` | TEXT | |
| `file_size` | BIGINT | |
| `source_hash` / `worker_hash` / `target_hash` | TEXT | `algo:hash` or `SIZE:n` or `DYNAMIC` |
| `claim_epoch` / `pass_generation` | BIGINT / INT | fencing token and sync-pass association |
| `prerequisite_task_id` | UUID → `tasks` | sync task that must complete first, such as the rename of a conflict copy |
| `resolved_target_path` | TEXT | target path chosen for the file, reused by retries |
| `status` | TEXT | `PENDING`, `RUNNING`, `COMPLETED`, `FAILED`, `SKIPPED`, `CANCELLED` |
| `resource_type` | TEXT NOT NULL DEFAULT `files` | `files`, `calendars`, `contacts` |
| `metadata` | JSONB | modification time, description, … |
| `error_message` | TEXT | |
| `attempts` | INT | |
| `checksum_verified` | BOOLEAN NOT NULL DEFAULT FALSE | set after the final verification pass |
| `next_retry_at` | TIMESTAMPTZ | backoff scheduling |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `connection_profiles`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | `gen_random_uuid()` |
| `user_id` | UUID → `users` ON DELETE CASCADE | owner (UNIQUE with `name`) |
| `name` | TEXT NOT NULL | profile name |
| `provider` | TEXT NOT NULL | whitelisted provider |
| `url` / `username` | TEXT | URL carries the endpoint only; `ftp` stores an FTPS-only canonical URL without userinfo |
| `password_encrypted` / `refresh_token_encrypted` | TEXT | AES-GCM |
| `token_expires_at` | TIMESTAMPTZ | |
| `oauth_user` | TEXT | |
| `oauth_scopes` | TEXT NOT NULL DEFAULT `''` | granted OAuth scopes, such as the optional Outlook calendar and contact access |
| `mega_session_id_encrypted` / `mega_master_key_encrypted` | TEXT | reusable MEGA session material (AES-GCM) |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `sync_jobs`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | `gen_random_uuid()` |
| `user_id` | UUID → `users` ON DELETE CASCADE | owner |
| `source_profile_id` / `target_profile_id` | UUID FK → `connection_profiles` | nullable, `ON DELETE SET NULL`; snapshots remain authoritative |
| `source_url` / `target_url` | TEXT | Provider endpoint only; for `ftp`, FTPS-only canonical URL (no userinfo) |
| `source_username` / `target_username` | TEXT | |
| `source_password_encrypted` / `target_password_encrypted` | TEXT | AES-GCM |
| `source_refresh_token_encrypted` / `target_refresh_token_encrypted` | TEXT | OAuth (AES-GCM) |
| `source_token_expires_at` / `target_token_expires_at` | TIMESTAMPTZ | |
| `source_mega_session_id_encrypted` / `source_mega_master_key_encrypted` / `target_mega_session_id_encrypted` / `target_mega_master_key_encrypted` | TEXT | MEGA reusable-session credential snapshots (AES-GCM) |
| `source_provider` / `target_provider` | TEXT NOT NULL DEFAULT `nextcloud` | whitelisted, including files-only `ftp` |
| `direction` | TEXT NOT NULL DEFAULT `one_way` | `one_way`, `two_way` |
| `conflict_strategy` | TEXT NOT NULL DEFAULT `OVERWRITE` | `OVERWRITE`, `SKIP`, `RENAME` |
| `delete_propagation` | BOOLEAN NOT NULL DEFAULT FALSE | |
| `interval_minutes` | INT NOT NULL DEFAULT 15 | |
| `threads` | INT NOT NULL DEFAULT 8 | |
| `bandwidth_limit_mbps` | INT NOT NULL DEFAULT 0 | 0–1000; 0 is unlimited |
| `status` | TEXT NOT NULL DEFAULT `IDLE` | `IDLE`, `INDEXING`, `RUNNING`, `VERIFYING`, `PAUSED`, `PAUSED_CONNECTION_LOSS`, `COMPLETED`, `FAILED` |
| `run_generation` | INTEGER NOT NULL DEFAULT `0` | incremented for each claimed sync pass; guards lifecycle CAS updates and matches task `pass_generation` |
| `verification_generation` / `verification_lease_until` | INTEGER / TIMESTAMPTZ | fences each verification pass |
| `target_dir` | TEXT NOT NULL DEFAULT `/` | |
| `selected_paths` | JSONB | |
| `last_run_at` | TIMESTAMPTZ | |
| `last_run_status` / `error_message` | TEXT | |
| `total_files` / `processed_files` / `verified_files` / `changed_files` / `deleted_files` / `failed_files` | INT | counters |
| `total_bytes` / `processed_bytes` / `live_bytes` | BIGINT | counters |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `sync_state`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | `gen_random_uuid()` |
| `sync_job_id` | UUID → `sync_jobs` ON DELETE CASCADE | UNIQUE with `(side, rel_path)` |
| `side` | TEXT NOT NULL | `source`, `target` |
| `rel_path` | TEXT NOT NULL | source path; entries of both sides are matched by it |
| `size` | BIGINT NOT NULL DEFAULT 0 | |
| `mtime` | TIMESTAMPTZ | |
| `source_hash` / `target_hash` / `etag` | TEXT | |
| `target_path` | TEXT | path below the target directory of a `target` entry whose name differs there because a provider does not allow the original; `NULL` when equal to `rel_path` |

### `backup_jobs`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | `gen_random_uuid()` |
| `user_id` | UUID FK → `users` ON DELETE CASCADE | owner |
| `lock_id` | BIGSERIAL UNIQUE NOT NULL | PostgreSQL advisory-lock key |
| `source_profile_id` / `target_profile_id` | UUID FK → `connection_profiles` | nullable `ON DELETE SET NULL` references; creation requires two saved, owned profiles |
| source/target endpoint, provider, username, password, OAuth expiry/refresh, and MEGA session/master-key snapshots | TEXT / TIMESTAMPTZ | encrypted execution snapshots retained independently from profile edits/deletion |
| `source_account_id` / `target_account_id` | TEXT | stable ID that the OAuth provider reported for the account, recorded during a run and when credentials are replaced; `NULL` until then and for other providers |
| `selected_paths` | JSONB NOT NULL | array of source paths to back up |
| `target_dir` / `repository_id` / `repository_root` | TEXT / UUID / TEXT | target folder and immutable repository identity/root; `repository_id` is unique among jobs that are not imported, and per user among imports |
| `format_version` | INT NOT NULL DEFAULT 1 | repository format, fixed at creation: `1` unencrypted, `2` encrypted; the only input for choosing the pack and marker format, so an unknown version stops with `BACKUP_REPOSITORY_FORMAT_UNSUPPORTED` |
| `encryption_public_key` | BYTEA | public key of an encrypted (v2) repository; `NULL` for v1 |
| `encrypted_private_key` / `private_key_salt` / `private_key_kdf_time` / `private_key_kdf_memory_kib` / `private_key_kdf_threads` | BYTEA / INT | private key encrypted with an Argon2id key derived from the user's passphrase, with its salt and parameters; all key columns are set for v2 and `NULL` for v1 |
| `catalog_copy_sequence` / `catalog_copied_at` | BIGINT / TIMESTAMPTZ | number and time of the last catalog copy at the target of an encrypted backup; `0` and `NULL` before the first |
| `catalog_copy_hash` / `catalog_copy_omitted` | BYTEA / INT NOT NULL DEFAULT 0 | checksum of the contents of that copy, so that an equal one is not stored again, and the number of snapshots that did not fit into it |
| `catalog_copy_outdated_at` | TIMESTAMPTZ | set by a passphrase change until no copy at the target accepts the old passphrase |
| `imported` | BOOLEAN NOT NULL DEFAULT FALSE | restore-only job imported from a catalog copy; it has no source and schedule, and its target is never changed |
| `import_copies` | JSONB | copies a running import may read, with their keys encrypted with `ENCRYPTION_SECRET_KEY`; `NULL` as soon as the import ends |
| `import_size` | BIGINT NOT NULL DEFAULT 0 | size of the imported catalog, counted towards the limit of 4 GiB per user |
| `cron_expression` / `timezone` | TEXT NOT NULL | required five-field cron and IANA timezone |
| `retention_count` | INT NOT NULL DEFAULT 30 | DDL constraint is at least 1; API constrains user input to 1–365 |
| `threads` | INT NOT NULL DEFAULT 8 | CHECK `1..16` |
| `status` | TEXT NOT NULL DEFAULT `IDLE` | `IDLE`, `QUEUED`, `SCANNING`, `RUNNING`, `VERIFYING`, `PAUSED`, `FAILED`, `DELETING`, and for imported jobs `IMPORTING`, `IMPORTED`, `IMPORT_FAILED` |
| `run_generation` | INT NOT NULL DEFAULT 0 | fenced run generation |
| `last_run_at` / `last_run_status` / progress counters (including `deduplicated_bytes`) / `error_code` | TIMESTAMPTZ / TEXT / INT / BIGINT | persistent outcome and progress state |
| `deletion_state` | TEXT NOT NULL DEFAULT `ACTIVE` | `ACTIVE`, `REQUESTED`, `DELETING`, `DELETED` |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `backup_runs`, `backup_snapshots`, `backup_packs`, `backup_data_keys`, `backup_blocks`
- `backup_runs`: Execution record for a fenced `generation`, trigger, lifecycle state (`QUEUED`, `SCANNING`, `RUNNING`, `VERIFYING`, `COMPLETED`, `PARTIAL`, `FAILED`, `CANCELLED`), `started_at`/`finished_at`, progress counters (including `deduplicated_bytes`), and `error_code`. `scheduled_local_key` is unique per job, so that a scheduled time is run only once. `format_checked` is set by the claim of a worker that knows repository formats; the trigger `require_backup_runs_format_check` rejects the claim of an encrypted job without it, so that a worker from before encrypted backups cannot write plaintext.
- `backup_snapshots`: Immutable catalog keyed by `backup_run_id`, with `state`, `selected_roots`, `total_files`/`total_dirs`/`total_bytes`, `omitted_unstable_count`/`omitted_error_count`, `integrity_state` (`UNKNOWN`, `VALID`, `DAMAGED`), and the timestamps `expires_at`, `deletion_started_at`, and `deleted_at`. It has no root-manifest-hash column.
- `backup_packs`: Immutable pack metadata (`id`, `remote_rel_path`, `sha256`, `size_bytes`, `state`, `generation`, `last_checked_at`).
- `backup_data_keys`: Data key of an encrypted backup run, unique by `(backup_job_id, id)` because an import keeps the key IDs, stored only wrapped with the repository's public key (`wrapped_key`). Retention and compaction delete a key once no block, unfinished restore, or active run needs it. A key cannot be deleted while a block references it and outlives its run (`backup_run_id` becomes `NULL`).
- `backup_blocks`: Content-addressed blocks using the actual locator columns `sha256`, `backup_pack_id`, `payload_offset`, `payload_length`, and `plaintext_size`. Encrypted blocks also have `pack_block_id` (random ID bound into the ciphertext) and `data_key_id`; `payload_length` allows 4 MiB plus 28 bytes for nonce and tag. `restore_item_blocks` copies both fields without a foreign key.
- `backup_snapshot_items` & `backup_snapshot_item_blocks`: Files and folders of a snapshot (`backup_snapshot_id`, `relative_path`, `is_dir`, `size_bytes`, `mtime`, `metadata`, `file_sha256`, `state`), and the blocks that make up each file (`backup_snapshot_item_id`, `ordinal`, `backup_block_id`).
- `backup_maintenance` & `backup_verify_targets`: Coordination leases and target pack catalogs for retention pruning, compaction, catalog copies, imports (`IMPORT`), repository deletion, and repository verification passes. `coordinator_generation` and `coordinator_lease_until` fence each claim. `kind` is `RETENTION`, `COMPACTION`, `DELETE_REPOSITORY`, `VERIFY`, or `IMPORT`; `cursor` holds the progress to resume from. Checks also use `verify_mode`, `byte_budget`, and the counters `total_packs`, `checked_packs`, `missing_packs`, and `damaged_packs`. `backup_verify_targets` copies the pack locator (`pack_remote_path`, `pack_sha256`, `pack_size_bytes`) and counts `bytes_read`.

### `restore_previews`, `restore_jobs`, `restore_runs`, `restore_items`
- `restore_previews`: Transient (30-minute TTL) read-only conflict analysis calculating expected skips, overwrites, renames, and type collisions; holds its encrypted target credential snapshot, including MEGA material when applicable. `target_case_sensitive` records that the target was checked and can hold names that differ only in case. The results are in `total_directories`, `existing_file_conflicts`, `mergeable_directories`, `type_conflicts`, `unavailable_items`, `expected_skips`, `expected_renames`, `metadata_warnings`, and `conflict_examples`. `retry_restore_job_id` links the preview to the restore that it repeats.
- `restore_jobs`: Immutable non-secret restore configuration history: `target_root`, `target_connection_identity`, `bandwidth_mbps`, and `config_fingerprint`, among others. `source_backup_ref` and `source_snapshot_ref` keep the original IDs after the backup or snapshot is deleted.
- `restore_runs`: Execution runs claiming restore tasks with worker heartbeats, streaming block readers, and an encrypted active target credential snapshot, including MEGA material when applicable. For an encrypted backup, `data_keys_encrypted` (JSONB) holds the data keys that the selected files need, by ID and each encrypted with `ENCRYPTION_SECRET_KEY`; it is cleared together with the credential snapshot when the run ends. `target_case_sensitive` is taken over from the preview; planning can reset it, but never sets it.
- `restore_items`: Queue of files and folders being restored with epoch-fenced worker claims. Each item has its `snapshot_relative_path`, `parent_item_id`, source metadata (`file_sha256`, `source_mtime`, `source_metadata`), and result (`verification_kind`: `HASH_VERIFIED` or `SIZE_VERIFIED`, `outcome_code`).
- `restore_path_reservations`, `restore_item_blocks`, `restore_pack_pins`: Concurrency safeguards preventing case collisions, pin active packs against retention deletion during restore, and hold compact-safe block locators.

### `schedules`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | UUID PK | |
| `user_id` | UUID → `users` ON DELETE CASCADE | |
| `task_type` | TEXT | `migration` / `sync` / `backup` |
| `task_id` | UUID | linked job id |
| `cron_expression` | TEXT | NULL for one-shot and duration-based sync schedules |
| `run_at` | TIMESTAMPTZ | one-shot time |
| `next_run_at` | TIMESTAMPTZ | next due time |
| `is_active` | BOOLEAN NOT NULL DEFAULT TRUE | |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

### `instance_smtp_settings`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | SMALLINT PK | fixed singleton value `1` |
| `smtp_host` / `smtp_username` / `smtp_password_encrypted` / `smtp_from_email` | TEXT | password AES-GCM |
| `smtp_port` | INT NOT NULL DEFAULT 587 | |
| `smtp_from_name` | TEXT NOT NULL DEFAULT `''` | |
| `smtp_encryption` | TEXT NOT NULL DEFAULT `tls` | `tls` / `starttls` |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

This table is a singleton (`id = 1`) managed only through the administrator SMTP endpoints. The password is AES-GCM encrypted; email notification preferences remain per-user `notification_channels` rows and never contain SMTP credentials.

### `instance_oauth_providers`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `provider` | VARCHAR(32) PK | one of `google`, `onedrive`, `dropbox`, `hidrive`, `box` (whitelist enforced in Go, not by a CHECK) |
| `client_id` | TEXT NOT NULL | |
| `client_secret_encrypted` | TEXT NOT NULL | AES-GCM encrypted; never returned to the client |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

Administrator-managed OAuth2 client credentials (no environment variables). `client_secret_encrypted` is held in the process cache only as ciphertext and decrypted at the moment a token request is made. Deleting a row removes the provider from the configured set immediately after the cache is invalidated.

### `oauth_token_rotations`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `user_id` | UUID FK → `users` ON DELETE CASCADE | PK with `provider` and `token_hash` |
| `provider` | TEXT NOT NULL | |
| `token_hash` / `rotated_token_hash` | TEXT NOT NULL | SHA-256 hashes of the replaced refresh token and its successor |
| `rotated_refresh_token_encrypted` | TEXT NOT NULL | the successor, AES-GCM encrypted |
| `created_at` / `updated_at` | TIMESTAMPTZ | |

Some providers invalidate a refresh token once it is used. A request that still has an old token follows these rows to
the latest one, also in another process or after a restart.

### `password_reset_tokens` / `email_change_tokens`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `token_hash` | TEXT PK | For email_change: link sent to the current address |
| `user_id` | UUID FK → `users` ON DELETE CASCADE | |
| (`new_email` for email_change) | TEXT | |
| (`new_token_hash` for email_change) | TEXT UNIQUE | Link sent to the new address |
| (`current_confirmed`, `new_confirmed` for email_change) | BOOLEAN NOT NULL DEFAULT FALSE | The change is applied only when both are true |
| `expires_at` | TIMESTAMPTZ NOT NULL | |
| `used` | BOOLEAN NOT NULL DEFAULT FALSE | |
| `created_at` | TIMESTAMPTZ | |

### `migration_path_reservations`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `migration_id` | UUID → `migrations` ON DELETE CASCADE | PK with `path_hash` |
| `path_hash` | BYTEA (32) | SHA-256 of the target path, lowercased where the target ignores case |
| `task_id` | UUID → `tasks` ON DELETE CASCADE | owner; a task may own several paths |

With `RENAME`, a task reserves its target path before uploading, so no other task of the migration can
choose it, also in another worker process. Reservations are deleted only with their task: failed and
mismatched tasks are retried with their stored `resolved_target_path`. `SKIP` and `OVERWRITE` reserve only
a name chosen after a case collision.

### `indexing_errors`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | BIGSERIAL PK | |
| `migration_id` | UUID → `migrations` ON DELETE CASCADE | |
| `path` | TEXT NOT NULL | |
| `resource_type` | TEXT NOT NULL DEFAULT `files` | |
| `error_message` | TEXT NOT NULL | sanitized |
| `created_at` | TIMESTAMPTZ | |

### `audit_log`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `id` | BIGSERIAL PK | |
| `user_id` | UUID | nullable (failed logins) |
| `action` | TEXT NOT NULL | see `AuditAction` constants |
| `target` | TEXT | migration/user id |
| `ip` | TEXT | sanitized (control chars stripped) |
| `details` | JSONB | |
| `created_at` | TIMESTAMPTZ | |

### `settings`
| Column | Type | Notes |
| :----- | :--- | :---- |
| `key` | TEXT PK | |
| `value` | TEXT NOT NULL | |
| `updated_at` | TIMESTAMPTZ | |

---

## 2. Indexes

| Index | On | Purpose |
| :---- | :-- | :------ |
| `idx_users_last_login_at` | `users(last_login_at)` | administrator activity queries |
| `idx_refresh_tokens_id`, `idx_refresh_tokens_user_expires_at` | `refresh_tokens(id)`; `refresh_tokens(user_id, expires_at DESC)` | public-session uniqueness and a user's active sessions |
| `idx_migrations_status`, `idx_migrations_user_id`, `idx_migrations_source_profile_id`, `idx_migrations_target_profile_id` | `migrations` status, owner, and profile references | lifecycle, ownership, and profile cleanup queries |
| `idx_tasks_migration_id`, `idx_tasks_status`, `idx_tasks_migration_status` | `tasks` migration, status, and `(migration_id, status)` | migration task lookup, dequeue, and progress |
| `idx_tasks_sync_gen_status` | `tasks(sync_job_id, pass_generation, status)` | generation-fenced sync dequeue/progress |
| `idx_tasks_retry` | `tasks(status, next_retry_at) WHERE status='FAILED' AND next_retry_at IS NOT NULL` | retry scanner |
| `idx_tasks_pending`, `idx_tasks_prerequisite_pending` | pending task queue; pending conflict-copy dependency | efficient worker claims and conflict-copy wakeups |
| `idx_oauth_token_rotations_updated_at` | `oauth_token_rotations(updated_at)` | rotations by age |
| `idx_conn_profiles_user` | `connection_profiles(user_id)` | profile ownership lookups |
| `idx_sync_jobs_user_id`, `idx_sync_jobs_status`, `idx_sync_jobs_source_profile_id`, `idx_sync_jobs_target_profile_id` | `sync_jobs` owner, status, and profile references | sync ownership, lifecycle, and profile cleanup queries |
| `idx_sync_state_job` | `sync_state(sync_job_id, side)` | sync delta tracking lookup |
| `idx_backup_jobs_user_created`, `idx_backup_jobs_status` | `backup_jobs(user_id, created_at DESC)`; `backup_jobs(status)` | backup ownership/listing and lifecycle work |
| `idx_backup_runs_scheduled_local_key`, `idx_backup_runs_queued`, `idx_backup_runs_job_created` | `backup_runs` schedule key, queued rows, and job chronology | deduplicated scheduled runs, worker claims, and history |
| `idx_backup_snapshots_job_created`, `idx_backup_snapshots_visible` | `backup_snapshots` chronology and visible-state subset | snapshot listing |
| `idx_backup_packs_job_state`, `idx_backup_packs_delete_pending`, `idx_backup_blocks_job_pack` | pack state, packs awaiting deletion, and block-to-pack locators | repository maintenance and block reads |
| `idx_backup_data_keys_run`, `idx_backup_blocks_data_key`, `idx_restore_item_blocks_data_key` | data keys by run, and encrypted blocks and restore locators by data key | removal of unused data keys |
| `idx_backup_snapshot_items_snapshot`, `idx_backup_snapshot_item_blocks_block` | snapshot item paths and block mappings | catalog browsing and retention safety |
| `idx_backup_maintenance_pending`, `idx_backup_maintenance_job`, `idx_backup_maintenance_active_verify` | maintenance claim queue, job history, and active verification | fenced retention/repository checks |
| `idx_backup_verify_targets_claim` | `backup_verify_targets(backup_maintenance_id, state)` | repository-check worker claims |
| `idx_restore_previews_claim`, `idx_restore_previews_owner` | preview queue and owner chronology | preview execution and access |
| `idx_restore_jobs_owner` | `restore_jobs(user_id, created_at DESC)` | restore history access |
| `idx_restore_runs_active`, `idx_restore_runs_claim` | active-run uniqueness and queued runs | restore overlap protection and worker claims |
| `idx_restore_items_run_status`, `idx_restore_items_retry` | restore task state and retry subset | restore execution/retry |
| `idx_schedules_next_run` | `schedules(next_run_at) WHERE is_active=TRUE` | scheduler due scan |
| `idx_schedules_user_id` | `schedules(user_id)` | |
| `idx_schedules_task` | `schedules(task_type, task_id)` | |
| `idx_migration_path_reservations_task` | `migration_path_reservations(task_id)` | cascade from `tasks` |
| `idx_indexing_errors_migration_id` | `indexing_errors(migration_id)` | report query |
| `idx_audit_log_created`, `idx_audit_log_action`, `idx_audit_log_user_id` | `audit_log(created_at DESC)`, action, and user | admin log filtering |
| `idx_notification_channels_user`, `idx_notification_events_migration_uniq`, `idx_notification_events_sync_uniq`, `idx_notification_events_restore_uniq`, `idx_notification_events_backup_uniq`, `idx_notification_deliveries_pending` | notification ownership, event idempotency, and due deliveries | durable multi-channel notification outbox |

---

## 3. Restore and Repository-Check State

`restore_previews` holds the one-time, expiring configuration and encrypted preview credential snapshot;
`restore_jobs` retains only immutable non-secret configuration and history; `restore_runs` holds the
generation-specific resource limits and active encrypted credential snapshot. `restore_items` is its own
durable queue with `claim_epoch`, `worker_hash`, and `claim_deadline`; it is not part of the migration/sync
`tasks` XOR. Frozen `restore_item_blocks` make compaction-safe pack locators immutable, while
`restore_pack_pins` and `restore_path_reservations` protect active pack objects and target names.

Repository verification uses `backup_maintenance` (`VERIFY`) as a fenced coordinator record and
`backup_verify_targets` as one copied pack catalog per check. A target's live pack foreign key is retained
until the check ends, also by cancellation or user deactivation, so retention, compaction, repository deletion, account cleanup, and restores cannot
delete an object with active restore/check evidence. Every pack becomes `DELETE_PENDING` before its remote object is deleted, and is never reused for
deduplication from then on. Compaction leaves a pack that is still needed in this state; workers
queue `RETENTION` for it once nothing protects it anymore. Confirmed pack damage propagates only to snapshots
referencing that pack, and is not taken back when a later run stores the affected blocks again.

---

## 4. Queue Semantics (in `tasks`)

The dequeue (`db.TaskStore.DequeueTask`) selects `PENDING` migration tasks while their
migration is `RUNNING`/`INDEXING`, and `PENDING` sync tasks only while their
sync job is `RUNNING`. A sync job remains `INDEXING` while it lists both sides,
drains/removes leftover tasks from its prior pass, and creates the new delta;
holding its tasks until `RUNNING` prevents workers from processing stale work.
For either job type, the running task count must be below the job's `threads`
limit. It uses `FOR UPDATE SKIP LOCKED`, so multiple workers (and multiple
API/worker instances) safely share the same PostgreSQL queue without a broker.

---

## 5. Cascade & Cleanup Behavior

- Deleting a `user` cascades to `refresh_tokens`, `migrations` → `tasks`, `schedules`,
  `password_reset_tokens`, `email_change_tokens`, `oauth_token_rotations`, `backup_jobs`, `restore_jobs`.
- Deleting a `migration` cascades to its `tasks`, `migration_path_reservations`, and `indexing_errors`.
- Deleting a `backup_job` cascades to its runs, snapshots, packs, blocks, and wrapped data keys. Before that, a worker deletes the recorded packs at the target.
- Expired `password_reset_tokens` / `email_change_tokens` are cleaned hourly by the completion notifier.

---

## 6. Audit Actions

`db.AuditAction` constants include: `LOGIN_SUCCESS`, `LOGIN_FAILED`, `REGISTRATION`, `USER_CREATED`,
`MIGRATION_CREATED`, `MIGRATION_STARTED`, `MIGRATION_COMPLETED`, `MIGRATION_FAILED`, `MIGRATION_PAUSED`,
`MIGRATION_RESUMED`, `MIGRATION_CANCELLED`, `MIGRATION_DELETED`, `BACKUP_CREATED`,
`BACKUP_DELETED`, `BACKUP_STARTED`, `BACKUP_COMPLETED`, `BACKUP_PARTIAL`, `BACKUP_FAILED`, `BACKUP_SNAPSHOT_DAMAGED`,
`BACKUP_PASSPHRASE_TESTED`, `BACKUP_PASSPHRASE_CHANGED`, `BACKUP_PASSPHRASE_REJECTED` (a wrong passphrase when testing or
changing it, starting a restore, or importing; `details.operation` is `test`, `change`, `restore` or `import`),
`BACKUP_CREDENTIALS_CHANGED` (`details.role` is `source` or `target`), `BACKUP_IMPORT_STARTED`, `BACKUP_IMPORTED`,
`RESTORE_PREVIEW_CREATED`, `RESTORE_STARTED`, `RESTORE_COMPLETED`, `RESTORE_CANCELLED`,
`REPOSITORY_CHECK_CREATED`, `REPOSITORY_CHECK_COMPLETED`, `SETTING_UPDATED`, `USER_SUSPENDED`,
`USER_REACTIVATED`, `USER_DELETED`, `USER_ROLE_CHANGED`, `2FA_ENABLED`, `2FA_DISABLED`,
`2FA_VERIFIED`, `2FA_FAILED`, `PASSWORD_RESET_REQUESTED`, `PASSWORD_RESET_COMPLETED`,
`EMAIL_CHANGE_REQUESTED`, `EMAIL_CHANGED`, and more.
Audit writes are best-effort and never block the primary request.
