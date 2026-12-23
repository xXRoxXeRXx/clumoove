package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"backend/internal/db"
	"backend/internal/dbtest"
)

// TestTriggerMigrationInvalidClaimIsNotFound protects the schedule lifecycle:
// an unsuccessful CAS must identify the missing/non-SCHEDULED migration as a
// non-retryable condition rather than allowing a recurring schedule to loop.
func TestTriggerMigrationInvalidClaimIsNotFound(t *testing.T) {
	database, err := db.InitDB(dbtest.New(t), db.DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	s := NewScheduler(Config{
		Backups:    db.NewBackupStore(database),
		Migrations: db.NewMigrationStore(database),
		Schedules:  db.NewScheduleStore(database),
		Syncs:      db.NewSyncStore(database),
		AuditLog:   db.NewAuditStore(database),
	})
	err = s.triggerMigration(context.Background(), "00000000-0000-0000-0000-000000000099")
	if err == nil {
		t.Fatal("triggerMigration unexpectedly claimed a missing migration")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("triggerMigration error = %v, want errors.Is(sql.ErrNoRows)", err)
	}
}
