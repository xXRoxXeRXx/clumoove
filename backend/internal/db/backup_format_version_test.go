package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestBackupFormatVersionDefaultsToV1InSchemaAndMigration guards both DDL
// sources without a database: existing jobs hold v1 repositories, so any other
// default would make them unreadable.
func TestBackupFormatVersionDefaultsToV1InSchemaAndMigration(t *testing.T) {
	const column = `format_version INT NOT NULL DEFAULT 1 `
	for path, patterns := range map[string][]string{
		filepath.Join("..", "..", "..", "db", "schema.sql"): {`(?s)CREATE TABLE IF NOT EXISTS backup_jobs \([^;]*` + column},
		"db.go": {
			"(?s)CREATE TABLE IF NOT EXISTS backup_jobs \\([^;`]*" + column,
			`ALTER TABLE backup_jobs ADD COLUMN IF NOT EXISTS ` + column,
		},
	} {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range patterns {
			if !regexp.MustCompile(pattern).Match(source) {
				t.Errorf("%s does not match %q", path, pattern)
			}
		}
	}
}

// backupTestDatabase is an isolated schema, loaded from schema.sql and then
// migrated as in a deployment, with one user.
type backupTestDatabase struct {
	*sql.DB
	dsn, userID string
}

func newBackupTestDatabase(t *testing.T) backupTestDatabase {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping backup integration test")
	}
	adminDB, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	schemaName := fmt.Sprintf("backup_test_%d", time.Now().UnixNano())
	if _, err := adminDB.Exec("CREATE SCHEMA " + schemaName); err != nil {
		t.Fatalf("create isolated schema: %v", err)
	}
	t.Cleanup(func() { _, _ = adminDB.Exec("DROP SCHEMA " + schemaName + " CASCADE") })
	test := backupTestDatabase{dsn: dsnWithSearchPath(t, dsn, schemaName)}
	// Deployments load schema.sql before the first InitDB.
	bootstrap, err := sql.Open("postgres", test.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer bootstrap.Close()
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", "db", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.Exec(string(schema)); err != nil {
		t.Fatalf("load schema.sql: %v", err)
	}
	test.DB = test.migrate(t)
	if err := test.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ($1, 'hash', 'Backup Test') RETURNING id`, schemaName+"@example.test").Scan(&test.userID); err != nil {
		t.Fatal(err)
	}
	return test
}

// migrate runs the startup migration, as every process start does.
func (d backupTestDatabase) migrate(t *testing.T) *sql.DB {
	t.Helper()
	database, err := InitDB(d.dsn, DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func (d backupTestDatabase) createJob(t *testing.T) string {
	t.Helper()
	endpoint := func(name string) BackupConnectionSnapshot {
		snapshot := BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://" + name + ".example.test"}
		if err := d.QueryRow(`INSERT INTO connection_profiles (user_id, name, provider) VALUES ($1, $2, 'nextcloud') RETURNING id`, d.userID, name).Scan(&snapshot.ProfileID); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	jobID, err := createBackupJobContext(context.Background(), d.DB, CreateBackupJobParams{
		UserID: d.userID, Source: endpoint("source"), Target: endpoint("target"), SelectedPaths: StringArray{"/docs"}, TargetDir: "/backup",
		CronExpression: "0 * * * *", Timezone: "UTC", RetentionCount: 7, Threads: 2, RepositoryID: uuid.NewString(), NextRun: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("create backup job: %v", err)
	}
	return jobID
}

// encryptJob turns a job into a v2 job with placeholder keys. Nothing but tests
// does that: the format of a job is fixed when it is created.
func (d backupTestDatabase) encryptJob(t *testing.T, jobID, publicKey string) {
	t.Helper()
	if _, err := d.Exec(`UPDATE backup_jobs SET format_version = 2, encryption_public_key = $2, encrypted_private_key = 'encrypted', private_key_salt = 'salt', private_key_kdf_time = 3, private_key_kdf_memory_kib = 65536, private_key_kdf_threads = 4 WHERE id = $1`, jobID, []byte(publicKey)); err != nil {
		t.Fatal(err)
	}
}

func TestBackupFormatVersionIsRecordedAndSurvivesEdits(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx, userID := context.Background(), database.userID
	jobID := database.createJob(t)
	assertVersion := func(when string, want int) {
		t.Helper()
		job, err := getBackupJobForOwnerContext(ctx, database.DB, jobID, userID)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := listBackupJobsForOwnerContext(ctx, database.DB, userID)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("list backup jobs = %d, %v; want 1, nil", len(jobs), err)
		}
		connection, err := getBackupRepositoryConnectionContext(ctx, database.DB, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.FormatVersion != want || jobs[0].FormatVersion != want || connection.FormatVersion != want {
			t.Errorf("%s: format version = (job %d, list %d, connection %d), want %d", when, job.FormatVersion, jobs[0].FormatVersion, connection.FormatVersion, want)
		}
	}
	assertVersion("new job", 1)

	// An installation from before the column existed is upgraded on startup.
	if _, err := database.Exec(`ALTER TABLE backup_jobs DROP COLUMN format_version`); err != nil {
		t.Fatal(err)
	}
	database.migrate(t)
	assertVersion("existing job after upgrade", 1)

	database.encryptJob(t, jobID, "public")
	nextRun := time.Now().Add(2 * time.Hour)
	if err := updateBackupJobContext(ctx, database.DB, jobID, userID, "0 2 * * *", "Europe/Berlin", 14, 6, &nextRun); err != nil {
		t.Fatal(err)
	}
	assertVersion("edited job", 2)

	if _, err := claimBackupJobPassContext(ctx, database.DB, jobID, "manual", nil); err != nil {
		t.Fatal(err)
	}
	job, run, err := claimNextQueuedBackupRunContext(ctx, database.DB)
	if err != nil || run == nil {
		t.Fatalf("claim queued run = (%v, %v), want a run", run, err)
	}
	if job.FormatVersion != 2 {
		t.Errorf("claimed job format version = %d, want 2", job.FormatVersion)
	}
}
