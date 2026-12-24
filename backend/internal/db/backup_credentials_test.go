package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestReplaceBackupCredentialsWaitsUntilNothingUsesThem(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	jobID := testID("job")
	exec(`INSERT INTO fixture.backup_jobs (id, source_provider, target_provider, source_password_encrypted, target_password_encrypted) VALUES ($1, 'webdav', 'webdav', 'old', 'old')`, jobID)
	exec(`INSERT INTO fixture.connection_profiles (id, name) VALUES ($1, 'again')`, testID("profile"))
	params := ReplaceBackupCredentialsParams{
		JobID: jobID, UserID: testUserUUID, Role: "target", RepositoryFound: true,
		Connection: BackupConnectionSnapshot{ProfileID: testID("profile"), Provider: "webdav", URL: "https://dav.example.test", Username: "alice", PasswordEncrypted: "new"},
	}
	expect := func(what string, params ReplaceBackupCredentialsParams, want error) {
		t.Helper()
		if err := replaceBackupCredentialsContext(ctx, database, params); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
		var source, target string
		if err := database.QueryRow(`SELECT source_password_encrypted, target_password_encrypted FROM backup_jobs WHERE id = $1`, jobID).Scan(&source, &target); err != nil {
			t.Fatal(err)
		}
		changed := "old"
		if want == nil {
			changed = "new"
		}
		if source != "old" || target != changed {
			t.Errorf("%s: stored source %q and target %q, want %q and %q", what, source, target, "old", changed)
		}
		exec(`UPDATE backup_jobs SET target_password_encrypted = 'old' WHERE id = $1`, jobID)
	}

	for _, status := range []string{"QUEUED", "SCANNING", "RUNNING", "VERIFYING"} {
		exec(`UPDATE backup_jobs SET status = $2 WHERE id = $1`, jobID, status)
		expect("run "+status, params, ErrBackupCredentialsInUse)
	}
	for _, status := range []string{"PAUSED", "FAILED", "DELETING", "IDLE"} {
		exec(`UPDATE backup_jobs SET status = $2 WHERE id = $1`, jobID, status)
		expect("job "+status, params, nil)
	}

	// A worker holds the repository lock during a check, a deletion and a run.
	worker, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	if _, err := worker.ExecContext(ctx, `SELECT pg_advisory_lock(lock_id) FROM backup_jobs WHERE id = $1`, jobID); err != nil {
		t.Fatal(err)
	}
	expect("worker at work", params, ErrBackupCredentialsInUse)
	if _, err := worker.ExecContext(ctx, `SELECT pg_advisory_unlock(lock_id) FROM backup_jobs WHERE id = $1`, jobID); err != nil {
		t.Fatal(err)
	}
	expect("worker done", params, nil)

	exec(`INSERT INTO fixture.restore_jobs (id, backup_job_id) VALUES ($1, $2)`, testID("restore"), jobID)
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'RUNNING')`, testID("restore run"), testID("restore"))
	expect("restore at work", params, ErrBackupCredentialsInUse)
	exec(`UPDATE restore_runs SET status = 'COMPLETED'`)
	expect("restore done", params, nil)

	missing := params
	missing.RepositoryFound = false
	expect("repository not created yet", missing, nil)
	exec(`INSERT INTO fixture.backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes, state) VALUES ($1, '/pack', decode(repeat('00', 32), 'hex'), 1, 'READY')`, jobID)
	expect("repository missing", missing, ErrBackupRepositoryMissing)

	foreign := params
	foreign.UserID = testID("someone else")
	expect("foreign job", foreign, sql.ErrNoRows)
	other := params
	other.Connection.Provider = "sftp"
	expect("other provider", other, ErrBackupCredentialsNotStored)

	exec(`UPDATE backup_jobs SET imported = TRUE WHERE id = $1`, jobID)
	source := params
	source.Role = "source"
	expect("source of an import", source, ErrBackupHasNoSource)
	expect("target of an import", params, nil)
}

func TestRecordBackupAccountKeepsTheFirst(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	jobID := testID("job")
	if _, err := database.Exec(`INSERT INTO fixture.backup_jobs (id) VALUES ($1)`, jobID); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"first", "second"} {
		if err := recordBackupAccountContext(context.Background(), database, jobID, "source", account); err != nil {
			t.Fatal(err)
		}
	}
	job, err := getBackupJobForOwnerContext(context.Background(), database, jobID, testUserUUID)
	if err != nil || job.SourceAccountID.String != "first" || job.TargetAccountID.Valid {
		t.Fatalf("accounts = %+v %+v, %v", job.SourceAccountID, job.TargetAccountID, err)
	}
}
