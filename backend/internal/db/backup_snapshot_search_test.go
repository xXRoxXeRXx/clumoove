package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"backend/internal/dbtest"
)

func TestNormalizeBackupSnapshotSearchFilter(t *testing.T) {
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)

	t.Run("defaults limit and offset", func(t *testing.T) {
		got := normalizeBackupSnapshotSearchFilter(BackupSnapshotSearchFilter{})
		if got.Limit != DefaultSnapshotSearchLimit {
			t.Fatalf("Limit = %d, want %d", got.Limit, DefaultSnapshotSearchLimit)
		}
		if got.Offset != 0 {
			t.Fatalf("Offset = %d, want 0", got.Offset)
		}
		if got.Subject != "" || got.Sender != "" {
			t.Fatalf("expected empty patterns, got subject=%q sender=%q", got.Subject, got.Sender)
		}
	})

	t.Run("clamps limit and negative offset", func(t *testing.T) {
		got := normalizeBackupSnapshotSearchFilter(BackupSnapshotSearchFilter{
			Limit:  999,
			Offset: -10,
		})
		if got.Limit != MaxSnapshotSearchLimit {
			t.Fatalf("Limit = %d, want %d", got.Limit, MaxSnapshotSearchLimit)
		}
		if got.Offset != 0 {
			t.Fatalf("Offset = %d, want 0", got.Offset)
		}
	})

	t.Run("escapes LIKE wildcards and lowercases terms", func(t *testing.T) {
		got := normalizeBackupSnapshotSearchFilter(BackupSnapshotSearchFilter{
			Subject: "  100% _Invoice_\\2026  ",
			Sender:  "  Alice@Example.COM ",
			From:    &from,
			To:      &to,
			Limit:   25,
			Offset:  50,
		})
		if got.Subject != `%100\% \_invoice\_\\2026%` {
			t.Fatalf("Subject = %q, want escaped LIKE pattern", got.Subject)
		}
		if got.Sender != `%alice@example.com%` {
			t.Fatalf("Sender = %q, want escaped LIKE pattern", got.Sender)
		}
		if got.Limit != 25 || got.Offset != 50 {
			t.Fatalf("Limit/Offset = %d/%d, want 25/50", got.Limit, got.Offset)
		}
		if got.From == nil || !got.From.Equal(from) || got.To == nil || !got.To.Equal(to) {
			t.Fatalf("From/To = %v/%v, want %v/%v", got.From, got.To, from, to)
		}
	})
}

func TestSearchBackupSnapshotItemsAndChildrenMetadata(t *testing.T) {
	dsn := dbtest.New(t)
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx := context.Background()

	var userID, otherUserID string
	if err := database.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, display_name, role) VALUES ('mailsearch@example.test', 'hash', 'Search', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := database.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, display_name, role) VALUES ('other@example.test', 'hash', 'Other', 'user') RETURNING id`).Scan(&otherUserID); err != nil {
		t.Fatalf("insert other user: %v", err)
	}

	insertJobAndSnapshot := func(ownerID string, imported bool) (string, string) {
		t.Helper()
		status := "IDLE"
		if imported {
			status = "IMPORTED"
		}
		var jobID string
		err := database.QueryRowContext(ctx, `
			INSERT INTO backup_jobs (
				user_id, source_url, source_username, source_password_encrypted,
				target_url, target_username, target_password_encrypted,
				source_provider, target_provider, resource_type, selected_paths,
				target_dir, repository_id, repository_root,
				cron_expression, timezone, retention_count, threads, imported, status
			) VALUES (
				$1, 'imaps://mail.example.test:993', 'u', 'enc',
				'https://storage.example.test', 'u', 'enc',
				'imap', 'webdav', 'mails', '["/"]'::jsonb,
				'/Backups', gen_random_uuid(), '/Backups/.clumoove-backup/repo',
				'0 2 * * *', 'UTC', 7, 4, $2, $3
			) RETURNING id`, ownerID, imported, status).Scan(&jobID)
		if err != nil {
			t.Fatalf("insert backup_job: %v", err)
		}
		var runID string
		err = database.QueryRowContext(ctx, `
			INSERT INTO backup_runs (backup_job_id, generation, trigger, state)
			VALUES ($1, 1, 'manual', 'COMPLETED') RETURNING id`, jobID).Scan(&runID)
		if err != nil {
			t.Fatalf("insert backup_run: %v", err)
		}
		var snapID string
		err = database.QueryRowContext(ctx, `
			INSERT INTO backup_snapshots (backup_job_id, backup_run_id, state, selected_roots, total_files, total_dirs, total_bytes)
			VALUES ($1, $2, 'READY', '["/"]'::jsonb, 3, 2, 300) RETURNING id`, jobID, runID).Scan(&snapID)
		if err != nil {
			t.Fatalf("insert backup_snapshot: %v", err)
		}

		// Directories
		for _, dir := range []string{"INBOX", "Sent"} {
			if _, err := database.ExecContext(ctx, `
				INSERT INTO backup_snapshot_items (backup_snapshot_id, relative_path, is_dir, size_bytes, state)
				VALUES ($1, $2, TRUE, 0, 'AVAILABLE')`, snapID, dir); err != nil {
				t.Fatalf("insert dir %s: %v", dir, err)
			}
		}

		t1 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 2, 15, 14, 30, 0, 0, time.UTC)
		t3 := time.Date(2026, 3, 20, 9, 15, 0, 0, time.UTC)

		msgs := []struct {
			path string
			ts   time.Time
			meta MailSnapshotMetadata
		}{
			{
				path: "INBOX/1-1.eml",
				ts:   t1,
				meta: MailSnapshotMetadata{Folder: "/INBOX", UIDValidity: 1, UID: 1, ReceivedAt: &t1, Subject: "January Invoice 100%", Sender: "billing@acme.example"},
			},
			{
				path: "INBOX/1-2.eml",
				ts:   t2,
				meta: MailSnapshotMetadata{Folder: "/INBOX", UIDValidity: 1, UID: 2, ReceivedAt: &t2, Subject: "February Report", Sender: "alice@acme.example"},
			},
			{
				path: "Sent/2-1.eml",
				ts:   t3,
				meta: MailSnapshotMetadata{Folder: "/Sent", UIDValidity: 2, UID: 1, ReceivedAt: &t3, Subject: "March Invoice Follow-up", Sender: "bob@example.org"},
			},
		}
		fakeHash := make([]byte, 32)
		for idx, m := range msgs {
			raw, err := json.Marshal(m.meta)
			if err != nil {
				t.Fatalf("marshal metadata: %v", err)
			}
			fakeHash[0] = byte(idx + 1)
			if _, err := database.ExecContext(ctx, `
				INSERT INTO backup_snapshot_items (backup_snapshot_id, relative_path, is_dir, size_bytes, mtime, metadata, file_sha256, state)
				VALUES ($1, $2, FALSE, 100, $3, $4::jsonb, $5, 'AVAILABLE')`, snapID, m.path, m.ts, string(raw), fakeHash); err != nil {
				t.Fatalf("insert msg %s: %v", m.path, err)
			}
		}
		return jobID, snapID
	}

	jobID, snapID := insertJobAndSnapshot(userID, false)
	importedJobID, importedSnapID := insertJobAndSnapshot(userID, true)
	otherJobID, _ := insertJobAndSnapshot(otherUserID, false)

	store := NewBackupAPIStore(database)
	testGmailMessageBelongsToAllItsFolders(t, ctx, database, store, jobID, snapID)

	// 1. Children listing includes mail metadata.
	children, err := store.ListBackupSnapshotChildrenContext(ctx, jobID, snapID, "INBOX")
	if err != nil {
		t.Fatalf("ListBackupSnapshotChildrenContext: %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("children len = %d, want 2", len(children))
	}
	var gotMeta MailSnapshotMetadata
	if err := json.Unmarshal(children[0].Metadata, &gotMeta); err != nil {
		t.Fatalf("unmarshal child metadata: %v", err)
	}
	if gotMeta.Subject != "January Invoice 100%" || gotMeta.Sender != "billing@acme.example" {
		t.Fatalf("child metadata = %+v, want January Invoice 100%% from billing@acme.example", gotMeta)
	}

	// 2. Search by subject with LIKE wildcard literal (%).
	page, err := store.SearchBackupSnapshotItemsContext(ctx, jobID, snapID, BackupSnapshotSearchFilter{
		Subject: "100%",
	})
	if err != nil {
		t.Fatalf("search by subject: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].RelativePath != "INBOX/1-1.eml" {
		t.Fatalf("subject search items = %+v, want [INBOX/1-1.eml]", page.Items)
	}

	// 3. Combined subject + sender + period search.
	from := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	page, err = store.SearchBackupSnapshotItemsContext(ctx, jobID, snapID, BackupSnapshotSearchFilter{
		Subject: "invoice",
		Sender:  "bob@",
		From:    &from,
		To:      &to,
	})
	if err != nil {
		t.Fatalf("combined search: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].RelativePath != "Sent/2-1.eml" {
		t.Fatalf("combined search items = %+v, want [Sent/2-1.eml]", page.Items)
	}

	// 4. Pagination ordered newest-first.
	page1, err := store.SearchBackupSnapshotItemsContext(ctx, jobID, snapID, BackupSnapshotSearchFilter{
		Limit:  2,
		Offset: 0,
	})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(page1.Items) != 2 || !page1.HasMore {
		t.Fatalf("page 1 len=%d hasMore=%v, want len=2 hasMore=true", len(page1.Items), page1.HasMore)
	}
	if page1.Items[0].RelativePath != "Sent/2-1.eml" || page1.Items[1].RelativePath != "INBOX/1-2.eml" {
		t.Fatalf("page 1 order = [%s, %s], want [Sent/2-1.eml, INBOX/1-2.eml]", page1.Items[0].RelativePath, page1.Items[1].RelativePath)
	}
	page2, err := store.SearchBackupSnapshotItemsContext(ctx, jobID, snapID, BackupSnapshotSearchFilter{
		Limit:  2,
		Offset: 2,
	})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page2.Items) != 1 || page2.HasMore || page2.Items[0].RelativePath != "INBOX/1-1.eml" {
		t.Fatalf("page 2 = %+v, want [INBOX/1-1.eml] hasMore=false", page2)
	}

	// 5. Cross-job snapshot isolation.
	cross, err := store.SearchBackupSnapshotItemsContext(ctx, otherJobID, snapID, BackupSnapshotSearchFilter{})
	if err != nil {
		t.Fatalf("cross-job search: %v", err)
	}
	if len(cross.Items) != 0 {
		t.Fatalf("cross-job search returned %d items, want 0", len(cross.Items))
	}

	// 6. Imported backup can be searched as well.
	impPage, err := store.SearchBackupSnapshotItemsContext(ctx, importedJobID, importedSnapID, BackupSnapshotSearchFilter{
		Subject: "february",
	})
	if err != nil {
		t.Fatalf("imported search: %v", err)
	}
	if len(impPage.Items) != 1 || impPage.Items[0].RelativePath != "INBOX/1-2.eml" {
		t.Fatalf("imported search items = %+v, want [INBOX/1-2.eml]", impPage.Items)
	}
}

// testGmailMessageBelongsToAllItsFolders stores one message below INBOX that Gmail
// also showed in Work, and removes it again.
func testGmailMessageBelongsToAllItsFolders(t *testing.T, ctx context.Context, database *sql.DB, store BackupAPIStore, jobID, snapID string) {
	t.Helper()
	const stored = "INBOX/9-9.eml"
	if _, err := database.ExecContext(ctx, `
		INSERT INTO backup_snapshot_items (backup_snapshot_id, relative_path, is_dir, size_bytes, state, metadata, file_sha256) VALUES
			($1, 'Work', TRUE, 0, 'AVAILABLE', NULL, NULL),
			($1, $2, FALSE, 10, 'AVAILABLE', $3::jsonb, $4)`, snapID, stored,
		`{"folder":"/INBOX","labels":["Work","\\Inbox"],"folder_labels":{"INBOX":"\\Inbox","Work":"Work"}}`, make([]byte, 32)); err != nil {
		t.Fatalf("insert Gmail message: %v", err)
	}
	defer func() {
		if _, err := database.ExecContext(ctx, `DELETE FROM backup_snapshot_items WHERE backup_snapshot_id = $1 AND relative_path IN ('Work', $2)`, snapID, stored); err != nil {
			t.Fatalf("delete Gmail message: %v", err)
		}
	}()

	children, err := store.ListBackupSnapshotChildrenContext(ctx, jobID, snapID, "Work")
	if err != nil {
		t.Fatalf("ListBackupSnapshotChildrenContext: %v", err)
	}
	if len(children) != 1 || children[0].RelativePath != stored || children[0].Name != "9-9.eml" {
		t.Fatalf("children of Work = %+v, want %s", children, stored)
	}

	items, err := listRestorePreviewItemsContext(ctx, database, &RestorePreview{BackupSnapshotID: snapID, BackupJobID: jobID, SelectedPaths: StringArray{"Work"}})
	if err != nil {
		t.Fatalf("listRestorePreviewItemsContext: %v", err)
	}
	if len(items) != 2 || items[0].RelativePath != "Work" || items[1].RelativePath != stored {
		t.Fatalf("items of Work = %+v, want the folder and %s", items, stored)
	}

	for selected, want := range map[string][]string{"Work": {"Work"}, stored: {"INBOX", "Work"}} {
		folders, err := listBackupSnapshotMailFoldersContext(ctx, database, jobID, snapID, []string{selected})
		if err != nil {
			t.Fatalf("listBackupSnapshotMailFoldersContext: %v", err)
		}
		if !slices.Equal(folders, want) {
			t.Fatalf("folders of %q = %q, want %q", selected, folders, want)
		}
	}
}
