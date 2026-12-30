package db

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"backend/internal/dbtest"
)

// schemaObjects describes every table, column, constraint, index, sequence,
// trigger and function in the schema public, as PostgreSQL itself prints them. The
// order of columns is left out: ALTER TABLE can only append.
const schemaObjects = `
	SELECT 'table ' || c.relname, ''
	FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
	UNION ALL
	SELECT 'column ' || c.relname || '.' || a.attname,
		format_type(a.atttypid, a.atttypmod)
			|| CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END
			|| COALESCE(' DEFAULT ' || pg_get_expr(d.adbin, d.adrelid), '')
			|| CASE WHEN a.attidentity <> '' THEN ' IDENTITY ' || a.attidentity::text ELSE '' END
			|| CASE WHEN a.attgenerated <> '' THEN ' GENERATED ' || a.attgenerated::text ELSE '' END
	FROM pg_attribute a
	JOIN pg_class c ON c.oid = a.attrelid
	LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
	UNION ALL
	SELECT 'constraint ' || c.relname || '.' || k.conname, pg_get_constraintdef(k.oid)
	FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
	WHERE c.relnamespace = 'public'::regnamespace
	UNION ALL
	SELECT 'index ' || indexname, indexdef FROM pg_indexes WHERE schemaname = 'public'
	UNION ALL
	SELECT 'sequence ' || sequencename, data_type::text FROM pg_sequences WHERE schemaname = 'public'
	UNION ALL
	SELECT 'trigger ' || c.relname || '.' || t.tgname, pg_get_triggerdef(t.oid)
	FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
	WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal
	UNION ALL
	SELECT 'function ' || p.proname, regexp_replace(btrim(p.prosrc, E' \t\n'), '\s+', ' ', 'g')
	FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang
	WHERE p.pronamespace = 'public'::regnamespace AND l.lanname = 'plpgsql'`

func readSchema(t *testing.T, database *sql.DB) map[string]string {
	t.Helper()
	rows, err := database.Query(schemaObjects)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	objects := map[string]string{}
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			t.Fatal(err)
		}
		objects[name] = definition
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(objects) == 0 {
		t.Fatal("the database has no schema objects")
	}
	return objects
}

// compareSchemas reports every object that differs from the one in schema.sql.
func compareSchemas(t *testing.T, canonical, actual map[string]string, actualName string) {
	t.Helper()
	names := make([]string, 0, len(canonical))
	for name := range canonical {
		names = append(names, name)
	}
	for name := range actual {
		if _, ok := canonical[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		want, inCanonical := canonical[name]
		got, inActual := actual[name]
		switch {
		case !inActual:
			t.Errorf("%s is missing in %s\n\tschema.sql: %s", name, actualName, want)
		case !inCanonical:
			t.Errorf("%s is missing in schema.sql\n\t%s: %s", name, actualName, got)
		case want != got:
			t.Errorf("%s differs\n\tschema.sql: %s\n\t%s: %s", name, want, actualName, got)
		}
	}
}

func openTestDatabase(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func initTestDatabase(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	database, err := InitDB(dsn, DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// TestSchemaSQLAndInitDBCreateTheSameSchema keeps the two declarations of the
// schema equal, including types, defaults and constraints.
func TestSchemaSQLAndInitDBCreateTheSameSchema(t *testing.T) {
	t.Parallel()
	canonicalDSN := dbtest.New(t)
	canonical := readSchema(t, openTestDatabase(t, canonicalDSN))

	t.Run("InitDB alone", func(t *testing.T) {
		compareSchemas(t, canonical, readSchema(t, initTestDatabase(t, dbtest.NewEmpty(t))), "InitDB")
	})
	// Databases from an older schema.sql have these rules under generated names.
	t.Run("InitDB after an older schema.sql", func(t *testing.T) {
		dsn := dbtest.New(t)
		if _, err := openTestDatabase(t, dsn).Exec(`
			ALTER TABLE schedules RENAME CONSTRAINT chk_schedules_task_type TO schedules_task_type_check;
			ALTER TABLE restore_items RENAME CONSTRAINT restore_items_run_id_uniq TO restore_items_restore_run_id_id_key;
			ALTER TABLE restore_items RENAME CONSTRAINT fk_restore_items_parent TO restore_items_restore_run_id_parent_item_id_fkey`); err != nil {
			t.Fatal(err)
		}
		compareSchemas(t, canonical, readSchema(t, initTestDatabase(t, dsn)), "older schema.sql + InitDB")
	})
	t.Run("InitDB after schema.sql", func(t *testing.T) {
		compareSchemas(t, canonical, readSchema(t, initTestDatabase(t, canonicalDSN)), "schema.sql + InitDB")
	})
}

// legacyDatabase returns a database as an older InitDB left it.
func legacyDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	schema, err := os.ReadFile("testdata/initdb_schema_before_alignment.sql")
	if err != nil {
		t.Fatal(err)
	}
	dsn := dbtest.NewEmpty(t)
	database := openTestDatabase(t, dsn)
	if _, err := database.Exec(string(schema)); err != nil {
		t.Fatalf("load legacy schema: %v", err)
	}
	return dsn, database
}

func TestInitDBAlignsLegacyDatabase(t *testing.T) {
	t.Parallel()
	canonical := readSchema(t, openTestDatabase(t, dbtest.New(t)))
	dsn, legacy := legacyDatabase(t)
	if _, err := legacy.Exec(`
		INSERT INTO users (id, email, password_hash, language) VALUES ('` + testUserUUID + `', 'owner@example.test', 'hash', 'fr');
		INSERT INTO migrations (id, user_id, source_url, target_dir, updated_at) VALUES ('` + testMigrationID + `', '` + testUserUUID + `', NULL, '/kept', '2020-01-01Z');
		INSERT INTO tasks (id, migration_id, file_path) VALUES ('` + testTaskID + `', '` + testMigrationID + `', '/file')`); err != nil {
		t.Fatal(err)
	}

	database := initTestDatabase(t, dsn)
	compareSchemas(t, canonical, readSchema(t, database), "upgraded InitDB")

	var language, sourceURL, targetURL, targetDir, taskStatus string
	var unchanged bool
	if err := database.QueryRow(`
		SELECT u.language, m.source_url, m.target_url, m.target_dir, m.updated_at = '2020-01-01Z', t.status
		FROM users u JOIN migrations m ON m.user_id = u.id JOIN tasks t ON t.migration_id = m.id`).
		Scan(&language, &sourceURL, &targetURL, &targetDir, &unchanged, &taskStatus); err != nil {
		t.Fatal(err)
	}
	if language != "en" || sourceURL != "" || targetURL != "" || targetDir != "/kept" || !unchanged || taskStatus != "PENDING" {
		t.Errorf("rows after the upgrade: language=%q source_url=%q target_url=%q target_dir=%q updated_at unchanged=%v task status=%q",
			language, sourceURL, targetURL, targetDir, unchanged, taskStatus)
	}

	long := "/" + strings.Repeat("a", 2000)
	if _, err := database.Exec(`UPDATE migrations SET target_url = $1, target_dir = $1`, long); err != nil {
		t.Errorf("store a long target: %v", err)
	}

	// A restart must accept the aligned database and leave it as it is.
	compareSchemas(t, canonical, readSchema(t, initTestDatabase(t, dsn)), "restarted InitDB")
}

// A migration without an owner must neither stop the startup nor be deleted.
func TestInitDBKeepsLegacyMigrationWithoutOwner(t *testing.T) {
	t.Parallel()
	dsn, legacy := legacyDatabase(t)
	if _, err := legacy.Exec(`INSERT INTO migrations (id) VALUES ($1)`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	database := initTestDatabase(t, dsn)
	if got := readSchema(t, database)["column migrations.user_id"]; got != "uuid" {
		t.Errorf("migrations.user_id = %q, want it to stay nullable", got)
	}
	if _, err := database.Exec(`DELETE FROM migrations WHERE id = $1`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if got := readSchema(t, initTestDatabase(t, dsn))["column migrations.user_id"]; got != "uuid NOT NULL" {
		t.Errorf("migrations.user_id = %q after the row was deleted, want NOT NULL", got)
	}
}

// A process that starts on an up-to-date database must not wait for the locks of
// processes that are already running.
func TestInitDBTakesNoLocksWhenUpToDate(t *testing.T) {
	t.Parallel()
	dsn := dbtest.New(t)
	database := initTestDatabase(t, dsn)
	// Applies to the connections of the next start. InitDB then fails and logs
	// every step that waits for a lock.
	if _, err := database.Exec(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET lock_timeout = 1000', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	running, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer running.Rollback()
	if _, err := running.Exec(`DO $$
		DECLARE c record;
		BEGIN
			FOR c IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' LOOP
				EXECUTE format('LOCK TABLE %I IN ROW EXCLUSIVE MODE', c.tablename);
			END LOOP;
		END $$`); err != nil {
		t.Fatal(err)
	}
	restarted, err := InitDB(dsn, DefaultMaxConns)
	if err != nil {
		t.Fatalf("a step locks a table although nothing has to change: %v", err)
	}
	_ = restarted.Close()
}

// The upgrade of a database with outdated objects on several tables must not hold
// one of them while it waits for another.
func TestInitDBLocksOneTableAtATime(t *testing.T) {
	t.Parallel()
	dsn := dbtest.New(t)
	outdated := initTestDatabase(t, dsn)
	canonical := readSchema(t, outdated)
	if _, err := outdated.Exec(`
		ALTER TABLE backup_maintenance DROP COLUMN worker_hash,
			DROP CONSTRAINT backup_maintenance_kind_check, ADD CONSTRAINT backup_maintenance_kind_check CHECK (kind IN ('RETENTION','COMPACTION','DELETE_REPOSITORY','VERIFY'));
		ALTER TABLE backup_verify_targets DROP COLUMN worker_hash, DROP CONSTRAINT fk_backup_verify_targets_live_pack,
			ADD CONSTRAINT backup_verify_targets_backup_pack_id_fkey FOREIGN KEY (backup_pack_id) REFERENCES backup_packs(id);
		ALTER TABLE restore_previews DROP COLUMN worker_hash, DROP CONSTRAINT fk_restore_previews_retry_job;
		ALTER TABLE restore_jobs DROP COLUMN target_url;
		ALTER TABLE restore_runs DROP COLUMN worker_hash;
		ALTER TABLE restore_items DROP COLUMN worker_hash;
		ALTER TABLE audit_log ALTER COLUMN target DROP DEFAULT;
		ALTER TABLE refresh_tokens ALTER COLUMN id DROP NOT NULL;
		ALTER TABLE backup_snapshot_item_blocks ADD UNIQUE (backup_snapshot_item_id, backup_block_id);
		ALTER TABLE notification_events DROP CONSTRAINT chk_notification_events_kind, DROP CONSTRAINT chk_notification_events_parent,
			ADD CONSTRAINT chk_notification_events_kind CHECK (kind IN ('migration','sync','restore')),
			ADD CONSTRAINT chk_notification_events_parent CHECK (num_nonnulls(migration_id, sync_job_id, restore_run_id) = 1);
		DROP TRIGGER update_backup_jobs_updated_at ON backup_jobs;
		DROP TRIGGER require_backup_runs_format_check ON backup_runs`); err != nil {
		t.Fatal(err)
	}
	worker, err := outdated.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Rollback()
	if _, err := worker.Exec(`SET LOCAL lock_timeout = '5s'; LOCK TABLE notification_events IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	upgrade := make(chan error, 1)
	go func() {
		database, err := InitDB(dsn, DefaultMaxConns)
		if err == nil {
			_ = database.Close()
		}
		upgrade <- err
	}()
	waitForLockWaiters(t, outdated, 1)
	for _, table := range []string{"users", "backup_jobs", "backup_runs", "backup_packs", "backup_maintenance", "backup_verify_targets", "restore_previews", "restore_jobs", "restore_runs", "restore_items"} {
		if _, err := worker.Exec(`LOCK TABLE ` + table + ` IN ROW EXCLUSIVE MODE`); err != nil {
			t.Errorf("the waiting upgrade blocks %s: %v", table, err)
			break
		}
	}
	if err := worker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-upgrade; err != nil {
		t.Fatal(err)
	}
	compareSchemas(t, canonical, readSchema(t, outdated), "upgraded InitDB")
}

// A failed step must not take away a rule whose replacement is missing, nor leave
// a trigger that breaks the processes that are still running.
func TestInitDBFailedStepKeepsOldRules(t *testing.T) {
	t.Parallel()
	dsn := dbtest.New(t)
	database := initTestDatabase(t, dsn)
	canonical := readSchema(t, database)
	// The event trigger makes the replacements fail.
	if _, err := database.Exec(`
		DROP INDEX idx_backup_jobs_repository;
		ALTER TABLE backup_jobs ADD CONSTRAINT backup_jobs_repository_id_key UNIQUE (repository_id);
		ALTER TABLE backup_verify_targets RENAME CONSTRAINT fk_backup_verify_targets_live_pack TO backup_verify_targets_backup_pack_id_fkey;
		ALTER TABLE notification_events RENAME CONSTRAINT chk_notification_events_kind TO notification_events_kind_check;
		DROP TRIGGER require_backup_runs_format_check ON backup_runs;
		ALTER TABLE backup_runs DROP COLUMN format_checked;
		CREATE FUNCTION fail_upgrade() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF current_query() ~ 'idx_backup_jobs_repository|ADD COLUMN IF NOT EXISTS format_checked|ADD CONSTRAINT (fk_backup_verify_targets_live_pack|chk_notification_events_kind)' THEN
				RAISE EXCEPTION 'injected failure';
			END IF;
		END $$;
		CREATE EVENT TRIGGER fail_upgrade ON ddl_command_end EXECUTE FUNCTION fail_upgrade()`); err != nil {
		t.Fatal(err)
	}
	if failed, err := InitDB(dsn, DefaultMaxConns); err == nil {
		_ = failed.Close()
		t.Fatal("InitDB succeeded although steps failed")
	}
	schema := readSchema(t, database)
	for _, name := range []string{
		"constraint backup_jobs.backup_jobs_repository_id_key",
		"constraint backup_verify_targets.backup_verify_targets_backup_pack_id_fkey",
		"constraint notification_events.notification_events_kind_check",
	} {
		if _, ok := schema[name]; !ok {
			t.Errorf("%s was dropped although its replacement failed", name)
		}
	}
	if _, ok := schema["trigger backup_runs.require_backup_runs_format_check"]; ok {
		t.Error("the format check trigger exists without the column it reads")
	}

	if _, err := database.Exec(`DROP EVENT TRIGGER fail_upgrade; DROP FUNCTION fail_upgrade()`); err != nil {
		t.Fatal(err)
	}
	compareSchemas(t, canonical, readSchema(t, initTestDatabase(t, dsn)), "InitDB after a failed upgrade")
}

// While the upgrade waits for one table it must not keep another one locked: a
// worker that stores a notification holds notification_events and then needs users.
func TestAlignLegacySchemaLocksOneTableAtATime(t *testing.T) {
	t.Parallel()
	_, legacy := legacyDatabase(t)
	worker, err := legacy.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Rollback()
	if _, err := worker.Exec(`SET LOCAL lock_timeout = '5s'; LOCK TABLE notification_events IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	upgrade := make(chan error, 1)
	go func() { upgrade <- alignLegacySchema(legacy) }()
	waitForLockWaiters(t, legacy, 1)
	for _, table := range []string{"users", "schedules", "tasks", "migrations"} {
		if _, err := worker.Exec(`LOCK TABLE ` + table + ` IN ROW EXCLUSIVE MODE`); err != nil {
			t.Errorf("the waiting upgrade blocks %s: %v", table, err)
			break
		}
	}
	if err := worker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-upgrade; err != nil {
		t.Fatal(err)
	}
}
