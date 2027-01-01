package processor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/indexer"
	"backend/internal/queue"
	"backend/internal/storage"
)

// memMailWorkflowStore is an in-memory persistence harness implementing both
// indexer.MigrationStore and processor.MigrationStore/TaskStore so end-to-end
// mailbox-to-mailbox workflows can run deterministically against imaptest.Server.
type memMailWorkflowStore struct {
	mu                 sync.Mutex
	mig                *db.Migration
	tasks              []*db.Task
	failNextCompletion bool
	failedJobReason    string
}

func (s *memMailWorkflowStore) GetMigration(string) (*db.Migration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.mig
	return &cp, nil
}
func (s *memMailWorkflowStore) GetMigrationContext(_ context.Context, id string) (*db.Migration, error) {
	return s.GetMigration(id)
}
func (s *memMailWorkflowStore) GetMigrationOwnerID(string) (string, error) { return "user-1", nil }
func (s *memMailWorkflowStore) RenewMigrationIndexingLease(context.Context, string, int64, time.Duration) (bool, error) {
	return true, nil
}
func (s *memMailWorkflowStore) MigrationIndexedTaskKeys(string) (map[string]bool, error) {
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
func (s *memMailWorkflowStore) CreateMigrationTaskWhileIndexingClaim(t *db.Task, _ int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *t
	cp.ID = "task-" + string(rune('a'+len(s.tasks)))
	cp.ClaimEpoch = 1
	s.tasks = append(s.tasks, &cp)
	return cp.ID, nil
}
func (s *memMailWorkflowStore) BulkCreateMigrationTasksWhileIndexing(_ context.Context, _ string, tasks []*db.Task) (bool, error) {
	for _, t := range tasks {
		_, _ = s.CreateMigrationTaskWhileIndexingClaim(t, 0)
	}
	return true, nil
}
func (s *memMailWorkflowStore) BulkCreateMigrationTasksWhileIndexingClaim(_ context.Context, _ string, gen int64, tasks []*db.Task) (bool, error) {
	for _, t := range tasks {
		_, _ = s.CreateMigrationTaskWhileIndexingClaim(t, gen)
	}
	return true, nil
}
func (s *memMailWorkflowStore) RecordIndexingErrors(context.Context, string, []db.IndexingErrorInput) error {
	return nil
}
func (s *memMailWorkflowStore) MigrationTaskTotals(string) (int, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var totalBytes int64
	for _, t := range s.tasks {
		totalBytes += t.FileSize
	}
	return len(s.tasks), totalBytes, nil
}
func (s *memMailWorkflowStore) UpdateMigrationTotalsWhileIndexingClaim(_ string, _ int64, totalFiles int, totalBytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.TotalFiles = totalFiles
	s.mig.TotalBytes = totalBytes
	return nil
}
func (s *memMailWorkflowStore) TransitionMigrationIndexingToCompletedClaim(string, int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "COMPLETED"
	s.mig.DiscoveryComplete = true
	return nil
}
func (s *memMailWorkflowStore) TransitionMigrationIndexingToRunningClaim(string, int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "RUNNING"
	s.mig.DiscoveryComplete = true
	return nil
}
func (s *memMailWorkflowStore) FailMigrationWhileIndexingClaim(_ string, _ int64, errMsg *string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "FAILED"
	if errMsg != nil {
		s.mig.ErrorMessage = sql.NullString{String: *errMsg, Valid: true}
	}
	return true, nil
}
func (s *memMailWorkflowStore) ReconcileMigrationProgress(string) error         { return nil }
func (s *memMailWorkflowStore) TokenSink(string, string) db.OAuthReauthSink     { return nil }
func (s *memMailWorkflowStore) PauseMigrationForConnectionLoss(context.Context, string) (bool, error) {
	return true, nil
}
func (s *memMailWorkflowStore) PauseMigrationForRateLimit(_ context.Context, _ string, resumeAfter time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mig.Status != "RUNNING" && s.mig.Status != "INDEXING" && s.mig.Status != "WAITING_RATE_LIMIT" {
		return false, nil
	}
	s.mig.Status = "WAITING_RATE_LIMIT"
	if !s.mig.ResumeAfter.Valid || resumeAfter.After(s.mig.ResumeAfter.Time) {
		s.mig.ResumeAfter = sql.NullTime{Time: resumeAfter.UTC(), Valid: true}
	}
	return true, nil
}
func (s *memMailWorkflowStore) AddLiveBytes(context.Context, string, int64) error { return nil }
func (s *memMailWorkflowStore) ResetLiveBytes(context.Context, string) error      { return nil }
func (s *memMailWorkflowStore) UpdateMigrationTaskAndProgress(_ context.Context, t *db.Task, filesDelta int, bytesDelta int64, skippedDelta, failedDelta int, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNextCompletion && t.Status == "COMPLETED" {
		s.failNextCompletion = false
		return errors.New("simulated crash before recording completion")
	}
	for i, existing := range s.tasks {
		if existing.ID == t.ID {
			cp := *t
			s.tasks[i] = &cp
			break
		}
	}
	s.mig.ProcessedFiles += filesDelta
	s.mig.ProcessedBytes += bytesDelta
	s.mig.SkippedFiles += skippedDelta
	s.mig.FailedFiles += failedDelta
	return nil
}
func (s *memMailWorkflowStore) FailMigrationForAuthentication(_ context.Context, t *db.Task, errMsg string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mig.Status = "FAILED"
	s.mig.ErrorMessage = sql.NullString{String: errMsg, Valid: true}
	s.failedJobReason = errMsg
	for i, existing := range s.tasks {
		if existing.ID == t.ID {
			cp := *t
			cp.Status = "FAILED"
			cp.ErrorMessage = sql.NullString{String: errMsg, Valid: true}
			s.tasks[i] = &cp
		} else if existing.Status == "PENDING" {
			existing.Status = "CANCELLED"
		}
	}
	return true, nil
}

// TaskStore methods
func (s *memMailWorkflowStore) GetTask(_ context.Context, id string) (*db.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.ID == id {
			cp := *t
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (s *memMailWorkflowStore) UpdateClaimedTaskStatus(_ context.Context, t *db.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.tasks {
		if existing.ID == t.ID {
			cp := *t
			s.tasks[i] = &cp
			return nil
		}
	}
	return sql.ErrNoRows
}
func (s *memMailWorkflowStore) TransitionClaimedTask(_ context.Context, lease db.Lease, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.tasks {
		if existing.ID == lease.ID {
			existing.Status = status
			return nil
		}
	}
	return sql.ErrNoRows
}
func (s *memMailWorkflowStore) UpdateClaimedTaskResolvedTargetPath(_ context.Context, lease db.Lease, targetPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.tasks {
		if existing.ID == lease.ID {
			existing.ResolvedTargetPath = targetPath
			return nil
		}
	}
	return sql.ErrNoRows
}
func (s *memMailWorkflowStore) ReserveClaimedTaskTargetPath(context.Context, db.Lease, string) (bool, error) {
	return true, nil
}
func (s *memMailWorkflowStore) UpdateClaimedTaskMetadata(_ context.Context, lease db.Lease, metadata json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.tasks {
		if existing.ID == lease.ID {
			existing.Metadata = append([]byte(nil), metadata...)
			return nil
		}
	}
	return sql.ErrNoRows
}
func (s *memMailWorkflowStore) HeartbeatTaskClaim(context.Context, db.Lease) (bool, error) {
	return true, nil
}
func (s *memMailWorkflowStore) HeartbeatSyncTaskClaim(context.Context, db.Lease, int) (bool, error) {
	return true, nil
}
func (s *memMailWorkflowStore) DequeueTask(context.Context, string) (*db.DequeuedTask, error) {
	return nil, nil
}
func (s *memMailWorkflowStore) HasCompletedMailDuplicate(_ context.Context, migrationID, excludeTaskID, fingerprint string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.MigrationID == migrationID && t.ResourceType == "mails" && t.Status == "COMPLETED" && t.ID != excludeTaskID {
			var meta storage.FileMetadata
			if json.Unmarshal(t.Metadata, &meta) == nil && meta.CustomProps["mail_fingerprint"] == fingerprint {
				return true, nil
			}
		}
	}
	return false, nil
}

func newTestIMAPClientForServer(t *testing.T, srv *imaptest.Server, host, user, pass string) *storage.IMAPProvider {
	t.Helper()
	p, err := storage.NewIMAPProviderWithTransport(
		"imaps://"+host+":"+srv.Port(),
		user,
		pass,
		func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		},
		srv.CertPool(),
	)
	if err != nil {
		t.Fatalf("NewIMAPProviderWithTransport: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func runAllPendingMailTasks(t *testing.T, proc *Processor, store *memMailWorkflowStore, src, tgt *storage.IMAPProvider) {
	t.Helper()
	ctx := context.Background()
	for {
		store.mu.Lock()
		if store.mig.Status == "FAILED" || store.mig.Status == "CANCELLED" {
			store.mu.Unlock()
			return
		}
		var next *db.Task
		for _, task := range store.tasks {
			if task.Status == "PENDING" {
				cp := *task
				next = &cp
				break
			}
		}
		mig := *store.mig
		store.mu.Unlock()
		if next == nil {
			return
		}
		err := proc.executeMigrationTransfer(ctx, &mig, next, src, tgt, nil)
		if err != nil {
			proc.handleTaskFailure(ctx, &queue.Payload{
				MigrationID: mig.ID,
				TaskID:      next.ID,
				ClaimEpoch:  next.ClaimEpoch,
			}, err)
		}
	}
}

func TestMailMigrationEndToEndPreservesContentDatesFlagsKeywordsAndNeverMutatesSource(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	receivedAt := time.Date(2026, 2, 10, 14, 22, 0, 0, time.UTC)
	rawMsg := []byte("Message-ID: <invoice-1@example.test>\r\n" +
		"Date: Tue, 10 Feb 2026 14:20:00 +0000\r\n" +
		"From: Billing <billing@example.test>\r\n" +
		"Subject: Invoice #100\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; boundary=sig\r\n\r\n" +
		"--sig\r\nAttachment bytes here\r\n--sig--\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{
				Name:        "Work",
				Delimiter:   '/',
				UIDValidity: 2,
				Attrs:       []string{`\HasChildren`},
			},
			{
				Name:        "Work/Invoices",
				Delimiter:   '/',
				UIDValidity: 3,
				Messages: []imaptest.Message{
					{
						UID:          11,
						Flags:        []string{`\Answered`, `\Flagged`, `\Draft`, `$Finance`},
						InternalDate: receivedAt,
						Body:         rawMsg,
					},
				},
			},
		},
	})

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"tgt.example.test"},
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '.',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.'},
		},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-e2e-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			TargetURL:               "imaps://tgt.example.test:" + tgtSrv.Port(),
			TargetUsername:          "bob@example.test",
			TargetPasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/Work"},
		},
	}

	idx, err := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	idx.Start(context.Background(), store.mig.ID)

	proc, err := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	if err != nil {
		t.Fatalf("NewProcessor: %v", err)
	}

	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	// Target has Work.Invoices with exact message, date, flags, and keyword.
	mb, ok := tgtSrv.GetMailbox("Work.Invoices")
	if !ok || len(mb.Messages) != 1 {
		t.Fatalf("target Work.Invoices = (%+v, %v), want 1 message", mb, ok)
	}
	got := mb.Messages[0]
	if !bytes.Equal(got.Body, rawMsg) {
		t.Fatalf("message content was altered during migration")
	}
	if !got.InternalDate.Equal(receivedAt) {
		t.Fatalf("received date = %v, want %v", got.InternalDate, receivedAt)
	}
	for _, wantFlag := range []string{`\Answered`, `\Flagged`, `\Draft`, `$Finance`} {
		if !slices.Contains(got.Flags, wantFlag) {
			t.Fatalf("target flags %v missing %q", got.Flags, wantFlag)
		}
	}
	// Source was NEVER mutated.
	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srcSrv.MutatingCommands())
	}

	// Simulate UIDVALIDITY change on source + re-index: must skip without creating a duplicate!
	srcSrv.SetUIDValidity("Work/Invoices", 999)
	store.mig.Status = "INDEXING"
	store.mig.DiscoveryComplete = false
	store.mig.DiscoveryGeneration = 2
	idx.Start(context.Background(), store.mig.ID)
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	mb, _ = tgtSrv.GetMailbox("Work.Invoices")
	if len(mb.Messages) != 1 {
		t.Fatalf("after UIDVALIDITY change + re-index, target has %d messages, want 1", len(mb.Messages))
	}
	if store.mig.SkippedFiles != 1 {
		t.Fatalf("SkippedFiles = %d, want 1", store.mig.SkippedFiles)
	}
}

func TestMailMigrationCrashBetweenStoreAndRecordCreatesNoDuplicate(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	rawMsg := []byte("Message-ID: <crash-1@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: CrashTest\r\n\r\nHello\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{{UID: 1, Body: rawMsg}}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
	})

	store := &memMailWorkflowStore{
		failNextCompletion: true, // crash right after APPEND before recording COMPLETED
		mig: &db.Migration{
			ID:                      "mig-crash-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")

	// First attempt: stores on target, then fails before recording completion.
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)
	if mb, _ := tgtSrv.GetMailbox("INBOX"); len(mb.Messages) != 1 {
		t.Fatalf("expected 1 stored message after crash, got %d", len(mb.Messages))
	}

	// Simulate orphan/retry requeue of the task back to PENDING.
	store.tasks[0].Status = "PENDING"
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if mb, _ := tgtSrv.GetMailbox("INBOX"); len(mb.Messages) != 1 {
		t.Fatalf("after crash retry, target has %d messages, want 1 (no duplicate)", len(mb.Messages))
	}
	if store.tasks[0].Status != "SKIPPED" {
		t.Fatalf("retried task status = %q, want SKIPPED", store.tasks[0].Status)
	}
}

func TestMailMigrationRejectedMessageContinuesAndMailboxFullStopsJob(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	bigMsg := []byte("Message-ID: <big@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: Oversized Video\r\n\r\nREJECT_ME\r\n")
	okMsg := []byte("Message-ID: <ok@example.test>\r\nDate: Tue, 10 Feb 2026 14:21:00 +0000\r\nFrom: a@example.test\r\nSubject: Normal Mail\r\n\r\nOK_BODY\r\n")

	t.Run("rejected message fails alone with folder subject and reason while job continues", func(t *testing.T) {
		srcSrv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"src.example.test"},
			Users:       map[string]string{"alice@example.test": "secret"},
			Mailboxes: []imaptest.Mailbox{
				{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
					{UID: 1, Body: bigMsg},
					{UID: 2, Body: okMsg},
				}},
			},
		})
		tgtSrv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"tgt.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
			RejectMessageFunc: func(_ string, body []byte) (bool, string) {
				if bytes.Contains(body, []byte("REJECT_ME")) {
					return true, "Message exceeds size limit"
				}
				return false, ""
			},
		})
		store := &memMailWorkflowStore{
			mig: &db.Migration{
				ID:                      "mig-rej-1",
				UserID:                  sql.NullString{String: "user-1", Valid: true},
				SourceProvider:          "imap",
				TargetProvider:          "imap",
				SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
				SourceUsername:          "alice@example.test",
				SourcePasswordEncrypted: encPass,
				Status:                  "INDEXING",
				ConflictStrategy:        "SKIP",
				Threads:                 4,
				DiscoveryGeneration:     1,
				SelectedMails:           db.StringArray{"/INBOX"},
			},
		}
		idx, _ := indexer.NewIndexer(indexer.Config{
			Migrations:    store,
			EncryptionKey: encKey,
			Timeout:       time.Minute,
			SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
				return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, srcSrv.Addr())
				}, srcSrv.CertPool())
			},
		})
		idx.Start(context.Background(), store.mig.ID)

		proc, _ := NewProcessor(Config{
			Migrations:    store,
			Tasks:         store,
			WorkerID:      "worker-test",
			SecretKey:     encKey,
			MaxThreads:    4,
			ProviderSlots: make(chan struct{}, 4),
		})
		srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
		tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
		runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

		if store.mig.Status == "FAILED" {
			t.Fatalf("job should continue after single rejected message, got FAILED: %v", store.mig.ErrorMessage)
		}
		if store.mig.FailedFiles != 1 {
			t.Fatalf("FailedFiles = %d, want 1", store.mig.FailedFiles)
		}
		mb, _ := tgtSrv.GetMailbox("INBOX")
		if len(mb.Messages) != 1 || !bytes.Equal(mb.Messages[0].Body, okMsg) {
			t.Fatalf("expected normal message to be migrated despite earlier rejection")
		}
		var errMsg string
		for _, task := range store.tasks {
			if task.Status == "FAILED" {
				errMsg = task.ErrorMessage.String
			}
		}
		for _, want := range []string{"/INBOX", "Oversized Video", "Message exceeds size limit"} {
			if !strings.Contains(errMsg, want) {
				t.Fatalf("failed task error %q missing %q", errMsg, want)
			}
		}
	})

	t.Run("full target mailbox stops the entire job with IMAP_MAILBOX_FULL", func(t *testing.T) {
		srcSrv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"src.example.test"},
			Users:       map[string]string{"alice@example.test": "secret"},
			Mailboxes: []imaptest.Mailbox{
				{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
					{UID: 1, Body: okMsg},
					{UID: 2, Body: bigMsg},
				}},
			},
		})
		tgtSrv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"tgt.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			MailboxFull: true,
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		})
		store := &memMailWorkflowStore{
			mig: &db.Migration{
				ID:                      "mig-full-1",
				UserID:                  sql.NullString{String: "user-1", Valid: true},
				SourceProvider:          "imap",
				TargetProvider:          "imap",
				SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
				SourceUsername:          "alice@example.test",
				SourcePasswordEncrypted: encPass,
				Status:                  "INDEXING",
				ConflictStrategy:        "SKIP",
				Threads:                 4,
				DiscoveryGeneration:     1,
				SelectedMails:           db.StringArray{"/INBOX"},
			},
		}
		idx, _ := indexer.NewIndexer(indexer.Config{
			Migrations:    store,
			EncryptionKey: encKey,
			Timeout:       time.Minute,
			SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
				return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, srcSrv.Addr())
				}, srcSrv.CertPool())
			},
		})
		idx.Start(context.Background(), store.mig.ID)

		proc, _ := NewProcessor(Config{
			Migrations:    store,
			Tasks:         store,
			WorkerID:      "worker-test",
			SecretKey:     encKey,
			MaxThreads:    4,
			ProviderSlots: make(chan struct{}, 4),
		})
		srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
		tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
		runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

		if store.mig.Status != "FAILED" || store.mig.ErrorMessage.String != "IMAP_MAILBOX_FULL" {
			t.Fatalf("migration = (%q, %q), want (FAILED, IMAP_MAILBOX_FULL)", store.mig.Status, store.mig.ErrorMessage.String)
		}
		// Second task must be cancelled, not attempted individually.
		if store.tasks[1].Status != "CANCELLED" {
			t.Fatalf("second task status = %q, want CANCELLED", store.tasks[1].Status)
		}
	})
}

func TestMailMigrationLogsDroppedKeywordsAndSizeMismatch(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	rawMsg := []byte("Message-ID: <kw-1@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: KeywordsAndSize\r\n\r\nHello\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`, `$CustomA`, `TagB`}, Body: rawMsg},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		NoKeywords:  true,
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		RewriteBodyFunc: func(_ string, body []byte) []byte {
			return append([]byte("X-Server-Tag: 1\r\n"), body...)
		},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-kw-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if store.tasks[0].Status != "COMPLETED" {
		t.Fatalf("task status = %q (err=%v), want COMPLETED", store.tasks[0].Status, store.tasks[0].ErrorMessage)
	}
	var meta storage.FileMetadata
	if err := json.Unmarshal(store.tasks[0].Metadata, &meta); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if !strings.Contains(meta.CustomProps["mail_dropped_keywords"], "$CustomA") || !strings.Contains(meta.CustomProps["mail_dropped_keywords"], "TagB") {
		t.Fatalf("mail_dropped_keywords = %q, want $CustomA and TagB", meta.CustomProps["mail_dropped_keywords"])
	}
	if meta.CustomProps["mail_size_mismatch"] == "" {
		t.Fatalf("expected mail_size_mismatch note in task metadata")
	}
}

func TestMailMigrationCatchUpTransfersOnlyMissingAndPreservesTargetState(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("EncryptWithDomain: %v", err)
	}

	msg1 := []byte("Message-ID: <catchup-1@example.test>\r\nDate: Mon, 01 Mar 2026 09:00:00 +0000\r\nFrom: alice@example.test\r\nSubject: Initial 1\r\n\r\nFirst message\r\n")
	msg2NoID := []byte("Date: Mon, 01 Mar 2026 10:00:00 +0000\r\nFrom: bob@example.test\r\nSubject: Initial No ID\r\n\r\nSecond message without Message-ID\r\n")
	msg3Late := []byte("Message-ID: <catchup-3@example.test>\r\nDate: Tue, 02 Mar 2026 11:00:00 +0000\r\nFrom: carol@example.test\r\nSubject: Arrived after MX switch\r\n\r\nCatch-up message\r\n")
	msg4After30d := []byte("Message-ID: <catchup-4@example.test>\r\nDate: Wed, 03 Mar 2026 12:00:00 +0000\r\nFrom: dave@example.test\r\nSubject: Arrived after 30 days\r\n\r\nFresh migration message\r\n")
	targetOnlyMsg := []byte("Message-ID: <target-only@example.test>\r\nDate: Tue, 02 Mar 2026 08:00:00 +0000\r\nFrom: news@example.test\r\nSubject: Received directly on target\r\n\r\nMust not be deleted\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 10, Messages: []imaptest.Message{
				{UID: 1, InternalDate: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), Flags: nil, Body: msg1},
				{UID: 2, InternalDate: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), Flags: []string{`\Seen`}, Body: msg2NoID},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})

	newStore := func(id string) *memMailWorkflowStore {
		return &memMailWorkflowStore{
			mig: &db.Migration{
				ID:                      id,
				UserID:                  sql.NullString{String: "user-1", Valid: true},
				SourceProvider:          "imap",
				TargetProvider:          "imap",
				SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
				SourceUsername:          "alice@example.test",
				SourcePasswordEncrypted: encPass,
				Status:                  "INDEXING",
				ConflictStrategy:        "SKIP",
				Threads:                 4,
				DiscoveryGeneration:     1,
				SelectedMails:           db.StringArray{"/INBOX"},
			},
		}
	}

	runPass := func(store *memMailWorkflowStore) {
		idx, err := indexer.NewIndexer(indexer.Config{
			Migrations:    store,
			EncryptionKey: encKey,
			Timeout:       time.Minute,
			SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
				return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, srcSrv.Addr())
				}, srcSrv.CertPool())
			},
		})
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}
		idx.Start(context.Background(), store.mig.ID)

		proc, err := NewProcessor(Config{
			Migrations:    store,
			Tasks:         store,
			WorkerID:      "worker-test",
			SecretKey:     encKey,
			MaxThreads:    4,
			ProviderSlots: make(chan struct{}, 4),
		})
		if err != nil {
			t.Fatalf("NewProcessor: %v", err)
		}
		srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
		tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
		runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)
		store.mig.Status = "COMPLETED"
	}

	// 1. Initial migration transfers msg1 and msg2NoID.
	store := newStore("mig-catchup-1")
	runPass(store)

	inbox, ok := tgtSrv.GetMailbox("INBOX")
	if !ok || len(inbox.Messages) != 2 {
		t.Fatalf("initial target INBOX messages = %d, want 2", len(inbox.Messages))
	}

	// 2. User works in the new mailbox: marks msg1 as \Seen + \Flagged and receives a new mail directly on target.
	msg1TargetUID := inbox.Messages[0].UID
	if !tgtSrv.SetMessageFlags("INBOX", msg1TargetUID, []string{`\Seen`, `\Flagged`}) {
		t.Fatal("failed to update target message flags")
	}
	tgtSrv.AddMessage("INBOX", imaptest.Message{
		InternalDate: time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC),
		Flags:        []string{`\Seen`},
		Body:         targetOnlyMsg,
	})

	// 3. A new message arrives at the old source mailbox after MX switch.
	srcSrv.AddMessage("INBOX", imaptest.Message{
		UID:          3,
		InternalDate: time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC),
		Flags:        nil,
		Body:         msg3Late,
	})

	// 4. Start catch-up run on the same completed migration (preserving existing tasks).
	store.mig.Status = "INDEXING"
	store.mig.DiscoveryComplete = false
	store.mig.DiscoveryGeneration++
	tasksBeforeCatchUp := len(store.tasks)
	runPass(store)

	if len(store.tasks) != tasksBeforeCatchUp+1 {
		t.Fatalf("tasks after catch-up = %d, want %d (only 1 new message)", len(store.tasks), tasksBeforeCatchUp+1)
	}
	inbox, _ = tgtSrv.GetMailbox("INBOX")
	if len(inbox.Messages) != 4 {
		t.Fatalf("target INBOX messages after catch-up = %d, want 4", len(inbox.Messages))
	}
	// Verify target message flags on msg1 were NOT reset and targetOnlyMsg was NOT deleted.
	var foundTargetOnly, foundMsg1WithFlags bool
	for _, m := range inbox.Messages {
		if m.UID == msg1TargetUID && slices.Contains(m.Flags, `\Seen`) && slices.Contains(m.Flags, `\Flagged`) {
			foundMsg1WithFlags = true
		}
		if bytes.Equal(m.Body, targetOnlyMsg) {
			foundTargetOnly = true
		}
	}
	if !foundMsg1WithFlags {
		t.Fatalf("msg1 flags on target were altered during catch-up")
	}
	if !foundTargetOnly {
		t.Fatalf("target-only message was deleted during catch-up")
	}

	// 5. Repeated catch-up run with no new messages creates 0 tasks and 0 duplicates.
	store.mig.Status = "INDEXING"
	store.mig.DiscoveryComplete = false
	store.mig.DiscoveryGeneration++
	runPass(store)

	if len(store.tasks) != tasksBeforeCatchUp+1 {
		t.Fatalf("repeated catch-up created unexpected tasks: got %d, want %d", len(store.tasks), tasksBeforeCatchUp+1)
	}
	inbox, _ = tgtSrv.GetMailbox("INBOX")
	if len(inbox.Messages) != 4 {
		t.Fatalf("target INBOX messages after repeated catch-up = %d, want 4", len(inbox.Messages))
	}

	// 6. Simulate a brand-new migration after the 30-day retention window removed the old migration.
	srcSrv.AddMessage("INBOX", imaptest.Message{
		UID:          4,
		InternalDate: time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC),
		Flags:        nil,
		Body:         msg4After30d,
	})
	freshStore := newStore("mig-after-30d")
	runPass(freshStore)

	inbox, _ = tgtSrv.GetMailbox("INBOX")
	if len(inbox.Messages) != 5 {
		t.Fatalf("target INBOX messages after fresh migration = %d, want 5", len(inbox.Messages))
	}
	var skippedCount, completedCount int
	for _, task := range freshStore.tasks {
		switch task.Status {
		case "SKIPPED":
			skippedCount++
		case "COMPLETED":
			completedCount++
		}
	}
	if skippedCount != 3 || completedCount != 1 {
		t.Fatalf("fresh migration task outcomes: skipped=%d completed=%d, want skipped=3 completed=1", skippedCount, completedCount)
	}
	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source mailbox received mutating commands: %v", srcSrv.MutatingCommands())
	}
}

func TestMailMigration_DoesNotReadBackWhenSizeMatches(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	rawMsg := []byte("From: alice@example.test\r\nTo: bob@example.test\r\nSubject: Exact Match\r\nDate: Mon, 05 Jan 2026 10:00:00 +0000\r\nMessage-ID: <exact-1@example.test>\r\n\r\nHello world.\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: rawMsg},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-exact-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if store.tasks[0].Status != "COMPLETED" {
		t.Fatalf("task status = %q (err=%v), want COMPLETED", store.tasks[0].Status, store.tasks[0].ErrorMessage)
	}
	if got := tgtSrv.BodyFetchCount(); got != 0 {
		t.Fatalf("target BodyFetchCount() = %d, want 0 when existence and size match", got)
	}
	if muts := srcSrv.MutatingCommands(); len(muts) > 0 {
		t.Fatalf("source server received mutating commands: %+v", muts)
	}
}

func TestMailMigration_HarmlessRewriteReadBackAndCountsAsTransferred(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	rawMsg := []byte("From: alice@example.test\nTo: bob@example.test\nSubject: Rewrite Me\nDate: Mon, 05 Jan 2026 10:00:00 +0000\nMessage-ID: <rw-1@example.test>\n\nHello harmless rewrite.\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: rawMsg},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		RewriteBodyFunc: func(_ string, body []byte) []byte {
			// Harmless rewrite: add Received header and convert LF to CRLF.
			normalized := bytes.ReplaceAll(body, []byte("\n"), []byte("\r\n"))
			return append([]byte("Received: from target.example.test; Mon, 5 Jan 2026 10:00:02 +0000\r\n"), normalized...)
		},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-rw-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if store.tasks[0].Status != "COMPLETED" {
		t.Fatalf("task status = %q (err=%v), want COMPLETED", store.tasks[0].Status, store.tasks[0].ErrorMessage)
	}
	if got := tgtSrv.BodyFetchCount(); got != 1 {
		t.Fatalf("target BodyFetchCount() = %d, want 1 after size mismatch", got)
	}
	var meta storage.FileMetadata
	if err := json.Unmarshal(store.tasks[0].Metadata, &meta); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if meta.CustomProps["mail_content_verified"] != "harmless_rewrite" {
		t.Fatalf("mail_content_verified = %q, want harmless_rewrite", meta.CustomProps["mail_content_verified"])
	}
	if muts := srcSrv.MutatingCommands(); len(muts) > 0 {
		t.Fatalf("source server received mutating commands: %+v", muts)
	}
}

func TestMailMigration_DamagedContentFailsTaskWhileOtherMessagesContinue(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	damagedMsg := []byte("From: alice@example.test\r\nTo: bob@example.test\r\nSubject: Damaged Mail\r\nDate: Mon, 05 Jan 2026 10:00:00 +0000\r\nMessage-ID: <dmg-1@example.test>\r\n\r\nImportant original message body that will be truncated.\r\n")
	intactMsg := []byte("From: alice@example.test\r\nTo: bob@example.test\r\nSubject: Intact Mail\r\nDate: Mon, 05 Jan 2026 10:05:00 +0000\r\nMessage-ID: <ok-1@example.test>\r\n\r\nThis message stays intact.\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: damagedMsg},
				{UID: 2, Flags: []string{`\Seen`}, Body: intactMsg},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		RewriteBodyFunc: func(_ string, body []byte) []byte {
			if bytes.Contains(body, []byte("Damaged Mail")) {
				// Simulate server truncating the message body.
				return body[:len(body)-25]
			}
			return body
		},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-dmg-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if len(store.tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(store.tasks))
	}
	if store.tasks[0].Status != "FAILED" {
		t.Fatalf("damaged task status = %q, want FAILED", store.tasks[0].Status)
	}
	if !strings.Contains(store.tasks[0].ErrorMessage.String, "Damaged Mail") || !strings.Contains(store.tasks[0].ErrorMessage.String, "/INBOX") {
		t.Fatalf("damaged task error = %q, want folder and subject", store.tasks[0].ErrorMessage.String)
	}
	if store.tasks[1].Status != "COMPLETED" {
		t.Fatalf("intact task status = %q (err=%v), want COMPLETED", store.tasks[1].Status, store.tasks[1].ErrorMessage)
	}
	if got := tgtSrv.BodyFetchCount(); got != 1 {
		t.Fatalf("target BodyFetchCount() = %d, want 1 (only damaged size-mismatch message read back)", got)
	}
	if muts := srcSrv.MutatingCommands(); len(muts) > 0 {
		t.Fatalf("source server received mutating commands: %+v", muts)
	}
}

func TestMailMigrationSpecialFolderMappingAndDelimiterConversion(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	msg := func(id, subj string) []byte {
		return []byte("Message-ID: <" + id + "@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: " + subj + "\r\n\r\nBody " + subj + "\r\n")
	}

	// Source uses '.' hierarchy delimiter with German/RFC 6154 folders and nested custom folders.
	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"src.example.test"},
		Users:            map[string]string{"alice@example.test": "secret"},
		DefaultDelimiter: '.',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("inbox-1", "InboxMsg")},
			}},
			{Name: "INBOX.Gesendet", Delimiter: '.', Attrs: []string{`\Sent`}, UIDValidity: 2, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("sent-1", "SentMsg")},
			}},
			{Name: "Entwürfe", Delimiter: '.', UIDValidity: 3, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Draft`}, Body: msg("draft-1", "DraftMsg")},
			}},
			{Name: "Archiv", Delimiter: '.', UIDValidity: 4, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("arch-1", "ArchiveMsg")},
			}},
			{Name: "INBOX.Papierkorb", Delimiter: '.', UIDValidity: 5, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("trash-1", "TrashMsg")},
			}},
			{Name: "Werbung", Delimiter: '.', Attrs: []string{`\Junk`}, UIDValidity: 6, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("spam-1", "SpamMsg")},
			}},
			{Name: "Projects", Delimiter: '.', Attrs: []string{`\HasChildren`}, UIDValidity: 7},
			{Name: "Projects.2025", Delimiter: '.', UIDValidity: 8, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg("proj-1", "ProjectMsg")},
			}},
			{Name: "Projects.Empty", Delimiter: '.', UIDValidity: 9},
		},
	})

	// Target uses '/' hierarchy delimiter with English special folders.
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"tgt.example.test"},
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '/',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "Sent Items", Delimiter: '/', Attrs: []string{`\Sent`}, UIDValidity: 2},
			{Name: "Drafts", Delimiter: '/', UIDValidity: 3},
			{Name: "Archive", Delimiter: '/', Attrs: []string{`\Archive`}, UIDValidity: 4},
			{Name: "Junk", Delimiter: '/', Attrs: []string{`\Junk`}, UIDValidity: 5},
			{Name: "Trash", Delimiter: '/', UIDValidity: 6},
		},
	})

	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")

	srcFolders, err := srcClient.ListMailFolders(context.Background())
	if err != nil {
		t.Fatalf("ListMailFolders(source): %v", err)
	}
	tgtFolders, err := tgtClient.ListMailFolders(context.Background())
	if err != nil {
		t.Fatalf("ListMailFolders(target): %v", err)
	}

	mapping, defaultSelected := storage.BuildDefaultMailFolderMapping(srcFolders, tgtFolders)

	// Spam and trash must be deselected by default.
	if slices.Contains(defaultSelected, "/INBOX/Papierkorb") || slices.Contains(defaultSelected, "/Werbung") {
		t.Fatalf("defaultSelected should exclude spam and trash, got %v", defaultSelected)
	}

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-map-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray(defaultSelected),
			MailFolderMapping:       db.StringMap(mapping),
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srcSrv.MutatingCommands())
	}

	msgCount := func(name string) int {
		mb, ok := tgtSrv.GetMailbox(name)
		if !ok {
			return 0
		}
		return len(mb.Messages)
	}
	hasMailbox := func(name string) bool {
		_, ok := tgtSrv.GetMailbox(name)
		return ok
	}

	// Special folders mapped to English target folders.
	if got := msgCount("INBOX"); got != 1 {
		t.Errorf("target INBOX messages = %d, want 1", got)
	}
	if got := msgCount("Sent Items"); got != 1 {
		t.Errorf("target Sent Items messages = %d, want 1", got)
	}
	if got := msgCount("Drafts"); got != 1 {
		t.Errorf("target Drafts messages = %d, want 1", got)
	}
	if got := msgCount("Archive"); got != 1 {
		t.Errorf("target Archive messages = %d, want 1", got)
	}

	// Deselected spam & trash must remain empty on target.
	if got := msgCount("Trash"); got != 0 {
		t.Errorf("target Trash messages = %d, want 0 (deselected by default)", got)
	}
	if got := msgCount("Junk"); got != 0 {
		t.Errorf("target Junk messages = %d, want 0 (deselected by default)", got)
	}

	// Non-special nested folders created with converted '/' delimiter.
	if got := msgCount("Projects/2025"); got != 1 {
		t.Errorf("target Projects/2025 messages = %d, want 1", got)
	}
	if !hasMailbox("Projects/Empty") {
		t.Errorf("expected empty nested folder Projects/Empty to be created on target")
	}
	if hasMailbox("INBOX/Gesendet") || hasMailbox("Entwürfe") || hasMailbox("Archiv") {
		t.Errorf("source special folder names should not have been created on target")
	}
}

func TestMailMigrationMergesTwoSourceFoldersIntoSameTarget(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	msgA := []byte("Message-ID: <merge-a@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: FromA\r\n\r\nBody A\r\n")
	msgB := []byte("Message-ID: <merge-b@example.test>\r\nDate: Tue, 10 Feb 2026 14:25:00 +0000\r\nFrom: b@example.test\r\nSubject: FromB\r\n\r\nBody B\r\n")
	msgShared := []byte("Message-ID: <merge-shared@example.test>\r\nDate: Tue, 10 Feb 2026 14:30:00 +0000\r\nFrom: c@example.test\r\nSubject: Shared\r\n\r\nBody Shared\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "OldArchive", Delimiter: '/', UIDValidity: 2, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msgA},
				{UID: 2, Flags: []string{`\Seen`}, Body: msgShared},
			}},
			{Name: "NewArchive", Delimiter: '/', UIDValidity: 3, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msgB},
				{UID: 2, Flags: []string{`\Seen`}, Body: msgShared},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "Archive", Delimiter: '/', UIDValidity: 2},
		},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-merge-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/OldArchive", "/NewArchive"},
			MailFolderMapping: db.StringMap{
				"/OldArchive": "/Archive",
				"/NewArchive": "/Archive",
			},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	mb, ok := tgtSrv.GetMailbox("Archive")
	if !ok {
		t.Fatalf("expected Archive mailbox on target")
	}
	got := mb.Messages
	if len(got) != 3 {
		t.Fatalf("merged Archive messages = %d, want 3 (msgA + msgB + msgShared once)", len(got))
	}
	var bodies []string
	for _, m := range got {
		bodies = append(bodies, string(m.Body))
	}
	joined := strings.Join(bodies, "\n")
	for _, want := range []string{"Body A", "Body B", "Body Shared"} {
		if !strings.Contains(joined, want) {
			t.Errorf("merged Archive missing %q", want)
		}
	}
}

func TestMailMigrationScheduledUsesStoredMappingAndConvertsToDotDelimiter(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	rawSent := []byte("Message-ID: <sched-sent@example.test>\r\nDate: Tue, 10 Feb 2026 14:20:00 +0000\r\nFrom: a@example.test\r\nSubject: ScheduledSent\r\n\r\nSent body\r\n")
	rawNested := []byte("Message-ID: <sched-nested@example.test>\r\nDate: Tue, 10 Feb 2026 14:25:00 +0000\r\nFrom: a@example.test\r\nSubject: ScheduledNested\r\n\r\nNested body\r\n")

	// Source uses '/' delimiter; target uses '.' delimiter.
	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"src.example.test"},
		Users:            map[string]string{"alice@example.test": "secret"},
		DefaultDelimiter: '/',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "Sent", Delimiter: '/', Attrs: []string{`\Sent`}, UIDValidity: 2, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: rawSent},
			}},
			{Name: "Clients/Acme", Delimiter: '/', UIDValidity: 3, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: rawNested},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"tgt.example.test"},
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '.',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.', UIDValidity: 1},
			{Name: "INBOX.Gesendete Objekte", Delimiter: '.', Attrs: []string{`\Sent`}, UIDValidity: 2},
		},
	})

	// Persisted in SCHEDULED state with user-confirmed mapping.
	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-sched-map-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "imap",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "SCHEDULED",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/Sent", "/Clients/Acme"},
			MailFolderMapping: db.StringMap{
				"/Sent":         "/INBOX/Gesendete Objekte",
				"/Clients/Acme": "/Work/Clients/Acme",
			},
		},
	}

	// Simulate scheduler claiming the scheduled migration when its run time arrives.
	store.mig.Status = "INDEXING"

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if mb, ok := tgtSrv.GetMailbox("INBOX.Gesendete Objekte"); !ok || len(mb.Messages) != 1 {
		t.Errorf("target INBOX.Gesendete Objekte = (%v, %d), want (true, 1)", ok, len(mb.Messages))
	}
	if mb, ok := tgtSrv.GetMailbox("Work.Clients.Acme"); !ok || len(mb.Messages) != 1 {
		t.Errorf("target Work.Clients.Acme = (%v, %d), want (true, 1)", ok, len(mb.Messages))
	}
}

func TestMailMigrationPausesAtProviderLimitAndResumesWithoutRepeating(t *testing.T) {
	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	msg1 := []byte("Message-ID: <rl-1@example.test>\r\nDate: Tue, 10 Feb 2026 10:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Msg 1\r\n\r\nBody 1\r\n")
	msg2 := []byte("Message-ID: <rl-2@example.test>\r\nDate: Tue, 10 Feb 2026 11:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Msg 2\r\n\r\nBody 2\r\n")
	msg3 := []byte("Message-ID: <rl-3@example.test>\r\nDate: Tue, 10 Feb 2026 12:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Msg 3\r\n\r\nBody 3\r\n")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"src.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
				{UID: 1, Flags: []string{`\Seen`}, Body: msg1},
				{UID: 2, Flags: []string{`\Flagged`}, Body: msg2},
				{UID: 3, Body: msg3},
			}},
		},
	})
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"tgt.example.test"},
		Users:       map[string]string{"bob@example.test": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
	})

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-rl-1",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "gmail",
			TargetProvider:          "imap",
			SourceURL:               "imaps://src.example.test:" + srcSrv.Port(),
			SourceUsername:          "alice@example.test",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX"},
		},
	}

	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: func(_ context.Context, _ string, urlStr, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
			return storage.NewIMAPProviderWithTransport(urlStr, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srcSrv.Addr())
			}, srcSrv.CertPool())
		},
	})
	idx.Start(context.Background(), store.mig.ID)

	if len(store.tasks) != 3 {
		t.Fatalf("indexed %d tasks, want 3", len(store.tasks))
	}

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")

	// 1. Transfer first message successfully.
	first := store.tasks[0]
	first.Status = "RUNNING"
	if err := proc.executeMailMigrationTransfer(context.Background(), store.mig, first, srcClient, tgtClient, nil); err != nil {
		t.Fatalf("first message transfer failed: %v", err)
	}
	if store.tasks[0].Status != "COMPLETED" {
		t.Fatalf("task 0 status = %q, want COMPLETED", store.tasks[0].Status)
	}

	// 2. Simulate provider daily limit reached before second message.
	tgtSrv.SetRateLimit(true, "[LIMIT] Bandwidth limits exceeded")
	second := store.tasks[1]
	second.Status = "RUNNING"
	beforeLimit := time.Now()
	err := proc.executeMailMigrationTransfer(context.Background(), store.mig, second, srcClient, tgtClient, nil)
	if !errors.Is(err, storage.ErrIMAPRateLimit) {
		t.Fatalf("second message error = %v, want ErrIMAPRateLimit", err)
	}
	proc.handleTaskFailure(context.Background(), &queue.Payload{
		MigrationID: store.mig.ID,
		TaskID:      second.ID,
		ClaimEpoch:  second.ClaimEpoch,
	}, err)

	if store.mig.Status != "WAITING_RATE_LIMIT" {
		t.Fatalf("migration status = %q, want WAITING_RATE_LIMIT", store.mig.Status)
	}
	if !store.mig.ResumeAfter.Valid || !store.mig.ResumeAfter.Time.After(beforeLimit) {
		t.Fatalf("migration ResumeAfter = %+v, want valid future timestamp", store.mig.ResumeAfter)
	}
	if store.tasks[1].Status != "PENDING" {
		t.Fatalf("rate-limited task status = %q, want PENDING", store.tasks[1].Status)
	}
	if store.tasks[1].Attempts != 0 {
		t.Fatalf("rate-limited task attempts = %d, want 0 (must not consume retry attempts)", store.tasks[1].Attempts)
	}
	if store.tasks[0].Status != "COMPLETED" {
		t.Fatalf("finished task 0 status = %q, want COMPLETED", store.tasks[0].Status)
	}

	// 3. Lift the provider limit and resume the migration.
	tgtSrv.SetRateLimit(false, "")
	store.mig.Status = "RUNNING"
	store.mig.ResumeAfter = sql.NullTime{}

	// Only PENDING tasks (tasks 1 and 2) run; task 0 stays COMPLETED and is not repeated.
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	for i, tk := range store.tasks {
		if tk.Status != "COMPLETED" {
			t.Fatalf("task %d status = %q (err=%v), want COMPLETED", i, tk.Status, tk.ErrorMessage)
		}
	}
	mb, ok := tgtSrv.GetMailbox("INBOX")
	if !ok || len(mb.Messages) != 3 {
		t.Fatalf("target INBOX has %d messages (ok=%v), want 3 (no duplicates or missing messages)", len(mb.Messages), ok)
	}
	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srcSrv.MutatingCommands())
	}
}
