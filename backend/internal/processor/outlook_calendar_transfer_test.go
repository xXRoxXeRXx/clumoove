package processor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"backend/internal/db"
	"backend/internal/storage"
)

type fakeCalendarTarget struct {
	mu      sync.Mutex
	entries map[string]string
	deleted []string
}

func (f *fakeCalendarTarget) Connect(context.Context) (bool, error) { return true, nil }
func (f *fakeCalendarTarget) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, nil
}
func (f *fakeCalendarTarget) InspectResource(context.Context, string, string) (storage.CloudResource, error) {
	return storage.CloudResource{}, storage.ErrNotFound
}
func (f *fakeCalendarTarget) StreamDownload(context.Context, string, string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (f *fakeCalendarTarget) StreamUpload(_ context.Context, _, filePath string, stream io.Reader, _ int64) error {
	b, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entries == nil {
		f.entries = make(map[string]string)
	}
	f.entries[filePath] = string(b)
	return nil
}
func (f *fakeCalendarTarget) StreamUploadChunked(ctx context.Context, rt, filePath string, stream io.Reader, size int64, _ chan<- int64) error {
	return f.StreamUpload(ctx, rt, filePath, stream, size)
}
func (f *fakeCalendarTarget) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.entries[filePath]
	return ok, int64(len(v)), nil
}
func (f *fakeCalendarTarget) DeleteFile(_ context.Context, _, filePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, filePath)
	delete(f.entries, filePath)
	return nil
}
func (f *fakeCalendarTarget) GetFileHash(context.Context, string, string) (string, error) {
	return "", storage.ErrHashNotSupported
}
func (f *fakeCalendarTarget) CreateParentDirectories(context.Context, string, string) error {
	return nil
}
func (f *fakeCalendarTarget) CreateDirectory(context.Context, string, string) error { return nil }
func (f *fakeCalendarTarget) RenameFile(context.Context, string, string, string) error {
	return nil
}
func (f *fakeCalendarTarget) SupportsAtomicRename() bool { return true }
func (f *fakeCalendarTarget) VerificationMode() storage.VerificationMode {
	return storage.VerificationSizeOnly
}

func TestOutlookCalendarTransferLogsWarningsAndOverwritesOnConflict(t *testing.T) {
	eventPayload := map[string]any{
		"id":                   "evt-1",
		"iCalUId":              "outlook-uid-1",
		"subject":              "Architecture Review",
		"body":                 map[string]string{"contentType": "html", "content": "<p>Review <b>spec</b></p>"},
		"start":                map[string]string{"dateTime": "2026-06-15T10:00:00.0000000", "timeZone": "UTC"},
		"end":                  map[string]string{"dateTime": "2026-06-15T11:00:00.0000000", "timeZone": "UTC"},
		"isAllDay":             false,
		"isOnlineMeeting":      true,
		"hasAttachments":       true,
		"lastModifiedDateTime": "2026-06-01T08:00:00Z",
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "mail": "ada@contoso.test"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cal-1", "name": "Calendar", "isDefaultCalendar": true,
				"owner": map[string]string{"name": "Ada", "address": "ada@contoso.test"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []map[string]any{eventPayload}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-1/events/evt-1":
			_ = json.NewEncoder(w).Encode(eventPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	source, err := storage.NewOneDriveTestProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider: %v", err)
	}

	listed, err := source.GetDirectoryListing(context.Background(), "calendars", "/cal-1")
	if err != nil || len(listed) != 1 {
		t.Fatalf("list outlook events: items=%d err=%v", len(listed), err)
	}

	// Pre-populate target with an existing event to verify overwrite-on-conflict
	// even when the migration's conflict strategy is SKIP.
	target := &fakeCalendarTarget{
		entries: map[string]string{
			"/cal-1/evt-1.ics": "BEGIN:VCALENDAR\r\nSUMMARY:Stale\r\nEND:VCALENDAR\r\n",
		},
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	fakeDB := sql.OpenDB(boxNoopSQLConnector{})
	defer fakeDB.Close()
	proc, err := NewProcessor(Config{
		Migrations:    db.NewMigrationStore(fakeDB),
		Tasks:         db.NewTaskStore(fakeDB),
		Syncs:         db.NewSyncStore(fakeDB),
		AuditLog:      db.NewAuditStore(fakeDB),
		WorkerID:      "w-outlook-cal-test",
		SecretKey:     "test-secret",
		MaxThreads:    1,
		ProviderSlots: make(chan struct{}, 1),
	})
	if err != nil {
		t.Fatalf("NewProcessor: %v", err)
	}

	mig := &db.Migration{
		ID:               "mig-cal-1",
		SourceProvider:   "onedrive",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "SKIP",
		TargetDir:        "/",
	}
	task := &db.Task{
		ID:           "task-cal-1",
		MigrationID:  mig.ID,
		ResourceType: "calendars",
		FilePath:     listed[0].Path,
		FileSize:     listed[0].Size,
		ClaimEpoch:   1,
	}

	err = proc.executeMigrationTransfer(context.Background(), func() {}, mig, task, source, target, nil)
	if err != nil {
		t.Fatalf("executeMigrationTransfer: %v", err)
	}
	if task.Status != "COMPLETED" {
		t.Fatalf("task.Status = %q, want COMPLETED", task.Status)
	}

	// Verify overwrite-on-conflict deleted the stale event and uploaded the new ICS.
	if len(target.deleted) != 1 || target.deleted[0] != "/cal-1/evt-1.ics" {
		t.Fatalf("expected existing calendar event to be deleted for overwrite, deleted=%v", target.deleted)
	}
	uploaded := target.entries["/cal-1/evt-1.ics"]
	if !strings.Contains(uploaded, "UID:outlook-uid-1\r\n") || !strings.Contains(uploaded, "SUMMARY:Architecture Review\r\n") {
		t.Fatalf("unexpected uploaded ICS:\n%s", uploaded)
	}

	// Verify unmappable properties were recorded in the job log.
	logOutput := logBuf.String()
	for _, want := range []string{"mig-cal-1", "onlineMeeting", "attachments", "body.html"} {
		if !strings.Contains(logOutput, want) {
			t.Errorf("expected job log to contain %q, got:\n%s", want, logOutput)
		}
	}
}
