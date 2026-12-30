package db

import (
	"database/sql"
	"fmt"
	"log"
)

// alignLegacySchemaSQL gives databases that were created by an older InitDB the
// types, defaults, constraints and triggers of db/schema.sql. Every step that
// locks a table runs only while the difference exists, so a restart does not
// block or deadlock with processes that are already running. For the same reason
// every step changes one table and commits: the locks on two tables are never
// held together. An interrupted upgrade continues with the next start. The
// COMMITs require that this is executed alone and outside of a transaction.
const alignLegacySchemaSQL = `
DO $$
DECLARE item record;
BEGIN
	-- PostgreSQL changes VARCHAR to TEXT without rewriting the table. The default
	-- is set again because it would keep its cast to VARCHAR.
	FOR item IN
		SELECT v.tbl, string_agg(format('ALTER COLUMN %1$I DROP DEFAULT, ALTER COLUMN %1$I TYPE TEXT', v.col)
			|| COALESCE(format(', ALTER COLUMN %I SET DEFAULT %L', v.col, v.def), ''), ', ') AS changes
		FROM (VALUES
			('users', 'email', NULL),
			('users', 'password_hash', NULL),
			('users', 'display_name', NULL),
			('users', 'language', 'en'),
			('users', 'role', 'USER'),
			('users', 'avatar_mime', NULL),
			('instance_smtp_settings', 'smtp_host', NULL),
			('instance_smtp_settings', 'smtp_username', NULL),
			('instance_smtp_settings', 'smtp_from_email', NULL),
			('instance_smtp_settings', 'smtp_from_name', ''),
			('instance_smtp_settings', 'smtp_encryption', 'tls'),
			('refresh_tokens', 'token_hash', NULL),
			('password_reset_tokens', 'token_hash', NULL),
			('email_change_tokens', 'token_hash', NULL),
			('email_change_tokens', 'new_email', NULL),
			('audit_log', 'action', NULL),
			('audit_log', 'target', ''),
			('audit_log', 'ip', ''),
			('migrations', 'source_url', ''),
			('migrations', 'source_username', ''),
			('migrations', 'source_provider', 'nextcloud'),
			('migrations', 'target_url', NULL),
			('migrations', 'target_username', NULL),
			('migrations', 'target_provider', 'nextcloud'),
			('migrations', 'target_dir', '/'),
			('migrations', 'status', 'PENDING'),
			('migrations', 'conflict_strategy', 'SKIP'),
			('schedules', 'task_type', NULL),
			('schedules', 'cron_expression', NULL),
			('connection_profiles', 'name', NULL),
			('connection_profiles', 'provider', NULL),
			('connection_profiles', 'url', ''),
			('connection_profiles', 'username', ''),
			('connection_profiles', 'oauth_user', ''),
			('tasks', 'status', 'PENDING'),
			('tasks', 'worker_hash', NULL),
			('tasks', 'resource_type', 'files'),
			('indexing_errors', 'resource_type', 'files'),
			('settings', 'key', NULL)
		) AS v(tbl, col, def)
		JOIN pg_attribute a ON a.attrelid = v.tbl::regclass AND a.attname = v.col
		WHERE a.atttypid = 'character varying'::regtype
		GROUP BY v.tbl
	LOOP
		EXECUTE format('ALTER TABLE %I %s', item.tbl, item.changes);
		COMMIT;
	END LOOP;

	-- Defaults that only InitDB had. They hid statements that omit the column.
	FOR item IN
		SELECT v.tbl, string_agg(format('ALTER COLUMN %I DROP DEFAULT', v.col), ', ') AS changes
		FROM (VALUES
			('users', 'display_name'),
			('instance_smtp_settings', 'smtp_username'),
			('instance_smtp_settings', 'smtp_password_encrypted'),
			('instance_smtp_settings', 'smtp_from_email'),
			('schedules', 'task_type'),
			('settings', 'value'),
			('tasks', 'file_size')
		) AS v(tbl, col)
		JOIN pg_attribute a ON a.attrelid = v.tbl::regclass AND a.attname = v.col
		WHERE a.atthasdef
		GROUP BY v.tbl
	LOOP
		EXECUTE format('ALTER TABLE %I %s', item.tbl, item.changes);
		COMMIT;
	END LOOP;

	IF EXISTS (
		SELECT 1 FROM pg_attribute WHERE attrelid = 'migrations'::regclass AND NOT attnotnull
			AND attname IN ('source_url', 'source_username', 'source_password_encrypted', 'target_url', 'target_username', 'target_password_encrypted')
	) THEN
		UPDATE migrations SET source_url = COALESCE(source_url, ''), source_username = COALESCE(source_username, ''), source_password_encrypted = COALESCE(source_password_encrypted, ''),
			target_url = COALESCE(target_url, ''), target_username = COALESCE(target_username, ''), target_password_encrypted = COALESCE(target_password_encrypted, '')
		WHERE num_nulls(source_url, source_username, source_password_encrypted, target_url, target_username, target_password_encrypted) > 0;
		ALTER TABLE migrations ALTER COLUMN source_url SET NOT NULL, ALTER COLUMN source_username SET NOT NULL, ALTER COLUMN source_password_encrypted SET NOT NULL,
			ALTER COLUMN target_url SET NOT NULL, ALTER COLUMN target_username SET NOT NULL, ALTER COLUMN target_password_encrypted SET NOT NULL;
		COMMIT;
	END IF;

	IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'users'::regclass AND conname = 'users_language_check') THEN
		UPDATE users SET language = 'en' WHERE language NOT IN ('de', 'en');
		COMMIT;
	END IF;

	-- schedules_task_type_check is the same rule as chk_schedules_task_type, from an
	-- older schema.sql. idx_notification_events_sync_uniq replaced the other one.
	FOR item IN
		SELECT v.tbl, v.name
		FROM (VALUES
			('schedules', 'schedules_task_type_check'),
			('notification_events', 'notification_events_sync_job_id_run_at_key')
		) AS v(tbl, name)
		JOIN pg_constraint k ON k.conrelid = v.tbl::regclass AND k.conname = v.name
	LOOP
		EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', item.tbl, item.name);
		COMMIT;
	END LOOP;

	-- Checks that InitDB never created, or created on a VARCHAR column.
	FOR item IN
		SELECT v.tbl, v.name, v.rule, k.oid IS NOT NULL AS present
		FROM (VALUES
			('users', 'users_language_check', $c$language IN ('de', 'en')$c$),
			('instance_smtp_settings', 'instance_smtp_settings_smtp_encryption_check', $c$smtp_encryption IN ('tls', 'starttls')$c$),
			('migrations', 'chk_migrations_conflict_strategy', $c$conflict_strategy IN ('SKIP', 'OVERWRITE', 'RENAME')$c$),
			('schedules', 'chk_schedules_task_type', $c$task_type IN ('migration', 'sync', 'backup')$c$),
			('backup_maintenance', 'backup_maintenance_coordinator_generation_check', 'coordinator_generation >= 0'),
			('backup_verify_targets', 'backup_verify_targets_claim_epoch_check', 'claim_epoch >= 0'),
			('restore_items', 'restore_items_claim_epoch_check', 'claim_epoch >= 0'),
			('restore_previews', 'restore_previews_coordinator_generation_check', 'coordinator_generation >= 0'),
			('restore_previews', 'restore_previews_total_directories_check', 'total_directories >= 0'),
			('restore_previews', 'restore_previews_existing_file_conflicts_check', 'existing_file_conflicts >= 0'),
			('restore_previews', 'restore_previews_mergeable_directories_check', 'mergeable_directories >= 0'),
			('restore_previews', 'restore_previews_type_conflicts_check', 'type_conflicts >= 0'),
			('restore_previews', 'restore_previews_unavailable_items_check', 'unavailable_items >= 0'),
			('restore_previews', 'restore_previews_expected_skips_check', 'expected_skips >= 0'),
			('restore_previews', 'restore_previews_expected_renames_check', 'expected_renames >= 0'),
			('restore_previews', 'restore_previews_metadata_warnings_check', 'metadata_warnings >= 0'),
			('restore_runs', 'restore_runs_threads_check', 'threads BETWEEN 1 AND 16'),
			('restore_runs', 'restore_runs_bandwidth_mbps_check', 'bandwidth_mbps BETWEEN 0 AND 1000'),
			('restore_runs', 'restore_runs_coordinator_generation_check', 'coordinator_generation >= 0')
		) AS v(tbl, name, rule)
		LEFT JOIN pg_constraint k ON k.conrelid = v.tbl::regclass AND k.conname = v.name
		WHERE k.oid IS NULL OR pg_get_constraintdef(k.oid) LIKE '%character varying%'
	LOOP
		IF item.present THEN
			EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', item.tbl, item.name);
		END IF;
		EXECUTE format('ALTER TABLE %I ADD CONSTRAINT %I CHECK (%s)', item.tbl, item.name, item.rule);
		COMMIT;
	END LOOP;

	-- Last, so that the repairs above do not count as a change of the row.
	FOR item IN
		SELECT v.tbl, 'update_' || v.tbl || '_updated_at' AS name
		FROM (VALUES ('migrations'), ('tasks'), ('schedules'), ('connection_profiles'), ('sync_jobs')) AS v(tbl)
		WHERE NOT EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = v.tbl::regclass AND t.tgname = 'update_' || v.tbl || '_updated_at')
	LOOP
		EXECUTE format('CREATE TRIGGER %I BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION update_updated_at_column()', item.name, item.tbl);
		COMMIT;
	END LOOP;
END $$`

// alignLegacySchema runs after all other schema statements of InitDB.
func alignLegacySchema(database *sql.DB) error {
	if _, err := database.Exec(alignLegacySchemaSQL); err != nil {
		return err
	}

	// Migrations from before user accounts may have no owner. Nobody can be made
	// their owner safely, and they must not block the startup or be deleted here.
	var nullable bool
	if err := database.QueryRow(`SELECT NOT attnotnull FROM pg_attribute WHERE attrelid = 'migrations'::regclass AND attname = 'user_id'`).Scan(&nullable); err != nil {
		return fmt.Errorf("read migrations.user_id: %w", err)
	}
	if !nullable {
		return nil
	}
	var ownerless int
	if err := database.QueryRow(`SELECT COUNT(*) FROM migrations WHERE user_id IS NULL`).Scan(&ownerless); err != nil {
		return fmt.Errorf("count migrations without an owner: %w", err)
	}
	if ownerless > 0 {
		log.Printf("Warning: %d migrations have no owner; migrations.user_id stays nullable until they are deleted", ownerless)
		return nil
	}
	if _, err := database.Exec(`ALTER TABLE migrations ALTER COLUMN user_id SET NOT NULL`); err != nil {
		return fmt.Errorf("require migrations.user_id: %w", err)
	}
	return nil
}
