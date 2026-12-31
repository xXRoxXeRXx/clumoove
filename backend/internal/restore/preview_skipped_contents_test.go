package restore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/dbtest"
	"backend/internal/storage"

	"github.com/google/uuid"
)

// newRestorableSnapshot creates a snapshot of empty items from their states. A
// trailing slash marks a directory.
func newRestorableSnapshot(t *testing.T, database *sql.DB, password string, states map[string]string) (userID, jobID, snapshotID string) {
	t.Helper()
	scan := func(query string, args []any, destination any) {
		t.Helper()
		if err := database.QueryRow(query, args...).Scan(destination); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	scan(`INSERT INTO users (email, password_hash, display_name) VALUES ('restore@example.test', 'hash', 'Restore Test') RETURNING id`, nil, &userID)
	endpoint := func(name string) db.BackupConnectionSnapshot {
		snapshot := db.BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://" + name + ".example.test", PasswordEncrypted: password}
		scan(`INSERT INTO connection_profiles (user_id, name, provider) VALUES ($1, $2, 'nextcloud') RETURNING id`, []any{userID, name}, &snapshot.ProfileID)
		return snapshot
	}
	jobID, err := db.NewBackupAPIStore(database).CreateBackupJobContext(context.Background(), db.CreateBackupJobParams{
		UserID: userID, Source: endpoint("source"), Target: endpoint("target"), SelectedPaths: db.StringArray{}, TargetDir: "/backup",
		CronExpression: "0 * * * *", Timezone: "UTC", RetentionCount: 7, Threads: 1, RepositoryID: uuid.NewString(), NextRun: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	var runID string
	scan(`INSERT INTO backup_runs (backup_job_id, generation, trigger, state) VALUES ($1, 1, 'manual', 'COMPLETED') RETURNING id`, []any{jobID}, &runID)
	scan(`INSERT INTO backup_snapshots (backup_job_id, backup_run_id, state) VALUES ($1, $2, 'READY') RETURNING id`, []any{jobID, runID}, &snapshotID)
	emptyFile := sha256.Sum256(nil)
	for relativePath, state := range states {
		isDir := relativePath[len(relativePath)-1] == '/'
		var hash []byte
		if !isDir {
			hash = emptyFile[:]
		}
		if _, err := database.Exec(`INSERT INTO backup_snapshot_items (backup_snapshot_id, relative_path, is_dir, file_sha256, state) VALUES ($1, rtrim($2, '/'), $3, $4, $5)`,
			snapshotID, relativePath, isDir, hash, state); err != nil {
			t.Fatal(err)
		}
	}
	return userID, jobID, snapshotID
}

// The preview and the run of the same restore must agree on what is skipped.
func TestPreviewCountsTheSkipsOfTheRun(t *testing.T) {
	database, err := db.InitDB(dbtest.New(t), db.DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx := context.Background()
	const secret = "test-restore-encryption-key"
	password, err := crypto.EncryptWithDomain("password", secret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	scan := func(query string, args []any, destinations ...any) {
		t.Helper()
		if err := database.QueryRow(query, args...).Scan(destinations...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	userID, jobID, snapshotID := newRestorableSnapshot(t, database, password, map[string]string{
		"blocked/": "AVAILABLE", "blocked/a": "AVAILABLE", "blocked/gone": "UNSTABLE",
		"blocked/sub/": "AVAILABLE", "blocked/sub/deep/": "AVAILABLE", "blocked/sub/deep/b": "AVAILABLE",
		"blocked too/": "AVAILABLE", "blocked too/c": "AVAILABLE",
		"merged/": "AVAILABLE", "merged/there": "AVAILABLE", "merged/new": "AVAILABLE",
	})
	server := newBoxRestoreFakeServer("token")
	t.Cleanup(server.close)
	restoredID := server.addFolder("0", "restored")
	server.addFile(restoredID, "blocked", []byte("original"))
	server.addFile(server.addFolder(restoredID, "merged"), "there", []byte("original"))

	c := mustNewTestCoordinator(t, Config{
		EncryptionKey: secret, Store: db.NewRestoreStore(database),
		// The files are empty, so nothing is read from the repository.
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return server.newProvider(t), nil
		},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
			return server.newProvider(t), nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return server.newProvider(t), nil
		},
	})
	poll := func() bool {
		t.Helper()
		worked, err := c.PollOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return worked
	}
	api := db.NewRestoreAPIStore(database)
	previewID, err := api.CreateRestorePreviewContext(ctx, &db.RestorePreview{
		UserID: userID, BackupJobID: jobID, BackupSnapshotID: snapshotID, SelectedPaths: db.StringArray{""},
		TargetProvider: "webdav", TargetPasswordEncrypted: sql.NullString{String: password, Valid: true}, TargetRoot: "/restored", ConflictStrategy: "SKIP", Threads: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	poll()
	var status string
	var previewed, unavailable int
	scan(`SELECT status, expected_skips, unavailable_items FROM restore_previews WHERE id = $1`, []any{previewID}, &status, &previewed, &unavailable)
	if status != "READY" {
		t.Fatalf("preview = %s, want READY", status)
	}

	_, run, err := StartRun(ctx, api, backuprepo.NewDerivationLimiter(1, 0), secret, previewID, userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for steps := 0; poll(); steps++ {
		if steps == 50 {
			t.Fatal("restore did not settle")
		}
	}
	var skipped, missing, restored int
	scan(`SELECT COUNT(*) FILTER (WHERE status = 'SKIPPED' AND error_code <> 'RESTORE_SOURCE_UNAVAILABLE'),
		COUNT(*) FILTER (WHERE error_code = 'RESTORE_SOURCE_UNAVAILABLE'),
		COUNT(*) FILTER (WHERE status IN ('COMPLETED','WARNING'))
		FROM restore_items WHERE restore_run_id = $1`, []any{run.ID}, &skipped, &missing, &restored)
	// Skipped: blocked with its four available items, and merged/there.
	if skipped != 6 || missing != 1 || restored != 4 {
		t.Errorf("run skipped %d, missed %d and restored %d items, want 6, 1 and 4", skipped, missing, restored)
	}
	if previewed != skipped || unavailable != missing {
		t.Errorf("preview expected %d skips and %d unavailable items, but the run had %d and %d", previewed, unavailable, skipped, missing)
	}
}
