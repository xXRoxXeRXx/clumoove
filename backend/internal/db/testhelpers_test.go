package db

import (
	"crypto/md5"
	"database/sql"
	"testing"
	"time"

	"backend/internal/dbtest"

	"github.com/google/uuid"
)

// Shared test UUID constants used across the db package test suite.
// All values are valid RFC-4122 UUIDs so they can be stored in UUID columns
// without an explicit ::uuid cast in every INSERT statement.
const (
	testUserUUID    = "00000000-0000-0000-0000-000000000001"
	testMigrationID = "00000000-0000-0000-0000-000000000002"
	testTaskID      = "00000000-0000-0000-0000-000000000003"
)

// fixtureViews offers every table again in the schema "fixture", with defaults
// for the required columns. Tests insert rows there and name only the columns
// they are about. The tables themselves keep the deployed definition, so that
// production statements which omit a required column still fail.
const fixtureViews = `
	CREATE SCHEMA fixture;
	DO $$
	DECLARE c record;
	BEGIN
		FOR c IN SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' LOOP
			EXECUTE format('CREATE VIEW fixture.%1$I AS SELECT * FROM public.%1$I', c.table_name);
		END LOOP;
		FOR c IN SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = 'public' AND is_nullable = 'NO' AND column_default IS NULL LOOP
			IF c.column_name = 'user_id' THEN
				EXECUTE format('ALTER VIEW fixture.%I ALTER COLUMN %I SET DEFAULT %L', c.table_name, c.column_name, '` + testUserUUID + `');
			ELSIF c.data_type = 'text' THEN
				EXECUTE format('ALTER VIEW fixture.%I ALTER COLUMN %I SET DEFAULT %L', c.table_name, c.column_name, '');
			END IF;
		END LOOP;
	END $$;
	ALTER VIEW fixture.tasks ALTER COLUMN file_size SET DEFAULT 0, ALTER COLUMN metadata SET DEFAULT '{}';
	ALTER VIEW fixture.backup_runs ALTER COLUMN trigger SET DEFAULT 'manual';
	ALTER VIEW fixture.restore_jobs ALTER COLUMN conflict_strategy SET DEFAULT 'RENAME', ALTER COLUMN source_backup_ref SET DEFAULT gen_random_uuid(),
		ALTER COLUMN source_snapshot_ref SET DEFAULT gen_random_uuid(), ALTER COLUMN config_fingerprint SET DEFAULT decode(repeat('00', 32), 'hex');`

// newTestDatabase returns a database of its own with the deployed schema and the
// fixture views, but without rows. It lets the test run in parallel with others.
func newTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	t.Parallel()
	database, err := InitDB(dbtest.New(t), DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Exec(fixtureViews); err != nil {
		t.Fatalf("create fixture views: %v", err)
	}
	return database
}

// newTestDatabaseWithUser also creates testUserUUID, which owns every fixture
// that does not name another user.
func newTestDatabaseWithUser(t *testing.T) *sql.DB {
	t.Helper()
	database := newTestDatabase(t)
	if _, err := database.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'owner@example.test')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	return database
}

// testID returns the UUID that stands for a readable name. In SQL it is
// md5('name')::uuid.
func testID(name string) string { return uuid.UUID(md5.Sum([]byte(name))).String() }

// waitForLockWaiters waits until want statements in the test database are blocked
// by a lock.
func waitForLockWaiters(t *testing.T, database *sql.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := database.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d blocked statements", want)
}
