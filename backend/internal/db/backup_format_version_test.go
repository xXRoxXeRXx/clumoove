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

func TestBackupFormatVersionIsRecordedAndSurvivesEdits(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping backup format version integration test")
	}
	adminDB, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	schemaName := fmt.Sprintf("backup_format_%d", time.Now().UnixNano())
	if _, err := adminDB.Exec("CREATE SCHEMA " + schemaName); err != nil {
		t.Fatalf("create isolated schema: %v", err)
	}
	t.Cleanup(func() { _, _ = adminDB.Exec("DROP SCHEMA " + schemaName + " CASCADE") })
	schemaDSN := dsnWithSearchPath(t, dsn, schemaName)
	// Deployments load schema.sql before the first InitDB.
	bootstrap, err := sql.Open("postgres", schemaDSN)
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
	database, err := InitDB(schemaDSN, DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	var userID string
	if err := database.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ($1, 'hash', 'Format Test') RETURNING id`, schemaName+"@example.test").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	endpoint := func(name string) BackupConnectionSnapshot {
		t.Helper()
		snapshot := BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://" + name + ".example.test"}
		if err := database.QueryRow(`INSERT INTO connection_profiles (user_id, name, provider) VALUES ($1, $2, 'nextcloud') RETURNING id`, userID, name).Scan(&snapshot.ProfileID); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	jobID, err := createBackupJobContext(ctx, database, CreateBackupJobParams{
		UserID: userID, Source: endpoint("source"), Target: endpoint("target"), SelectedPaths: StringArray{"/docs"}, TargetDir: "/backup",
		CronExpression: "0 * * * *", Timezone: "UTC", RetentionCount: 7, Threads: 2, NextRun: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("create backup job: %v", err)
	}
	assertVersion := func(when string, want int) {
		t.Helper()
		job, err := getBackupJobForOwnerContext(ctx, database, jobID, userID)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := listBackupJobsForOwnerContext(ctx, database, userID)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("list backup jobs = %d, %v; want 1, nil", len(jobs), err)
		}
		connection, err := getBackupRepositoryConnectionContext(ctx, database, jobID)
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
	upgraded, err := InitDB(schemaDSN, DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	assertVersion("existing job after upgrade", 1)

	if _, err := database.Exec(`UPDATE backup_jobs SET format_version = 2 WHERE id = $1`, jobID); err != nil {
		t.Fatal(err)
	}
	nextRun := time.Now().Add(2 * time.Hour)
	if err := updateBackupJobContext(ctx, database, jobID, userID, "0 2 * * *", "Europe/Berlin", 14, 6, &nextRun); err != nil {
		t.Fatal(err)
	}
	assertVersion("edited job", 2)

	if _, err := claimBackupJobPassContext(ctx, database, jobID, "manual", nil); err != nil {
		t.Fatal(err)
	}
	job, run, err := claimNextQueuedBackupRunContext(ctx, database)
	if err != nil || run == nil {
		t.Fatalf("claim queued run = (%v, %v), want a run", run, err)
	}
	if job.FormatVersion != 2 {
		t.Errorf("claimed job format version = %d, want 2", job.FormatVersion)
	}
}
