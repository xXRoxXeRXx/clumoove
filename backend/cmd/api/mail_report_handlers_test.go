package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"backend/internal/db"
)

type fakeMailReportMigrationStore struct {
	*fakeMigrationStore
	resourceStats *db.MigrationResourceStats
	folderReport  []db.MailFolderReport
	failedTasks   []db.Task
	indexingErrs  []db.IndexingError
	folderCalls   int
}

func (f *fakeMailReportMigrationStore) GetActiveTaskPaths(context.Context, string) ([]string, error) {
	return nil, nil
}

func (f *fakeMailReportMigrationStore) GetMigrationResourceStats(id string) (*db.MigrationResourceStats, error) {
	if id != "mig-mail-1" || f.resourceStats == nil {
		return &db.MigrationResourceStats{}, nil
	}
	return f.resourceStats, nil
}

func (f *fakeMailReportMigrationStore) GetMigrationMailFolderReportContext(context.Context, string) ([]db.MailFolderReport, error) {
	f.folderCalls++
	return f.folderReport, nil
}

func (f *fakeMailReportMigrationStore) GetFailedTasksForReport(string) ([]db.Task, error) {
	return f.failedTasks, nil
}

func (f *fakeMailReportMigrationStore) GetIndexingErrorsForReport(string) ([]db.IndexingError, error) {
	return f.indexingErrs, nil
}

func TestMigrationDetailAndCSVIncludePerFolderMailReport(t *testing.T) {
	base := newFakeMigrationStore()
	base.migrations["mig-mail-1"] = db.Migration{
		ID:             "mig-mail-1",
		UserID:         sql.NullString{String: "user-1", Valid: true},
		SourceProvider: "imap",
		TargetProvider: "imap",
		Status:         "COMPLETED_WITH_ERRORS",
		TotalFiles:     8,
		ProcessedFiles: 8,
		SkippedFiles:   2,
		FailedFiles:    1,
	}
	base.migrations["mig-files-1"] = db.Migration{
		ID:             "mig-files-1",
		UserID:         sql.NullString{String: "user-1", Valid: true},
		SourceProvider: "nextcloud",
		TargetProvider: "nextcloud",
		Status:         "COMPLETED",
	}

	store := &fakeMailReportMigrationStore{
		fakeMigrationStore: base,
		resourceStats: &db.MigrationResourceStats{
			Mails: db.ResourceStats{Total: 8, Processed: 5, Skipped: 2, Failed: 1},
		},
		folderReport: []db.MailFolderReport{
			{Folder: "/Archive", Found: 3, Transferred: 2, Skipped: 1, Failed: 0},
			{Folder: "/INBOX", Found: 5, Transferred: 3, Skipped: 1, Failed: 1},
		},
		failedTasks: []db.Task{
			{
				ResourceType: "mails",
				FilePath:     "/INBOX/1:42",
				FileSize:     2048,
				Attempts:     1,
				ErrorMessage: sql.NullString{String: "IMAP_CONTENT_MISMATCH", Valid: true},
				Metadata:     json.RawMessage(`{"custom_props":{"imap_folder":"/INBOX","mail_subject":"Broken"}}`),
			},
		},
	}

	api := newMigrationAPI(migrationDependencies{store: store})

	t.Run("detail endpoint includes per-folder report for mail migration", func(t *testing.T) {
		rec := serveMigrationStoreAPI(api, http.MethodGet, "/api/migration/mig-mail-1", "user-1", "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			MailFolderReport []db.MailFolderReport `json:"mail_folder_report"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(body.MailFolderReport) != 2 {
			t.Fatalf("mail_folder_report len = %d, want 2 (body=%s)", len(body.MailFolderReport), rec.Body.String())
		}
		if body.MailFolderReport[0] != (db.MailFolderReport{Folder: "/Archive", Found: 3, Transferred: 2, Skipped: 1, Failed: 0}) {
			t.Fatalf("folder[0] = %+v", body.MailFolderReport[0])
		}
		if body.MailFolderReport[1] != (db.MailFolderReport{Folder: "/INBOX", Found: 5, Transferred: 3, Skipped: 1, Failed: 1}) {
			t.Fatalf("folder[1] = %+v", body.MailFolderReport[1])
		}
	})

	t.Run("detail endpoint omits per-folder mail report for non-mail migration", func(t *testing.T) {
		callsBefore := store.folderCalls
		rec := serveMigrationStoreAPI(api, http.MethodGet, "/api/migration/mig-files-1", "user-1", "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if store.folderCalls != callsBefore {
			t.Fatalf("expected GetMigrationMailFolderReportContext not to be called for non-mail migration")
		}
		if strings.Contains(rec.Body.String(), "mail_folder_report") {
			t.Fatalf("unexpected mail_folder_report in non-mail migration detail: %s", rec.Body.String())
		}
	})

	t.Run("CSV report includes per-folder summary and failed tasks for mail migration", func(t *testing.T) {
		rec := serveMigrationStoreAPI(api, http.MethodGet, "/api/migration/mig-mail-1/report", "user-1", "")

		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv" {
			t.Fatalf("report = %d ct=%s body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		csvBody := rec.Body.String()
		for _, want := range []string{
			"Folder,Found,Transferred,Skipped,Failed",
			"/Archive,3,2,1,0",
			"/INBOX,5,3,1,1",
			"Folder,Subject,Size (Bytes),Retries,Error Message",
			"/INBOX,Broken,2048,1,IMAP_CONTENT_MISMATCH",
		} {
			if !strings.Contains(csvBody, want) {
				t.Fatalf("CSV report missing %q:\n%s", want, csvBody)
			}
		}
	})
}
