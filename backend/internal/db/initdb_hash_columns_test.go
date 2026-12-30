package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"backend/internal/dbtest"
)

// TestInitDBFreshSchemaSupportsTaskHashRuntimeQueries exercises the startup
// bootstrap in an otherwise empty schema. It guards the task INSERT, read, and
// migration/sync verification queries that require both hash columns.
func TestInitDBFreshSchemaSupportsTaskHashRuntimeQueries(t *testing.T) {
	initializedDB, err := InitDB(dbtest.NewEmpty(t), DefaultMaxConns)
	if err != nil {
		t.Fatalf("InitDB() on fresh schema: %v", err)
	}
	defer initializedDB.Close()

	ctx := context.Background()
	var userID, migrationID, syncJobID string
	if err := initializedDB.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ($1, $2, 'Test') RETURNING id`, "initdb@example.test", "hash").Scan(&userID); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := initializedDB.QueryRow(`INSERT INTO migrations (user_id, status, target_url, target_username, target_password_encrypted) VALUES ($1, 'INDEXING', 'https://target.example.test', 'target', 'encrypted') RETURNING id`, userID).Scan(&migrationID); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	migrationTask := &Task{
		MigrationID:  migrationID,
		ResourceType: "files",
		FilePath:     "/indexed.txt",
		FileSize:     10,
		SourceHash:   sql.NullString{String: "SHA256:source", Valid: true},
		Status:       "PENDING",
		Metadata:     json.RawMessage(`{}`),
	}
	if _, err := createMigrationTaskWhileIndexing(initializedDB, migrationTask); err != nil {
		t.Fatalf("insert indexed task: %v", err)
	}
	if _, err := getTask(t.Context(), initializedDB, migrationTask.ID); err != nil {
		t.Fatalf("getTask(): %v", err)
	}
	if _, err := initializedDB.Exec(`UPDATE tasks SET status = 'COMPLETED', target_hash = 'SHA256:target' WHERE id = $1`, migrationTask.ID); err != nil {
		t.Fatalf("complete migration task: %v", err)
	}
	if tasks, err := getUnverifiedCompletedTasks(initializedDB, ctx, migrationID); err != nil || len(tasks) != 1 {
		t.Fatalf("migration verification query = %d tasks, %v; want 1, nil", len(tasks), err)
	}

	if err := initializedDB.QueryRow(`
		INSERT INTO sync_jobs (user_id, source_url, source_username, source_password_encrypted, target_url, target_username, target_password_encrypted)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id
	`, userID, "https://source.example.test", "source", "source-secret", "https://target.example.test", "target", "target-secret").Scan(&syncJobID); err != nil {
		t.Fatalf("create sync job: %v", err)
	}
	if err := bulkCreateSyncTasks(ctx, initializedDB, []*Task{{
		ID:             testTaskID,
		SyncJobID:      syncJobID,
		PassGeneration: 1,
		ResourceType:   "files",
		FilePath:       "/sync.txt",
		FileSize:       20,
		SourceHash:     sql.NullString{String: "SHA256:sync-source", Valid: true},
		Status:         "COMPLETED",
		Metadata:       json.RawMessage(`{}`),
	}}); err != nil {
		t.Fatalf("insert sync task: %v", err)
	}
	if tasks, err := getUnverifiedCompletedSyncTasks(initializedDB, ctx, syncJobID, 1); err != nil || len(tasks) != 1 {
		t.Fatalf("sync verification query = %d tasks, %v; want 1, nil", len(tasks), err)
	}
}
