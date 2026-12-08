package processor

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/storage"
)

func TestOutlookContactsMigrationTransfersVCardOverwritesOnConflictAndLogsDropped(t *testing.T) {
	contactPayload := map[string]any{
		"id":          "contact-42",
		"displayName": "Ada Lovelace",
		"givenName":   "Ada",
		"surname":     "Lovelace",
		"emailAddresses": []map[string]any{
			{"address": "ada@example.org"},
		},
		"mobilePhone": "+44 7700 900123",
		"companyName": "Analytical Engines",
		"jobTitle":    "Mathematician",
		"manager":     "Charles Babbage",
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/contactFolders/work/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{contactPayload}})
		case "/v1.0/me/contactFolders/work/contacts/contact-42":
			_ = json.NewEncoder(w).Encode(contactPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	src, err := storage.NewOneDriveTestProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider: %v", err)
	}
	defer src.Close()

	ctx := context.Background()
	listed, err := src.GetDirectoryListing(ctx, "contacts", "/work")
	if err != nil {
		t.Fatalf("GetDirectoryListing(contacts): %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("got %d listed contacts, want 1", len(listed))
	}
	metaJSON, err := json.Marshal(listed[0].Metadata)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}

	// Pre-populate an existing contact at the target with a SKIP migration conflict strategy
	// to prove that contacts ALWAYS overwrite on conflict.
	h := newTransferHarness(nil, "onedrive", "nextcloud")
	h.mig.ConflictStrategy = "SKIP"
	h.task.ResourceType = "contacts"
	h.task.FilePath = listed[0].Path
	h.task.FileSize = listed[0].Size
	h.task.Metadata = metaJSON
	h.tgt.files[listed[0].Path] = []byte("OLD STALE VCARD")

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	if err := h.proc.executeMigrationTransfer(ctx, func() {}, h.mig, h.task, src, h.tgt, nil); err != nil {
		t.Fatalf("executeMigrationTransfer(contacts): %v", err)
	}

	if h.task.Status != "COMPLETED" {
		t.Fatalf("task status = %q, want COMPLETED", h.task.Status)
	}
	if !h.task.ChecksumVerified || h.task.WorkerHash.String != "DYNAMIC" {
		t.Errorf("expected ChecksumVerified=true and WorkerHash=DYNAMIC, got verified=%v hash=%q", h.task.ChecksumVerified, h.task.WorkerHash.String)
	}

	// Existing target contact must have been overwritten with the new vCard (never left stale).
	uploaded := string(h.tgt.files[listed[0].Path])
	if uploaded == "OLD STALE VCARD" {
		t.Fatalf("existing target contact was not overwritten on conflict")
	}
	for _, want := range []string{
		"BEGIN:VCARD\r\nVERSION:3.0\r\n",
		"UID:contact-42\r\n",
		"FN:Ada Lovelace\r\n",
		"EMAIL;TYPE=INTERNET:ada@example.org\r\n",
		"TEL;TYPE=CELL:+44 7700 900123\r\n",
		"ORG:Analytical Engines\r\n",
		"TITLE:Mathematician\r\n",
		"END:VCARD\r\n",
	} {
		if !strings.Contains(uploaded, want) {
			t.Errorf("uploaded vCard missing %q:\n%s", want, uploaded)
		}
	}
	if strings.Contains(uploaded, "Charles Babbage") {
		t.Errorf("unmappable manager value leaked into uploaded vCard:\n%s", uploaded)
	}

	// Verify job log recorded the dropped unmappable property.
	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "[OUTLOOK_MAPPING]") || !strings.Contains(logOutput, "manager") {
		t.Errorf("expected dropped property job-log entry for manager, got:\n%s", logOutput)
	}
	if strings.Contains(logOutput, "outlook_contact_properties_dropped") {
		t.Errorf("storage debug log with contact path should not be emitted above DEBUG, got:\n%s", logOutput)
	}
}
