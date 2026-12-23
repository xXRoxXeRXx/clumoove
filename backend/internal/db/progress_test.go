package db

import (
	"database/sql"
	"testing"
)

// migrationStatus returns the persisted status and fails the calling test when
// the migration cannot be read. It is shared by db package state-machine tests.
func migrationStatus(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT status FROM migrations WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatalf("get status: %v", err)
	}
	return status
}

func TestReconcileMigrationProgressDecidesTheOutcome(t *testing.T) {
	db := newTestDatabaseWithUser(t)
	for name, tc := range map[string]struct {
		tasks []string
		want  string
	}{
		"all completed":  {[]string{"COMPLETED", "COMPLETED"}, "COMPLETED"},
		"some failed":    {[]string{"COMPLETED", "FAILED"}, "COMPLETED_WITH_ERRORS"},
		"all failed":     {[]string{"FAILED", "FAILED"}, "COMPLETED_WITH_ERRORS"},
		"work remaining": {[]string{"COMPLETED", "PENDING"}, "RUNNING"},
	} {
		t.Run(name, func(t *testing.T) {
			id := testID(name)
			if _, err := db.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'RUNNING')`, id); err != nil {
				t.Fatal(err)
			}
			for _, status := range tc.tasks {
				if _, err := db.Exec(`INSERT INTO fixture.tasks (migration_id, status, checksum_verified) VALUES ($1, $2, TRUE)`, id, status); err != nil {
					t.Fatal(err)
				}
			}
			if err := reconcileMigrationProgressUnfenced(db, id); err != nil {
				t.Fatal(err)
			}
			if got := migrationStatus(t, db, id); got != tc.want {
				t.Errorf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClaimScheduledMigrationForIndexing(t *testing.T) {
	db := newTestDatabaseWithUser(t)

	tests := []struct {
		name        string
		id          string
		initial     string
		insert      bool
		wantClaimed bool
		wantStatus  string
	}{
		{name: "scheduled migration", id: testID("m-scheduled"), initial: "SCHEDULED", insert: true, wantClaimed: true, wantStatus: "INDEXING"},
		{name: "indexing migration cannot be claimed twice", id: testID("m-indexing"), initial: "INDEXING", insert: true, wantStatus: "INDEXING"},
		{name: "running migration is rejected", id: testID("m-running"), initial: "RUNNING", insert: true, wantStatus: "RUNNING"},
		{name: "failed migration is rejected", id: testID("m-failed"), initial: "FAILED", insert: true, wantStatus: "FAILED"},
		{name: "missing migration is rejected", id: testID("m-missing")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.insert {
				if _, err := db.Exec(`INSERT INTO fixture.migrations (id, user_id, status) VALUES ($1, $2, $3)`, tt.id, testUserUUID, tt.initial); err != nil {
					t.Fatalf("insert migration: %v", err)
				}
			}

			claimed, err := claimScheduledMigrationForIndexing(db, tt.id)
			if err != nil {
				t.Fatalf("claimScheduledMigrationForIndexing() error = %v", err)
			}
			if claimed != tt.wantClaimed {
				t.Errorf("claimScheduledMigrationForIndexing() claimed = %v, want %v", claimed, tt.wantClaimed)
			}
			if tt.insert && migrationStatus(t, db, tt.id) != tt.wantStatus {
				t.Errorf("status = %q, want %q", migrationStatus(t, db, tt.id), tt.wantStatus)
			}
		})
	}
}

func TestTransitionMigrationIndexingToRunning(t *testing.T) {
	db := newTestDatabaseWithUser(t)

	tests := []struct {
		name       string
		id         string
		initial    string
		insert     bool
		wantErr    bool
		wantStatus string
	}{
		{name: "indexing migration advances", id: testID("m-indexing-running"), initial: "INDEXING", insert: true, wantStatus: "RUNNING"},
		{name: "scheduled migration is rejected", id: testID("m-scheduled-running"), initial: "SCHEDULED", insert: true, wantErr: true, wantStatus: "SCHEDULED"},
		{name: "missing migration is rejected", id: testID("m-missing-running"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.insert {
				if _, err := db.Exec(`INSERT INTO fixture.migrations (id, user_id, status) VALUES ($1, $2, $3)`, tt.id, testUserUUID, tt.initial); err != nil {
					t.Fatalf("insert migration: %v", err)
				}
			}

			err := transitionMigrationIndexingToRunning(db, tt.id)
			if (err != nil) != tt.wantErr {
				t.Fatalf("transitionMigrationIndexingToRunning() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.insert && migrationStatus(t, db, tt.id) != tt.wantStatus {
				t.Errorf("status = %q, want %q", migrationStatus(t, db, tt.id), tt.wantStatus)
			}
		})
	}
}
