package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

type memMailMigrationStore struct {
	mu          sync.Mutex
	mig         *db.Migration
	tasks       []*db.Task
	indexErrors []db.IndexingErrorInput
}

func (s *memMailMigrationStore) GetMigration(id string) (*db.Migration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.mig
	return &cp, nil
}
func (s *memMailMigrationStore) GetMigrationContext(_ context.Context, id string) (*db.Migration, error) {
	return s.GetMigration(id)
}
func (s *memMailMigrationStore) GetMigrationOwnerID(string) (string, error) { return "user-1", nil }
func (s *memMailMigrationStore) RenewMigrationIndexingLease(context.Context, string, int64, time.Duration) (bool, error) {
	return true, nil
}
func (s *memMailMigrationStore) MigrationIndexedTaskKeys(string) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make(map[string]bool)
	for _, t := range s.tasks {
		if t.IsDirectory() {
			keys["dir:"+t.ResourceType+":"+t.FilePath] = true
		} else {
			keys[t.ResourceType+":"+t.FilePath] = true
		}
	}
	return keys, nil
}
func (s *memMailMigrationStore) CreateMigrationTaskWhileIndexingClaim(t *db.Task, _ int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *t
	cp.ID = "task-" + string(rune('a'+len(s.tasks)))
	s.tasks = append(s.tasks, &cp)
	return cp.ID, nil
}
func (s *memMailMigrationStore) BulkCreateMigrationTasksWhileIndexing(_ context.Context, _ string, tasks []*db.Task) (bool, error) {
	for _, t := range tasks {
		_, _ = s.CreateMigrationTaskWhileIndexingClaim(t, 0)
	}
	return true, nil
}
func (s *memMailMigrationStore) BulkCreateMigrationTasksWhileIndexingClaim(_ context.Context, _ string, gen int64, tasks []*db.Task) (bool, error) {
	for _, t := range tasks {
		_, _ = s.CreateMigrationTaskWhileIndexingClaim(t, gen)
	}
	return true, nil
}
func (s *memMailMigrationStore) RecordIndexingErrors(_ context.Context, _ string, errs []db.IndexingErrorInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexErrors = append(s.indexErrors, errs...)
	return nil
}
func (s *memMailMigrationStore) MigrationTaskTotals(string) (int, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var totalBytes int64
	for _, t := range s.tasks {
		totalBytes += t.FileSize
	}
	return len(s.tasks), totalBytes, nil
}
func (s *memMailMigrationStore) UpdateMigrationTotalsWhileIndexingClaim(_ string, _ int64, totalFiles int, totalBytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.TotalFiles = totalFiles
	s.mig.TotalBytes = totalBytes
	return nil
}
func (s *memMailMigrationStore) TransitionMigrationIndexingToCompletedClaim(string, int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "COMPLETED"
	s.mig.DiscoveryComplete = true
	return nil
}
func (s *memMailMigrationStore) TransitionMigrationIndexingToRunningClaim(string, int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "RUNNING"
	s.mig.DiscoveryComplete = true
	return nil
}
func (s *memMailMigrationStore) FailMigrationWhileIndexingClaim(_ string, _ int64, errMsg *string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "FAILED"
	if errMsg != nil {
		s.mig.ErrorMessage = sql.NullString{String: *errMsg, Valid: true}
	}
	return true, nil
}
func (s *memMailMigrationStore) PauseMigrationForRateLimit(_ context.Context, _ string, resumeAfter time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "WAITING_RATE_LIMIT"
	s.mig.ResumeAfter = sql.NullTime{Time: resumeAfter, Valid: true}
	s.mig.ErrorMessage = sql.NullString{}
	return true, nil
}
func (s *memMailMigrationStore) ReconcileMigrationProgress(string) error { return nil }
func (s *memMailMigrationStore) TokenSink(string, string) db.OAuthReauthSink {
	return nil
}

func TestIndexerIndexesSelectedMailFoldersReadOnly(t *testing.T) {
	raw1 := []byte("Message-ID: <m1@example.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Hello\r\n\r\nBody 1\r\n")
	raw2 := []byte("Message-ID: <m2@example.test>\r\nDate: Mon, 02 Mar 2026 10:00:00 +0000\r\nFrom: b@example.test\r\nSubject: Nested\r\n\r\nBody 2\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 10,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Seen`}, InternalDate: time.Date(2026, 3, 2, 9, 1, 0, 0, time.UTC), Body: raw1},
				},
			},
			{
				Name:        "Work",
				Delimiter:   '/',
				UIDValidity: 20,
				Attrs:       []string{`\HasChildren`},
			},
			{
				Name:        "Work/Projects",
				Delimiter:   '/',
				UIDValidity: 21,
				Messages: []imaptest.Message{
					{UID: 5, Flags: []string{`\Flagged`, `$Urgent`}, InternalDate: time.Date(2026, 3, 2, 10, 1, 0, 0, time.UTC), Body: raw2},
				},
			},
			{
				Name:        "Work/EmptySub",
				Delimiter:   '/',
				UIDValidity: 22,
			},
		},
	})

	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("EncryptForDomain: %v", err)
	}

	store := &memMailMigrationStore{
		mig: &db.Migration{
			ID:                      "mig-mail-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX", "/Work"},
		},
	}

	idx, err := NewIndexer(Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	idx.Start(context.Background(), "mig-mail-1")

	if store.mig.Status != "RUNNING" {
		t.Fatalf("migration status = %q (err=%v), want RUNNING", store.mig.Status, store.mig.ErrorMessage)
	}

	var mkdirCount, msgCount int
	for _, task := range store.tasks {
		if task.ResourceType != "mails" {
			t.Fatalf("unexpected resource type %q", task.ResourceType)
		}
		if task.IsDirectory() {
			mkdirCount++
		} else {
			msgCount++
			var meta storage.FileMetadata
			if err := json.Unmarshal(task.Metadata, &meta); err != nil {
				t.Fatalf("unmarshal task metadata: %v", err)
			}
			if meta.CustomProps["mail_fingerprint"] == "" {
				t.Fatalf("task %s missing mail_fingerprint", task.FilePath)
			}
		}
	}
	if msgCount != 2 {
		t.Fatalf("indexed mail messages = %d, want 2", msgCount)
	}
	if mkdirCount < 3 {
		t.Fatalf("indexed mail mkdir tasks = %d, want >= 3 (/Work, /Work/Projects, /Work/EmptySub)", mkdirCount)
	}
	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands during indexing: %v", srcSrv.MutatingCommands())
	}
}

type failingMailIndexSource struct {
	listErr error
}

func (f *failingMailIndexSource) Close() error                       { return nil }
func (f *failingMailIndexSource) Connect(context.Context) (bool, error) { return true, nil }
func (f *failingMailIndexSource) InspectResource(context.Context, string, string) (storage.CloudResource, error) {
	return storage.CloudResource{}, nil
}
func (f *failingMailIndexSource) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, nil
}
func (f *failingMailIndexSource) ListMailMessages(context.Context, string) ([]storage.MailMessage, error) {
	return nil, f.listErr
}
func (f *failingMailIndexSource) StreamMailMessage(context.Context, string, uint32, uint32) (io.ReadCloser, error) {
	return nil, nil
}

func TestIndexerPropagatesIMAPRateLimitToWaitingRateLimit(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("EncryptWithDomain: %v", err)
	}

	store := &memMailMigrationStore{
		mig: &db.Migration{
			ID:                      "mig-mail-rl",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:993",
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	before := time.Now().UTC()
	idx, err := NewIndexer(Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (IndexSource, error) {
			return &failingMailIndexSource{
				listErr: fmt.Errorf("%w: %w", storage.ErrIMAPRateLimit, &storage.RetryAfterError{After: 20 * time.Minute}),
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	idx.Start(context.Background(), "mig-mail-rl")

	if store.mig.Status != "WAITING_RATE_LIMIT" {
		t.Fatalf("migration status = %q (err=%v), want WAITING_RATE_LIMIT", store.mig.Status, store.mig.ErrorMessage)
	}
	if !store.mig.ResumeAfter.Valid {
		t.Fatal("expected ResumeAfter to be set")
	}
	if store.mig.ResumeAfter.Time.Before(before.Add(19 * time.Minute)) {
		t.Fatalf("ResumeAfter = %v, want at least 19m after %v", store.mig.ResumeAfter.Time, before)
	}
	if len(store.indexErrors) != 0 {
		t.Fatalf("expected no folder-skip index errors on rate limit, got %+v", store.indexErrors)
	}
}

func TestIndexerPropagatesIMAPAuthErrorToFailedWithCode(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("EncryptWithDomain: %v", err)
	}

	store := &memMailMigrationStore{
		mig: &db.Migration{
			ID:                      "mig-mail-auth",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:993",
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, err := NewIndexer(Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (IndexSource, error) {
			return &failingMailIndexSource{listErr: storage.ErrIMAPAuth}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	idx.Start(context.Background(), "mig-mail-auth")

	if store.mig.Status != "FAILED" {
		t.Fatalf("migration status = %q, want FAILED", store.mig.Status)
	}
	if store.mig.ErrorMessage.String != "IMAP_AUTH_FAILED" {
		t.Fatalf("migration error = %q, want IMAP_AUTH_FAILED", store.mig.ErrorMessage.String)
	}
	if len(store.indexErrors) != 0 {
		t.Fatalf("expected no folder-skip index errors on auth failure, got %+v", store.indexErrors)
	}
}
