package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/oauth"
	"backend/internal/restore"
	"backend/internal/storage"
)

type inMemoryMailBackupStore struct {
	*inMemoryBoxBackupStore
	latestSnapshotID string
}

func newInMemoryMailBackupStore(job *db.BackupJob, run *db.BackupRun) *inMemoryMailBackupStore {
	return &inMemoryMailBackupStore{
		inMemoryBoxBackupStore: newInMemoryBoxBackupStore(job, run),
	}
}

func (s *inMemoryMailBackupStore) CreateBackupSnapshotDraftContext(_ context.Context, _, runID string, _ db.StringArray) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, snap := range s.snapshots {
		if snap.State == "PUBLISHING" && id == "snap-"+runID {
			return id, nil
		}
	}
	id := "snap-" + runID
	s.snapshots[id] = &db.BackupSnapshot{ID: id, State: "PUBLISHING", CreatedAt: time.Now().UTC()}
	return id, nil
}

func (s *inMemoryMailBackupStore) BatchCreateBackupSnapshotItemsAndBlocksContext(_ context.Context, snapshotID string, items []db.BatchSnapshotItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := make(map[string]struct{}, len(s.items[snapshotID]))
	for _, it := range s.items[snapshotID] {
		existing[it.RelativePath] = struct{}{}
	}
	for _, it := range items {
		if _, dup := existing[it.RelativePath]; dup {
			continue
		}
		existing[it.RelativePath] = struct{}{}
		s.items[snapshotID] = append(s.items[snapshotID], it)
	}
	return nil
}

func (s *inMemoryMailBackupStore) PauseBackupRunForRateLimitContext(
	_ context.Context,
	_ string,
	_ int,
	_, expectedState string,
	resumeAfter time.Time,
	totalFiles int,
	totalBytes int64,
	processedFiles int,
	processedBytes, deduplicatedBytes int64,
	failedFiles int,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.State != expectedState {
		return false, nil
	}
	s.run.State = "WAITING_RATE_LIMIT"
	s.run.ResumeAfter = sql.NullTime{Time: resumeAfter.UTC(), Valid: true}
	s.run.TotalFiles = totalFiles
	s.run.TotalBytes = totalBytes
	s.run.ProcessedFiles = processedFiles
	s.run.ProcessedBytes = processedBytes
	s.run.DeduplicatedBytes = deduplicatedBytes
	s.run.FailedFiles = failedFiles
	s.job.Status = "WAITING_RATE_LIMIT"
	s.job.ResumeAfter = sql.NullTime{Time: resumeAfter.UTC(), Valid: true}
	return true, nil
}

func (s *inMemoryMailBackupStore) ResumeDueRateLimitedBackupRunsContext(_ context.Context, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.State != "WAITING_RATE_LIMIT" || !s.run.ResumeAfter.Valid || s.run.ResumeAfter.Time.After(now.UTC()) {
		return 0, nil
	}
	s.run.State = "QUEUED"
	s.run.ResumeAfter = sql.NullTime{}
	s.job.Status = "QUEUED"
	s.job.ResumeAfter = sql.NullTime{}
	s.runClaimed = false
	return 1, nil
}

func (s *inMemoryMailBackupStore) ClaimNextQueuedBackupRunContext(ctx context.Context) (*db.BackupJob, *db.BackupRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runClaimed || s.run.State == "WAITING_RATE_LIMIT" || s.run.State == "COMPLETED" || s.run.State == "FAILED" || s.run.State == "CANCELLED" {
		return nil, nil, nil
	}
	s.runClaimed = true
	s.run.State = "SCANNING"
	s.job.Status = "SCANNING"
	return s.job, s.run, nil
}

func (s *inMemoryMailBackupStore) startNextRun(run *db.BackupRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = run
	s.runClaimed = false
}

func (s *inMemoryMailBackupStore) PublishBackupSnapshotAndFinalizeContext(
	ctx context.Context,
	jobID string,
	generation int,
	runID, snapshotID, snapshotState, runState string,
	totalFiles, totalDirs int,
	totalBytes int64,
	processedFiles int,
	processedBytes, deduplicatedBytes int64,
	unstableFiles, failedFiles int,
) (bool, error) {
	ok, err := s.inMemoryBoxBackupStore.PublishBackupSnapshotAndFinalizeContext(
		ctx, jobID, generation, runID, snapshotID, snapshotState, runState,
		totalFiles, totalDirs, totalBytes, processedFiles, processedBytes, deduplicatedBytes, unstableFiles, failedFiles,
	)
	if ok && err == nil {
		s.mu.Lock()
		s.run.TotalFiles = totalFiles
		s.run.TotalBytes = totalBytes
		s.run.DeduplicatedBytes = deduplicatedBytes
		s.job.Status = "IDLE"
		s.job.ResumeAfter = sql.NullTime{}
		s.latestSnapshotID = snapshotID
		s.mu.Unlock()
	}
	return ok, err
}

func (s *inMemoryMailBackupStore) GetLatestValidBackupSnapshotIDContext(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latestSnapshotID, nil
}

func (s *inMemoryMailBackupStore) GetBackupSnapshotFileCatalogContext(_ context.Context, snapshotID string) (map[string]db.BackupSnapshotCatalogItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.items[snapshotID]
	out := make(map[string]db.BackupSnapshotCatalogItem, len(items))
	for _, item := range items {
		if item.IsDir || item.State != "AVAILABLE" {
			continue
		}
		var hash [sha256.Size]byte
		if len(item.FileSHA256) == sha256.Size {
			copy(hash[:], item.FileSHA256)
		}
		out[item.RelativePath] = db.BackupSnapshotCatalogItem{
			RelativePath: item.RelativePath,
			SizeBytes:    item.SizeBytes,
			Mtime:        item.Mtime,
			Metadata:     append(json.RawMessage(nil), item.Metadata...),
			FileSHA256:   hash,
			BlockIDs:     append([]string(nil), item.BlockIDs...),
		}
	}
	return out, nil
}

func newTestIMAPSource(t *testing.T, srv *imaptest.Server, user, pass string) *storage.IMAPProvider {
	t.Helper()
	dialer := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}
	p, err := storage.NewIMAPProviderWithTransport("imaps://localhost:"+srv.Port(), user, pass, dialer, srv.CertPool())
	if err != nil {
		t.Fatalf("NewIMAPProviderWithTransport: %v", err)
	}
	return p
}

func TestMailBackupWholeMailboxExcludesSpamAndTrashAndPicksUpNewFolders(t *testing.T) {
	receivedInbox := time.Date(2026, 3, 10, 8, 15, 0, 0, time.UTC)
	receivedWork := time.Date(2026, 3, 11, 14, 30, 0, 0, time.UTC)
	receivedSub := time.Date(2026, 3, 12, 9, 45, 0, 0, time.UTC)

	inboxBody := []byte("Message-ID: <inbox-1@example.test>\r\nDate: Tue, 10 Mar 2026 08:10:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: Quarterly Report\r\n\r\nReport body.\r\n")
	workBody := []byte("Message-ID: <work-1@example.test>\r\nDate: Wed, 11 Mar 2026 14:25:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Architecture Notes\r\n\r\nNotes body.\r\n")
	subBody := []byte("Message-ID: <sub-1@example.test>\r\nDate: Thu, 12 Mar 2026 09:40:00 +0000\r\nFrom: Carol <carol@example.test>\r\nSubject: 2026 Plan\r\n\r\nPlan body.\r\n")
	junkBody := []byte("Message-ID: <junk-1@example.test>\r\nDate: Thu, 12 Mar 2026 10:00:00 +0000\r\nFrom: Spammer <spam@example.test>\r\nSubject: Buy Now\r\n\r\nSpam.\r\n")
	trashBody := []byte("Message-ID: <trash-1@example.test>\r\nDate: Thu, 12 Mar 2026 10:05:00 +0000\r\nFrom: Old <old@example.test>\r\nSubject: Deleted\r\n\r\nTrash.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 10,
				Messages: []imaptest.Message{
					{
						UID:          1,
						Flags:        []string{`\Seen`, `\Flagged`, `$Important`, `project-alpha`},
						InternalDate: receivedInbox,
						Body:         inboxBody,
					},
				},
			},
			{
				Name:        "Work",
				UIDValidity: 20,
				Messages: []imaptest.Message{
					{UID: 5, Flags: []string{`\Answered`}, InternalDate: receivedWork, Body: workBody},
				},
			},
			{
				Name:        "Work/2026",
				UIDValidity: 21,
				Messages: []imaptest.Message{
					{UID: 2, Flags: nil, InternalDate: receivedSub, Body: subBody},
				},
			},
			{
				Name:        "Junk",
				Attrs:       []string{`\Junk`},
				UIDValidity: 30,
				Messages:    []imaptest.Message{{UID: 1, Body: junkBody}},
			},
			{
				Name:        "Trash",
				Attrs:       []string{`\Trash`},
				UIDValidity: 40,
				Messages:    []imaptest.Message{{UID: 1, Body: trashBody}},
			},
			{
				Name:        "Spam",
				UIDValidity: 50,
				Messages:    []imaptest.Message{{UID: 1, Body: junkBody}},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = nil // Default: whole mailbox, excluding spam and trash.

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run1 := &db.BackupRun{ID: "run-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run1)

	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})

	worked, err := coord.PollOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("run 1 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run1.State != "COMPLETED" {
		t.Fatalf("run1.State = %q (error=%q), want COMPLETED", run1.State, run1.ErrorCode.String)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands: %v", srv.MutatingCommands())
	}

	snap1Items := store.items[store.latestSnapshotID]
	var msgItems []db.BatchSnapshotItem
	for _, it := range snap1Items {
		if !it.IsDir {
			msgItems = append(msgItems, it)
		}
	}
	if len(msgItems) != 3 {
		t.Fatalf("snapshot 1 message count = %d, want 3 (INBOX, Work, Work/2026; excluding Junk, Trash, Spam)", len(msgItems))
	}

	// Verify metadata recorded on the INBOX message.
	var inboxMeta db.MailSnapshotMetadata
	foundInbox := false
	for _, it := range msgItems {
		var meta db.MailSnapshotMetadata
		if err := json.Unmarshal(it.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal metadata for %q: %v", it.RelativePath, err)
		}
		if meta.Folder == "/Junk" || meta.Folder == "/Trash" || meta.Folder == "/Spam" {
			t.Fatalf("excluded folder %q was backed up", meta.Folder)
		}
		if meta.Folder == "/INBOX" {
			foundInbox = true
			inboxMeta = meta
		}
	}
	if !foundInbox {
		t.Fatal("missing /INBOX message in snapshot 1")
	}
	if inboxMeta.UIDValidity != 10 || inboxMeta.UID != 1 {
		t.Fatalf("UID identity = (%d, %d), want (10, 1)", inboxMeta.UIDValidity, inboxMeta.UID)
	}
	if inboxMeta.ReceivedAt == nil || !inboxMeta.ReceivedAt.Equal(receivedInbox) {
		t.Fatalf("ReceivedAt = %v, want %v", inboxMeta.ReceivedAt, receivedInbox)
	}
	if !slices.Equal(inboxMeta.Flags, []string{`\Flagged`, `\Seen`}) {
		t.Fatalf("Flags = %v, want [\\Flagged \\Seen]", inboxMeta.Flags)
	}
	if !slices.Equal(inboxMeta.Keywords, []string{`$Important`, `project-alpha`}) {
		t.Fatalf("Keywords = %v, want [$Important project-alpha]", inboxMeta.Keywords)
	}
	if inboxMeta.Subject != "Quarterly Report" {
		t.Fatalf("Subject = %q, want %q", inboxMeta.Subject, "Quarterly Report")
	}
	if inboxMeta.Sender != "Alice <alice@example.test>" {
		t.Fatalf("Sender = %q, want %q", inboxMeta.Sender, "Alice <alice@example.test>")
	}
	if inboxMeta.SentDate != "Tue, 10 Mar 2026 08:10:00 +0000" {
		t.Fatalf("SentDate = %q, want %q", inboxMeta.SentDate, "Tue, 10 Mar 2026 08:10:00 +0000")
	}
	wantSentAt := time.Date(2026, 3, 10, 8, 10, 0, 0, time.UTC)
	if inboxMeta.SentAt == nil || !inboxMeta.SentAt.Equal(wantSentAt) {
		t.Fatalf("SentAt = %v, want %v", inboxMeta.SentAt, wantSentAt)
	}

	// Create a new folder on the server after Run 1; Run 2 must automatically include it.
	newBody := []byte("Message-ID: <proj-1@example.test>\r\nDate: Fri, 13 Mar 2026 11:00:00 +0000\r\nFrom: Dave <dave@example.test>\r\nSubject: New Folder Mail\r\n\r\nHello.\r\n")
	srv.AddMailbox(imaptest.Mailbox{
		Name:        "Projects",
		UIDValidity: 60,
		Messages: []imaptest.Message{
			{UID: 1, InternalDate: time.Date(2026, 3, 13, 11, 5, 0, 0, time.UTC), Body: newBody},
		},
	})

	run2 := &db.BackupRun{ID: "run-2", Generation: 2, Trigger: "SCHEDULED", State: "SCANNING"}
	store.startNextRun(run2)
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 2 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run2.State != "COMPLETED" {
		t.Fatalf("run2.State = %q (error=%q), want COMPLETED", run2.State, run2.ErrorCode.String)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands in run 2: %v", srv.MutatingCommands())
	}

	var foundProjects bool
	var run2Msgs int
	for _, it := range store.items[store.latestSnapshotID] {
		if it.IsDir {
			continue
		}
		run2Msgs++
		var meta db.MailSnapshotMetadata
		if err := json.Unmarshal(it.Metadata, &meta); err == nil && meta.Folder == "/Projects" {
			foundProjects = true
		}
	}
	if run2Msgs != 4 || !foundProjects {
		t.Fatalf("snapshot 2 messages=%d foundProjects=%v, want (4, true)", run2Msgs, foundProjects)
	}
}

func TestMailBackupChosenFoldersOnly(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 1,
				Messages:    []imaptest.Message{{UID: 1, Body: []byte("Subject: Inbox\r\n\r\nBody")}},
			},
			{
				Name:        "Work",
				UIDValidity: 2,
				Messages:    []imaptest.Message{{UID: 1, Body: []byte("Subject: Work\r\n\r\nBody")}},
			},
			{
				Name:        "Work/2026",
				UIDValidity: 3,
				Messages:    []imaptest.Message{{UID: 1, Body: []byte("Subject: Sub\r\n\r\nBody")}},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = db.StringArray{"/Work"}

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-chosen", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run)
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("run.State = %q (error=%q), want COMPLETED", run.State, run.ErrorCode.String)
	}

	var folders []string
	for _, it := range store.items[store.latestSnapshotID] {
		if it.IsDir {
			continue
		}
		var meta db.MailSnapshotMetadata
		if err := json.Unmarshal(it.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal metadata: %v", err)
		}
		folders = append(folders, meta.Folder)
	}
	slices.Sort(folders)
	if !slices.Equal(folders, []string{"/Work", "/Work/2026"}) {
		t.Fatalf("backed up folders = %v, want [/Work /Work/2026]", folders)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands: %v", srv.MutatingCommands())
	}
}

func TestMailBackupUnchangedMessagesAndFlagChangesWithoutRedownload(t *testing.T) {
	msg1 := []byte("Message-ID: <m1@example.test>\r\nDate: Mon, 01 Apr 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: First\r\n\r\nBody one.\r\n")
	msg2 := []byte("Message-ID: <m2@example.test>\r\nDate: Mon, 01 Apr 2026 10:00:00 +0000\r\nFrom: b@example.test\r\nSubject: Second\r\n\r\nBody two.\r\n")
	msg3 := []byte("Message-ID: <m3@example.test>\r\nDate: Mon, 01 Apr 2026 11:00:00 +0000\r\nFrom: c@example.test\r\nSubject: Third\r\n\r\nBody three.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 77,
				Messages: []imaptest.Message{
					{UID: 1, Flags: nil, Body: msg1},
					{UID: 2, Flags: []string{`\Seen`}, Body: msg2},
					{UID: 3, Flags: []string{`\Answered`}, Body: msg3},
				},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = db.StringArray{"/INBOX"}

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run1 := &db.BackupRun{ID: "run-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run1)
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 1 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run1.State != "COMPLETED" {
		t.Fatalf("run1.State = %q, want COMPLETED", run1.State)
	}
	if srv.BodyFetchCount() != 3 {
		t.Fatalf("run 1 BodyFetchCount() = %d, want 3", srv.BodyFetchCount())
	}
	snap1ID := store.latestSnapshotID
	packCountAfterRun1 := len(store.packs)

	// Change flags and keywords on message 1; leave messages 2 & 3 untouched.
	if !srv.SetMessageFlags("INBOX", 1, []string{`\Seen`, `\Flagged`, `$Important`}) {
		t.Fatal("SetMessageFlags failed")
	}
	srv.ResetBodyFetchCount()
	cmdsBeforeRun2 := len(srv.Commands())

	run2 := &db.BackupRun{ID: "run-2", Generation: 2, Trigger: "SCHEDULED", State: "SCANNING"}
	store.startNextRun(run2)
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 2 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run2.State != "COMPLETED" {
		t.Fatalf("run2.State = %q, want COMPLETED", run2.State)
	}
	if srv.BodyFetchCount() != 0 {
		t.Fatalf("run 2 BodyFetchCount() = %d, want 0 (unchanged content must not be re-downloaded)", srv.BodyFetchCount())
	}
	if len(store.packs) != packCountAfterRun1 {
		t.Fatalf("packs after run 2 = %d, want %d (no new packs)", len(store.packs), packCountAfterRun1)
	}
	if run2.DeduplicatedBytes != run2.TotalBytes {
		t.Fatalf("run2.DeduplicatedBytes = %d, want %d (all bytes reused)", run2.DeduplicatedBytes, run2.TotalBytes)
	}

	// Verify there was only a single folder-level UID FETCH command, not one per message.
	var fetchCmds int
	for _, cmd := range srv.Commands()[cmdsBeforeRun2:] {
		if cmd.Name == "UID" || strings.Contains(cmd.Name, "FETCH") {
			fetchCmds++
		}
	}
	if fetchCmds != 1 {
		t.Fatalf("run 2 UID/FETCH command count = %d, want 1 (folder-level batch fetch only)", fetchCmds)
	}

	// Snapshot 1 retains original flags; snapshot 2 records the updated state.
	var snap1Flags, snap2Flags, snap2Keywords []string
	for _, it := range store.items[snap1ID] {
		if it.RelativePath == "INBOX/77-1.eml" {
			var meta db.MailSnapshotMetadata
			_ = json.Unmarshal(it.Metadata, &meta)
			snap1Flags = meta.Flags
		}
	}
	for _, it := range store.items[store.latestSnapshotID] {
		if it.RelativePath == "INBOX/77-1.eml" {
			var meta db.MailSnapshotMetadata
			_ = json.Unmarshal(it.Metadata, &meta)
			snap2Flags = meta.Flags
			snap2Keywords = meta.Keywords
		}
	}
	if len(snap1Flags) != 0 {
		t.Fatalf("snapshot 1 flags = %v, want empty", snap1Flags)
	}
	if !slices.Equal(snap2Flags, []string{`\Flagged`, `\Seen`}) {
		t.Fatalf("snapshot 2 flags = %v, want [\\Flagged \\Seen]", snap2Flags)
	}
	if !slices.Equal(snap2Keywords, []string{`$Important`}) {
		t.Fatalf("snapshot 2 keywords = %v, want [$Important]", snap2Keywords)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands: %v", srv.MutatingCommands())
	}
}

func TestMailBackupUIDValidityChangeDoesNotStoreContentTwice(t *testing.T) {
	msg1 := []byte("Message-ID: <u1@example.test>\r\nSubject: One\r\n\r\nContent one.\r\n")
	msg2 := []byte("Message-ID: <u2@example.test>\r\nSubject: Two\r\n\r\nContent two.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 10,
				Messages: []imaptest.Message{
					{UID: 1, Body: msg1},
					{UID: 2, Body: msg2},
				},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = db.StringArray{"/INBOX"}

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run1 := &db.BackupRun{ID: "run-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run1)
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 1 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run1.State != "COMPLETED" {
		t.Fatalf("run1.State = %q, want COMPLETED", run1.State)
	}
	packsAfterRun1 := len(store.packs)
	blocksAfterRun1 := len(store.blocks)

	// Rebuild folder UIDVALIDITY on server.
	if !srv.SetUIDValidity("INBOX", 99) {
		t.Fatal("SetUIDValidity failed")
	}

	run2 := &db.BackupRun{ID: "run-2", Generation: 2, Trigger: "SCHEDULED", State: "SCANNING"}
	store.startNextRun(run2)
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 2 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run2.State != "COMPLETED" || run2.ProcessedFiles != 2 {
		t.Fatalf("run2 = (state=%q, processed=%d), want (COMPLETED, 2)", run2.State, run2.ProcessedFiles)
	}
	if len(store.packs) != packsAfterRun1 || len(store.blocks) != blocksAfterRun1 {
		t.Fatalf("packs=%d blocks=%d after UIDVALIDITY change, want (%d, %d)", len(store.packs), len(store.blocks), packsAfterRun1, blocksAfterRun1)
	}
	if run2.DeduplicatedBytes != run2.TotalBytes {
		t.Fatalf("run2.DeduplicatedBytes = %d, want %d", run2.DeduplicatedBytes, run2.TotalBytes)
	}
	var snap2Msgs int
	for _, it := range store.items[store.latestSnapshotID] {
		if it.IsDir {
			continue
		}
		snap2Msgs++
		var meta db.MailSnapshotMetadata
		if err := json.Unmarshal(it.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal metadata: %v", err)
		}
		if meta.UIDValidity != 99 {
			t.Fatalf("item %q UIDValidity = %d, want 99", it.RelativePath, meta.UIDValidity)
		}
	}
	if snap2Msgs != 2 {
		t.Fatalf("snapshot 2 message count = %d, want 2", snap2Msgs)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands: %v", srv.MutatingCommands())
	}
}

func TestMailBackupIdenticalContentAcrossFoldersStoredOnce(t *testing.T) {
	sharedBody := []byte("Message-ID: <dup@example.test>\r\nDate: Tue, 02 Apr 2026 12:00:00 +0000\r\nFrom: dup@example.test\r\nSubject: Shared Notice\r\n\r\nSame bytes in three folders.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", UIDValidity: 1, Messages: []imaptest.Message{{UID: 1, Body: sharedBody}}},
			{Name: "Work", UIDValidity: 2, Messages: []imaptest.Message{{UID: 1, Body: sharedBody}}},
			{Name: "Archive", UIDValidity: 3, Messages: []imaptest.Message{{UID: 1, Body: sharedBody}}},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = nil

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-dedup", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run)
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" || run.ProcessedFiles != 3 {
		t.Fatalf("run = (state=%q, processed=%d), want (COMPLETED, 3)", run.State, run.ProcessedFiles)
	}
	if len(store.blocks) != 1 {
		t.Fatalf("stored unique blocks = %d, want 1", len(store.blocks))
	}
	if run.DeduplicatedBytes != 2*int64(len(sharedBody)) {
		t.Fatalf("DeduplicatedBytes = %d, want %d", run.DeduplicatedBytes, 2*int64(len(sharedBody)))
	}

	var firstBlockID string
	for _, it := range store.items[store.latestSnapshotID] {
		if it.IsDir {
			continue
		}
		if len(it.BlockIDs) != 1 {
			t.Fatalf("item %q BlockIDs = %v, want 1 block", it.RelativePath, it.BlockIDs)
		}
		if firstBlockID == "" {
			firstBlockID = it.BlockIDs[0]
		} else if it.BlockIDs[0] != firstBlockID {
			t.Fatalf("item %q block ID = %q, want shared %q", it.RelativePath, it.BlockIDs[0], firstBlockID)
		}
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating IMAP commands: %v", srv.MutatingCommands())
	}
}

func TestMailBackupRejectsMailboxAsTarget(t *testing.T) {
	for _, targetProvider := range []string{"imap", "gmail", "outlook"} {
		t.Run(targetProvider, func(t *testing.T) {
			job := formatTestJob(1)
			job.SourceProvider = "imap"
			job.TargetProvider = targetProvider
			job.ResourceType = "mails"
			job.SelectedPaths = db.StringArray{"/INBOX"}

			run := &db.BackupRun{ID: "run-bad-target", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
			store := newInMemoryMailBackupStore(job, run)
			coord := mustNewTestCoordinator(t, Config{
				Store: store,
				ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
					t.Fatal("ProviderFactory must not be called when target is a mailbox")
					return nil, nil, nil
				},
			})

			if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
				t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
			}
			if run.State != "FAILED" || run.ErrorCode.String != "BACKUP_FILES_UNSUPPORTED" {
				t.Fatalf("run = (state=%q, error=%q), want (FAILED, BACKUP_FILES_UNSUPPORTED)", run.State, run.ErrorCode.String)
			}
		})
	}
}

type mailMaintenanceStore struct {
	*inMemoryMailBackupStore
	verifyTargets   []*db.BackupVerifyTarget
	verifyNext      int
	verifyReadBytes int64
	verifyCompleted bool
	compacted       bool
	liveBlocks      []db.BackupLiveBlock
	expiredKeep     int
	enqueued        []string
}

func (s *mailMaintenanceStore) SnapshotBackupVerifyTargetsContext(_ context.Context, _ db.Lease, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifyTargets = nil
	s.verifyNext = 0
	for _, p := range s.packs {
		s.verifyTargets = append(s.verifyTargets, &db.BackupVerifyTarget{
			ID:         "vt-" + p.ID,
			PackID:     sql.NullString{String: p.ID, Valid: true},
			RemotePath: p.RemotePath,
			SHA256:     p.SHA256,
			SizeBytes:  p.SizeBytes,
			ClaimEpoch: 1,
		})
	}
	return nil
}

func (s *mailMaintenanceStore) ClaimNextBackupVerifyTargetContext(context.Context, string, string) (*db.BackupVerifyTarget, error) {
	if s.verifyNext >= len(s.verifyTargets) {
		return nil, nil
	}
	t := s.verifyTargets[s.verifyNext]
	s.verifyNext++
	return t, nil
}
func (s *mailMaintenanceStore) ReleaseBackupVerifyTargetClaimContext(context.Context, db.Lease) error {
	return nil
}
func (s *mailMaintenanceStore) CompleteBackupVerifyTargetContext(context.Context, db.Lease, bool, int64, int64) (string, error) {
	return "COMPLETED", nil
}
func (s *mailMaintenanceStore) MarkBackupVerifyTargetReadContext(_ context.Context, _ db.Lease, n int64) error {
	s.verifyReadBytes += n
	return nil
}
func (s *mailMaintenanceStore) MarkBackupVerifyTargetDamagedContext(context.Context, db.Lease) error {
	return nil
}
func (s *mailMaintenanceStore) AdvanceBackupVerifyCursorContext(context.Context, db.Lease, string) error {
	return nil
}
func (s *mailMaintenanceStore) AddBackupVerifyProcessedBytesContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *mailMaintenanceStore) CompleteBackupVerifyContext(context.Context, db.Lease) (bool, error) {
	s.verifyCompleted = true
	return true, nil
}
func (s *mailMaintenanceStore) IsBackupMaintenanceCancellingContext(context.Context, string) (bool, error) {
	return false, nil
}
func (s *mailMaintenanceStore) FindBackupCompactionCandidateContext(context.Context, string) (*db.BackupPack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.compacted {
		return nil, nil
	}
	for _, p := range s.packs {
		cp := p
		return &cp, nil
	}
	return nil, nil
}
func (s *mailMaintenanceStore) ListBackupLiveBlocksContext(context.Context, string, string) ([]db.BackupLiveBlock, error) {
	return s.liveBlocks, nil
}
func (s *mailMaintenanceStore) ReplaceBackupPackLocatorsContext(_ context.Context, _, oldPackID, remotePath string, packHash []byte, packSize int64, _ []db.BackupPackBlock, _ []string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldPack := s.packs[oldPackID]
	s.reclaimable = append(s.reclaimable, oldPack)
	s.compacted = true
	newID := "pack-compacted"
	s.packs[newID] = db.BackupPack{ID: newID, RemotePath: remotePath, SHA256: append([]byte(nil), packHash...), SizeBytes: packSize, State: "READY"}
	return newID, nil
}
func (s *mailMaintenanceStore) EnqueueBackupMaintenanceContext(_ context.Context, _, kind string) error {
	s.enqueued = append(s.enqueued, kind)
	return nil
}
func (s *mailMaintenanceStore) ExpireBackupSnapshotsContext(_ context.Context, _ string, keep int) error {
	s.expiredKeep = keep
	return nil
}

func TestMailBackupRetentionCompactionAndRepositoryCheck(t *testing.T) {
	msg1 := []byte("Message-ID: <m1@example.test>\r\nSubject: Keep\r\n\r\nLive message payload.\r\n")
	msg2 := []byte("Message-ID: <m2@example.test>\r\nSubject: Expire\r\n\r\nDead message payload.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", UIDValidity: 1, Messages: []imaptest.Message{{UID: 1, Body: msg1}, {UID: 2, Body: msg2}}},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = db.StringArray{"/INBOX"}
	job.RetentionCount = 1

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-maint", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	baseStore := newInMemoryMailBackupStore(job, run)
	maintStore := &mailMaintenanceStore{inMemoryMailBackupStore: baseStore}

	coord := mustNewTestCoordinator(t, Config{
		Store: maintStore,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srv, "user@example.test", "secret"), target, nil
		},
	})
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("run.State = %q, want COMPLETED", run.State)
	}

	format, err := backuprepo.FormatForVersion(job.FormatVersion)
	if err != nil {
		t.Fatalf("FormatForVersion: %v", err)
	}

	// 1. Repository check (FULL) validates the mail backup pack end-to-end.
	verifyTask := &db.BackupMaintenance{
		ID:                    "maint-verify",
		BackupJobID:           job.ID,
		Kind:                  "VERIFY",
		VerifyMode:            sql.NullString{String: db.BackupVerifyFull, Valid: true},
		CoordinatorGeneration: 1,
	}
	limiter, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		t.Fatalf("NewPackReaderLimiter: %v", err)
	}
	check := repositoryCheck{store: maintStore, packReaderSlots: limiter, workerID: "w1"}
	if err := check.run(context.Background(), verifyTask, job.ID, format, target); err != nil {
		t.Fatalf("repositoryCheck.run(FULL) error = %v", err)
	}
	if !maintStore.verifyCompleted || maintStore.verifyReadBytes == 0 {
		t.Fatalf("verifyCompleted=%v readBytes=%d, want (true, >0)", maintStore.verifyCompleted, maintStore.verifyReadBytes)
	}

	// 2. Compaction rewrites the mail backup pack keeping only the live block.
	var oldPackID string
	for id := range maintStore.packs {
		oldPackID = id
	}
	for bid, blk := range maintStore.recorded {
		maintStore.liveBlocks = []db.BackupLiveBlock{{
			ID:   bid,
			Hash: blk.Hash,
			Size: blk.PlaintextSize,
		}}
		break
	}
	comp := compaction{store: maintStore, packWriterSlots: make(chan struct{}, 1)}
	if err := comp.run(context.Background(), db.Lease{ID: "maint-compact", Epoch: 1}, job, format, target); err != nil {
		t.Fatalf("compaction.run() error = %v", err)
	}
	if !maintStore.compacted {
		t.Fatal("expected compaction to rewrite mail backup pack")
	}

	// 3. Retention expires snapshots and reclaims the superseded pack from target.
	ret := retention{store: maintStore}
	if err := ret.run(context.Background(), db.Lease{ID: "maint-ret", Epoch: 1}, job, format, target); err != nil {
		t.Fatalf("retention.run() error = %v", err)
	}
	if maintStore.expiredKeep != job.RetentionCount {
		t.Fatalf("expiredKeep = %d, want %d", maintStore.expiredKeep, job.RetentionCount)
	}
	if !slices.Contains(maintStore.deletedPack, oldPackID) {
		t.Fatalf("deletedPack = %v, want %q deleted", maintStore.deletedPack, oldPackID)
	}
}

type countingRateLimitMailSource struct {
	*storage.IMAPProvider
	srv           *imaptest.Server
	limitAfter    int
	streamedByUID map[uint32]int
	totalStreamed int
}

type trackingReadCloser struct {
	io.ReadCloser
	onBytes func()
	counted bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 && !r.counted {
		r.counted = true
		r.onBytes()
	}
	return n, err
}

func (s *countingRateLimitMailSource) StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error) {
	if s.limitAfter > 0 && s.totalStreamed >= s.limitAfter {
		s.srv.SetRateLimit(true, "Daily download limit exceeded")
	}
	rc, err := s.IMAPProvider.StreamMailMessage(ctx, mailbox, uidValidity, uid)
	if err != nil {
		return nil, err
	}
	return &trackingReadCloser{
		ReadCloser: rc,
		onBytes: func() {
			s.totalStreamed++
			s.streamedByUID[uid]++
		},
	}, nil
}

func TestMailBackupPausesAtProviderLimitAndResumesWithoutRedownloading(t *testing.T) {
	msg1 := []byte("Message-ID: <rl-1@example.test>\r\nDate: Tue, 10 Mar 2026 08:10:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: First\r\n\r\nPayload one.\r\n")
	msg2 := []byte("Message-ID: <rl-2@example.test>\r\nDate: Tue, 10 Mar 2026 09:10:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Second\r\n\r\nPayload two.\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 10,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Seen`}, InternalDate: time.Date(2026, 3, 10, 8, 15, 0, 0, time.UTC), Body: msg1},
					{UID: 2, Flags: []string{`\Flagged`}, InternalDate: time.Date(2026, 3, 10, 9, 15, 0, 0, time.UTC), Body: msg2},
				},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "gmail"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = db.StringArray{"/INBOX"}

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-rl", Generation: 1, Trigger: "manual", State: "QUEUED"}
	store := newInMemoryMailBackupStore(job, run)

	streamedByUID := map[uint32]int{}
	attempt := 0
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			attempt++
			limitAfter := 0
			if attempt == 1 {
				limitAfter = 1
			}
			return &countingRateLimitMailSource{
				IMAPProvider:  newTestIMAPSource(t, srv, "user@example.test", "secret"),
				srv:           srv,
				limitAfter:    limitAfter,
				streamedByUID: streamedByUID,
			}, target, nil
		},
	})

	beforePause := time.Now().UTC()
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("first PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "WAITING_RATE_LIMIT" || job.Status != "WAITING_RATE_LIMIT" {
		t.Fatalf("after limit: run.State=%q job.Status=%q, want WAITING_RATE_LIMIT", run.State, job.Status)
	}
	if !run.ResumeAfter.Valid || !run.ResumeAfter.Time.After(beforePause) {
		t.Fatalf("run.ResumeAfter = %+v, want valid future time", run.ResumeAfter)
	}
	if len(coord.packWriterSlots) != 0 {
		t.Fatalf("packWriterSlots held = %d, want 0 (worker capacity must be released)", len(coord.packWriterSlots))
	}
	if visible := store.listVisibleSnapshots(); len(visible) != 0 {
		t.Fatalf("visible snapshots while waiting = %d, want 0 (snapshot must not be published early)", len(visible))
	}
	if streamedByUID[1] != 1 || streamedByUID[2] != 0 {
		t.Fatalf("after pause streamedByUID = %v, want {1:1}", streamedByUID)
	}

	// While resume_after is still in the future, polling does not re-claim the run.
	if worked, err := coord.PollOnce(context.Background()); err != nil || worked {
		t.Fatalf("PollOnce() before resume_after = (%v, %v), want (false, nil)", worked, err)
	}

	// Simulate provider limit window resetting and resume_after elapsing.
	srv.SetRateLimit(false, "")
	past := time.Now().UTC().Add(-time.Minute)
	run.ResumeAfter = sql.NullTime{Time: past, Valid: true}
	job.ResumeAfter = sql.NullTime{Time: past, Valid: true}

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("resume PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" || job.Status != "IDLE" {
		t.Fatalf("after resume: run.State=%q job.Status=%q, want (COMPLETED, IDLE)", run.State, job.Status)
	}
	if visible := store.listVisibleSnapshots(); len(visible) != 1 || visible[0].State != "READY" {
		t.Fatalf("visible snapshots after resume = %+v, want 1 READY snapshot", visible)
	}
	if streamedByUID[1] != 1 || streamedByUID[2] != 1 {
		t.Fatalf("after resume streamedByUID = %v, want {1:1, 2:1} (message 1 must not be re-downloaded)", streamedByUID)
	}
}

func TestMailBackupRefreshesExpiredOAuthTokenOnResume(t *testing.T) {
	enc := func(val, domain string) string {
		e, err := crypto.EncryptWithDomain(val, credentialsTestKey, domain)
		if err != nil {
			t.Fatalf("EncryptWithDomain: %v", err)
		}
		return e
	}
	job := &db.BackupJob{
		ID:                          "job-oauth-rl",
		UserID:                      "user-1",
		SourceProvider:              "gmail",
		SourceURL:                   "oauth://gmail",
		SourceUsername:              "user@gmail.com",
		SourcePasswordEncrypted:     enc("expired-access", crypto.DomainOAuthAccessToken),
		SourceRefreshTokenEncrypted: sql.NullString{String: enc("valid-refresh", crypto.DomainOAuthRefreshToken), Valid: true},
		SourceTokenExpiresAt:        sql.NullTime{Time: time.Now().Add(-10 * time.Minute), Valid: true},
		TargetProvider:              "nextcloud",
		ResourceType:                "mails",
	}
	var refreshedCount int
	var persistedAccess string
	store := &oauthResumeBackupStore{
		job: job,
		onPersist: func(tokens db.EncryptedOAuthTokens) {
			persistedAccess = tokens.Access
		},
	}
	coord := &Coordinator{
		store:         store,
		encryptionKey: credentialsTestKey,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			EncryptionKey: credentialsTestKey,
			Refresh: func(_ context.Context, provider, refreshToken string) (*oauth.TokenResponse, error) {
				if provider != "gmail" || refreshToken != "valid-refresh" {
					t.Errorf("Refresh(%q, %q) unexpected", provider, refreshToken)
				}
				refreshedCount++
				return &oauth.TokenResponse{
					AccessToken:  "fresh-access-after-pause",
					RefreshToken: "fresh-refresh",
					ExpiresIn:    3600,
				}, nil
			},
		}),
	}
	if err := coord.ensureFreshOAuthToken(context.Background(), job, "source"); err != nil {
		t.Fatalf("ensureFreshOAuthToken() error = %v", err)
	}
	if refreshedCount != 1 {
		t.Fatalf("refreshedCount = %d, want 1", refreshedCount)
	}
	if persistedAccess == "" || persistedAccess != job.SourcePasswordEncrypted {
		t.Fatalf("persistedAccess not applied to resumed job")
	}
	plain, err := crypto.DecryptWithDomain(job.SourcePasswordEncrypted, credentialsTestKey, crypto.DomainOAuthAccessToken)
	if err != nil || plain != "fresh-access-after-pause" {
		t.Fatalf("decrypted access token = (%q, %v), want fresh-access-after-pause", plain, err)
	}
}

type oauthResumeBackupStore struct {
	stubStore
	job       *db.BackupJob
	onPersist func(db.EncryptedOAuthTokens)
}

func (s *oauthResumeBackupStore) GetBackupJobForOwnerContext(context.Context, string, string) (*db.BackupJob, error) {
	cp := *s.job
	return &cp, nil
}
func (s *oauthResumeBackupStore) BackupJobTokenSink(string, string) db.OAuthTokenSink { return s }
func (s *oauthResumeBackupStore) Persist(_ context.Context, tokens db.EncryptedOAuthTokens, _ string) error {
	s.job.SourcePasswordEncrypted = tokens.Access
	s.job.SourceRefreshTokenEncrypted = tokens.NullRefresh()
	s.job.SourceTokenExpiresAt = tokens.NullExpiresAt()
	if s.onPersist != nil {
		s.onPersist(tokens)
	}
	return nil
}
