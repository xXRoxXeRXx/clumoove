package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"backend/internal/dbtest"
)

func TestMigrationStore_GetMigrationMailFolderReportDelegation(t *testing.T) {
	database, drv := openRecordingDB(t)
	drv.queryColumns = []string{"folder", "found", "transferred", "skipped", "failed"}
	drv.queryRow = []driver.Value{"/INBOX", int64(5), int64(3), int64(1), int64(1)}
	store := NewMigrationStore(database)

	report, err := store.GetMigrationMailFolderReportContext(context.Background(), "mig-1")
	if err != nil {
		t.Fatalf("GetMigrationMailFolderReportContext: %v", err)
	}
	if len(report) != 1 {
		t.Fatalf("report len = %d, want 1", len(report))
	}
	if report[0] != (MailFolderReport{Folder: "/INBOX", Found: 5, Transferred: 3, Skipped: 1, Failed: 1}) {
		t.Fatalf("report[0] = %+v", report[0])
	}
	if len(drv.statements) != 1 || !strings.Contains(drv.statements[0].query, "resource_type = 'mails'") {
		t.Fatalf("unexpected query: %+v", drv.statements)
	}
}

func TestGetMigrationMailFolderReportContext_Postgres(t *testing.T) {
	dsn := dbtest.New(t)
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	ctx := context.Background()

	var userID string
	if err := database.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, display_name) VALUES ('report@example.test', 'hash', 'Report') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var migID string
	err = database.QueryRowContext(ctx, `
		INSERT INTO migrations (user_id, source_provider, target_provider, source_url, source_username, source_password_encrypted, target_url, target_username, target_password_encrypted, status)
		VALUES ($1, 'imap', 'imap', 'imaps://src.example.test:993', 'a', 'enc', 'imaps://tgt.example.test:993', 'b', 'enc', 'COMPLETED_WITH_ERRORS')
		RETURNING id
	`, userID).Scan(&migID)
	if err != nil {
		t.Fatalf("insert migration: %v", err)
	}

	insertTask := func(path, status, metadata string) {
		t.Helper()
		_, err := database.ExecContext(ctx, `
			INSERT INTO tasks (migration_id, resource_type, file_path, file_size, status, metadata)
			VALUES ($1, 'mails', $2, 100, $3, $4::jsonb)
		`, migID, path, status, metadata)
		if err != nil {
			t.Fatalf("insert task %s: %v", path, err)
		}
	}

	// /EmptyFolder has only a mkdir task -> 0/0/0/0
	insertTask("/EmptyFolder", "COMPLETED", `{"action":"mkdir"}`)
	// /INBOX: 1 completed, 1 skipped, 1 failed -> found=3, transferred=1, skipped=1, failed=1
	insertTask("/INBOX/1:1", "COMPLETED", `{"custom_props":{"imap_folder":"/INBOX"}}`)
	insertTask("/INBOX/1:2", "SKIPPED", `{"custom_props":{"imap_folder":"/INBOX"}}`)
	insertTask("/INBOX/1:3", "FAILED", `{"custom_props":{"imap_folder":"/INBOX"}}`)
	// /Sent: 2 completed -> found=2, transferred=2, skipped=0, failed=0
	insertTask("/Sent/2:1", "COMPLETED", `{"custom_props":{"imap_folder":"/Sent"}}`)
	insertTask("/Sent/2:2", "COMPLETED", `{"custom_props":{"imap_folder":"/Sent"}}`)

	// One Gmail message with two labels counts in both folders.
	insertTask("/__gmail__/7", "COMPLETED", `{"custom_props":{"imap_folder":"/Sent","mail_source_folders_json":"[\"/Sent\",\"/Work\"]"}}`)

	store := NewMigrationStore(database)
	report, err := store.GetMigrationMailFolderReportContext(ctx, migID)
	if err != nil {
		t.Fatalf("GetMigrationMailFolderReportContext: %v", err)
	}

	want := []MailFolderReport{
		{Folder: "/EmptyFolder", Found: 0, Transferred: 0, Skipped: 0, Failed: 0},
		{Folder: "/INBOX", Found: 3, Transferred: 1, Skipped: 1, Failed: 1},
		{Folder: "/Sent", Found: 3, Transferred: 3, Skipped: 0, Failed: 0},
		{Folder: "/Work", Found: 1, Transferred: 1, Skipped: 0, Failed: 0},
	}
	if len(report) != len(want) {
		t.Fatalf("report = %+v, want %+v", report, want)
	}
	for i := range want {
		if report[i] != want[i] {
			t.Fatalf("report[%d] = %+v, want %+v", i, report[i], want[i])
		}
	}
}
