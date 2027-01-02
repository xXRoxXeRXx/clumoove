package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/oauth"
	"backend/internal/storage"
)

type mailTestRepoSource struct {
	packs map[string][]byte
}

func (r *mailTestRepoSource) Close() error                       { return nil }
func (r *mailTestRepoSource) Connect(context.Context) (bool, error) { return true, nil }
func (r *mailTestRepoSource) StreamDownload(_ context.Context, _, p string) (io.ReadCloser, error) {
	b, ok := r.packs[p]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(b))), nil
}

type mailTestMessageSpec struct {
	folder     string
	relPath    string
	body       []byte
	receivedAt time.Time
	flags      []string
	keywords   []string
	labels     []string
	gmailMsgID uint64
	messageID  string
	sender     string
	subject    string
	sentDate   string
}

type inMemoryMailRestoreStore struct {
	stubStore
	mu           sync.Mutex
	repoConn     *db.BackupRepositoryConnection
	runTarget    *db.RestoreRunTargetConnection
	preview      *db.RestorePreview
	previewStats *db.RestorePreviewStats
	previewErr   string
	previewItems []db.RestorePreviewItem
	blocksByPath map[string][]db.RestoreItemBlock
	hashesByPath map[string][]byte
	dataKeys     db.RestoreDataKeys

	job          *db.RestoreJob
	run          *db.RestoreRun
	runQueued    bool
	items        []*db.RestoreItem
	nextItemIdx  int
	runStatus    string
	runErrorCode string
}

func (s *inMemoryMailRestoreStore) GetBackupRepositoryConnectionContext(context.Context, string) (*db.BackupRepositoryConnection, error) {
	return s.repoConn, nil
}
func (s *inMemoryMailRestoreStore) GetRestoreRunTargetConnectionContext(context.Context, string) (*db.RestoreRunTargetConnection, error) {
	return s.runTarget, nil
}
func (s *inMemoryMailRestoreStore) GetRestoreRunDataKeysContext(context.Context, string) (db.RestoreDataKeys, error) {
	return s.dataKeys, nil
}
func (s *inMemoryMailRestoreStore) BackupRepositoryTokenSink(string) db.OAuthTokenSink { return nil }
func (s *inMemoryMailRestoreStore) RestoreRunTokenSink(string) db.OAuthTokenSink       { return nil }
func (s *inMemoryMailRestoreStore) RecoverStaleRestoreItemsContext(context.Context) (int64, error) {
	return 0, nil
}
func (s *inMemoryMailRestoreStore) ExpireRestorePreviewsContext(context.Context) error { return nil }
func (s *inMemoryMailRestoreStore) RecoverStaleRestorePlanningContext(context.Context) error {
	return nil
}
func (s *inMemoryMailRestoreStore) ClaimNextRestorePreviewForWorkerContext(context.Context, string) (*db.RestorePreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preview == nil || s.preview.Status != "QUEUED" {
		return nil, nil
	}
	s.preview.Status = "RUNNING"
	s.preview.CoordinatorGeneration++
	return s.preview, nil
}
func (s *inMemoryMailRestoreStore) RenewRestorePreviewLeaseContext(context.Context, string, int, string) (bool, error) {
	return true, nil
}
func (s *inMemoryMailRestoreStore) CompleteRestorePreviewWithStatsFencedContext(_ context.Context, _ string, _ int, _ string, stats db.RestorePreviewStats) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := stats
	s.previewStats = &cp
	if s.preview != nil {
		s.preview.Status = "READY"
	}
	return true, nil
}
func (s *inMemoryMailRestoreStore) FailRestorePreviewFencedContext(_ context.Context, _ string, _ int, _, errCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.previewErr = errCode
	if s.preview != nil {
		s.preview.Status = "FAILED"
	}
	return nil
}
func (s *inMemoryMailRestoreStore) ListRestorePreviewItemsContext(context.Context, *db.RestorePreview) ([]db.RestorePreviewItem, error) {
	return s.previewItems, nil
}
func (s *inMemoryMailRestoreStore) ClaimNextQueuedRestoreRunForWorkerContext(context.Context, string) (*db.RestoreJob, *db.RestoreRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.runQueued {
		return nil, nil, nil
	}
	s.runQueued = false
	s.run.Status = "PLANNING"
	s.runStatus = "PLANNING"
	return s.job, s.run, nil
}
func (s *inMemoryMailRestoreStore) PlanRestoreRunContext(_ context.Context, _ *db.RestoreJob, run *db.RestoreRun, targets []db.RestoreTargetPath) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetByRel := make(map[string]string, len(targets))
	for _, tgt := range targets {
		targetByRel[tgt.RelativePath] = tgt.TargetPath
	}
	s.items = nil
	for idx, pi := range s.previewItems {
		tp := targetByRel[pi.RelativePath]
		if tp == "" {
			tp = path.Join("/", s.job.TargetRoot, pi.RelativePath)
		}
		s.items = append(s.items, &db.RestoreItem{
			ID:                   fmt.Sprintf("ritem-%d", idx+1),
			RestoreRunID:         run.ID,
			SnapshotRelativePath: pi.RelativePath,
			IsDir:                pi.IsDir,
			SizeBytes:            pi.SizeBytes,
			FileSHA256:           bytes.Clone(s.hashesByPath[pi.RelativePath]),
			SourceMTime:          pi.SourceMTime,
			SourceMetadata:       append(json.RawMessage(nil), pi.Metadata...),
			TargetPath:           tp,
			Status:               "PENDING",
			ClaimEpoch:           1,
		})
	}
	s.nextItemIdx = 0
	s.run.Status = "RUNNING"
	s.runStatus = "RUNNING"
	return true, nil
}
func (s *inMemoryMailRestoreStore) SkipBlockedRestoreItemsContext(context.Context) (int64, error) {
	return 0, nil
}
func (s *inMemoryMailRestoreStore) ClaimNextRestoreItemForWorkerContext(context.Context, string) (*db.RestoreItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStatus != "RUNNING" {
		return nil, nil
	}
	for _, it := range s.items {
		if it.Status == "PENDING" {
			it.Status = "RUNNING"
			return it, nil
		}
	}
	return nil, nil
}
func (s *inMemoryMailRestoreStore) PauseRestoreRunForRateLimitContext(_ context.Context, lease db.Lease, _ string, resumeAfter time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStatus != "RUNNING" && s.runStatus != "WAITING_RATE_LIMIT" {
		return false, nil
	}
	s.runStatus = "WAITING_RATE_LIMIT"
	s.run.Status = "WAITING_RATE_LIMIT"
	s.run.ResumeAfter = sql.NullTime{Time: resumeAfter.UTC(), Valid: true}
	for _, it := range s.items {
		if it.ID == lease.ID && it.Status == "RUNNING" {
			it.Status = "PENDING"
			it.ErrorCode = sql.NullString{}
		}
	}
	return true, nil
}
func (s *inMemoryMailRestoreStore) ResumeDueRateLimitedRestoreRunsContext(_ context.Context, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStatus != "WAITING_RATE_LIMIT" || !s.run.ResumeAfter.Valid || s.run.ResumeAfter.Time.After(now.UTC()) {
		return 0, nil
	}
	s.runStatus = "RUNNING"
	s.run.Status = "RUNNING"
	s.run.ResumeAfter = sql.NullTime{}
	return 1, nil
}
func (s *inMemoryMailRestoreStore) HeartbeatRestoreItemContext(context.Context, db.Lease, string, string) (db.RestoreClaimState, error) {
	return db.RestoreClaimHeld, nil
}
func (s *inMemoryMailRestoreStore) ListRestoreItemBlocksContext(_ context.Context, itemID, _ string) ([]db.RestoreItemBlock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == itemID {
			return s.blocksByPath[it.SnapshotRelativePath], nil
		}
	}
	return nil, nil
}
func (s *inMemoryMailRestoreStore) CompleteRestoreDirectoryContext(_ context.Context, lease db.Lease, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "COMPLETED"
		}
	}
	return nil
}
func (s *inMemoryMailRestoreStore) CompleteRestoreItemContext(_ context.Context, lease db.Lease, _ string, _ int64, verificationKind string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "COMPLETED"
			it.VerificationKind = sql.NullString{String: verificationKind, Valid: true}
			return true, nil
		}
	}
	return false, nil
}
func (s *inMemoryMailRestoreStore) WarnRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "WARNING"
			it.ErrorCode = sql.NullString{String: errorCode, Valid: true}
		}
	}
	return nil
}
func (s *inMemoryMailRestoreStore) SkipRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "SKIPPED"
			it.ErrorCode = sql.NullString{String: errorCode, Valid: true}
		}
	}
	return nil
}
func (s *inMemoryMailRestoreStore) FailRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "FAILED"
			it.ErrorCode = sql.NullString{String: errorCode, Valid: true}
		}
	}
	return nil
}
func (s *inMemoryMailRestoreStore) FailRestoreRunContext(_ context.Context, lease db.Lease, _, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "FAILED"
			it.ErrorCode = sql.NullString{String: errorCode, Valid: true}
		} else if it.Status == "PENDING" {
			it.Status = "CANCELLED"
			it.ErrorCode = sql.NullString{String: errorCode, Valid: true}
		}
	}
	s.runStatus = "FAILED"
	s.runErrorCode = errorCode
	return nil
}
func (s *inMemoryMailRestoreStore) RetryRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) (bool, error) {
	return false, s.FailRestoreItemContext(context.Background(), lease, "", errorCode)
}
func (s *inMemoryMailRestoreStore) FinalizeCompletedRestoreRunsContext(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStatus != "RUNNING" {
		return 0, nil
	}
	completed, imperfect := 0, 0
	for _, it := range s.items {
		switch it.Status {
		case "COMPLETED", "WARNING":
			completed++
		case "FAILED", "SKIPPED", "CANCELLED":
			imperfect++
		}
	}
	if imperfect > 0 && completed > 0 {
		s.runStatus = "PARTIAL"
	} else if imperfect > 0 || completed == 0 {
		s.runStatus = "FAILED"
	} else {
		s.runStatus = "COMPLETED"
	}
	return 1, nil
}
func (s *inMemoryMailRestoreStore) FinalizeCancellingRestoreRunsContext(context.Context) (int, error) {
	return 0, nil
}

func newTestIMAPTarget(t *testing.T, srv *imaptest.Server, username, password string) *storage.IMAPProvider {
	t.Helper()
	dialer := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}
	p, err := storage.NewIMAPProviderWithTransport("imaps://localhost:"+srv.Port(), username, password, dialer, srv.CertPool())
	if err != nil {
		t.Fatalf("NewIMAPProviderWithTransport: %v", err)
	}
	return p
}

func testMailboxMessages(srv *imaptest.Server, name string) []imaptest.Message {
	mb, ok := srv.GetMailbox(name)
	if !ok {
		return nil
	}
	return mb.Messages
}

func buildMailTestSnapshot(
	t *testing.T,
	formatVersion int,
	targetRoot string,
	targetPass string,
	folders []string,
	msgs []mailTestMessageSpec,
) (*mailTestRepoSource, *inMemoryMailRestoreStore) {
	t.Helper()
	format, err := backuprepo.FormatForVersion(formatVersion)
	if err != nil {
		t.Fatalf("FormatForVersion: %v", err)
	}
	var dataKey *backuprepo.DataKey
	var runDataKeys db.RestoreDataKeys
	const dataKeyID = "dk-1"
	if format.Encrypted() {
		kp, err := backuprepo.GenerateKeyPair("repo-mail-1", []byte("correct-horse-battery-staple"))
		if err != nil {
			t.Fatalf("GenerateKeyPair: %v", err)
		}
		dataKey, _, err = backuprepo.NewDataKey("repo-mail-1", kp.PublicKey)
		if err != nil {
			t.Fatalf("NewDataKey: %v", err)
		}
		encKey, err := crypto.EncryptWithDomain(string(dataKey.Bytes()), encryptedTestSecret, crypto.DomainRestoreDataKey)
		if err != nil {
			t.Fatalf("EncryptWithDomain: %v", err)
		}
		runDataKeys = db.RestoreDataKeys{dataKeyID: encKey}
	}

	repo := &mailTestRepoSource{packs: make(map[string][]byte)}
	previewItems := make([]db.RestorePreviewItem, 0, len(folders)+len(msgs))
	for _, f := range folders {
		previewItems = append(previewItems, db.RestorePreviewItem{
			RelativePath: f,
			IsDir:        true,
			State:        "AVAILABLE",
		})
	}
	blocksByPath := make(map[string][]db.RestoreItemBlock, len(msgs))
	hashesByPath := make(map[string][]byte, len(msgs))

	for i, m := range msgs {
		sum := sha256.Sum256(m.body)
		hashesByPath[m.relPath] = sum[:]
		sealed, err := format.SealBlock(backuprepo.Entry{Hash: sum, Data: m.body}, dataKey)
		if err != nil {
			t.Fatalf("SealBlock: %v", err)
		}
		var packBuf bytes.Buffer
		packInfo, err := format.EncodePack(&packBuf, []backuprepo.StoredBlock{sealed})
		if err != nil {
			t.Fatalf("EncodePack: %v", err)
		}
		var offset int64
		if _, err := format.ValidatePack(bytes.NewReader(packBuf.Bytes()), packInfo.ID, func(off int64, _ backuprepo.StoredBlock) error {
			offset = off
			return nil
		}); err != nil {
			t.Fatalf("ValidatePack: %v", err)
		}
		packPath := fmt.Sprintf("/repo/packs/p-%d.pack", i+1)
		repo.packs[packPath] = packBuf.Bytes()

		blk := db.RestoreItemBlock{
			Ordinal:       0,
			PackPath:      packPath,
			PackSHA256:    packInfo.ID[:],
			PackSizeBytes: packInfo.Size,
			PayloadOffset: offset,
			PayloadLength: len(sealed.Payload),
			BlockSHA256:   sum[:],
			PlaintextSize: len(m.body),
		}
		if format.Encrypted() {
			blk.PackBlockID = sealed.ID[:]
			blk.DataKeyID = dataKeyID
		}
		blocksByPath[m.relPath] = []db.RestoreItemBlock{blk}

		recv := m.receivedAt.UTC()
		metaBytes, err := json.Marshal(db.MailSnapshotMetadata{
			Folder:     m.folder,
			GmailMsgID: m.gmailMsgID,
			ReceivedAt: &recv,
			Flags:      m.flags,
			Keywords:   m.keywords,
			Labels:     m.labels,
			MessageID:  m.messageID,
			Subject:    m.subject,
			Sender:     m.sender,
			SentDate:   m.sentDate,
		})
		if err != nil {
			t.Fatalf("marshal mail meta: %v", err)
		}
		previewItems = append(previewItems, db.RestorePreviewItem{
			RelativePath: m.relPath,
			IsDir:        false,
			SizeBytes:    int64(len(m.body)),
			State:        "AVAILABLE",
			SourceMTime:  sql.NullTime{Time: recv, Valid: true},
			Metadata:     metaBytes,
		})
	}

	targetPassEnc, err := crypto.EncryptWithDomain(targetPass, encryptedTestSecret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	store := &inMemoryMailRestoreStore{
		repoConn: &db.BackupRepositoryConnection{
			BackupJobID:   "bjob-mail-1",
			FormatVersion: formatVersion,
			RepositoryID:  "repo-mail-1",
			UserID:        "user-1",
			Provider:      "local",
			URL:           "local:///",
		},
		runTarget: &db.RestoreRunTargetConnection{
			BackupJobID:             "bjob-mail-1",
			ResourceType:            db.MailBackupResourceType,
			TargetProvider:          "imap",
			TargetURL:               "imaps://localhost:993",
			TargetUsername:          "alice@example.test",
			TargetRoot:              targetRoot,
			ConflictStrategy:        "SKIP",
			TargetPasswordEncrypted: targetPassEnc,
			TargetCaseSensitive:     true,
		},
		preview: &db.RestorePreview{
			ID:                      "prev-1",
			UserID:                  "user-1",
			BackupJobID:             "bjob-mail-1",
			BackupSnapshotID:        "snap-1",
			ResourceType:            db.MailBackupResourceType,
			SelectedPaths:           db.StringArray{""},
			TargetProvider:          "imap",
			TargetURL:               "imaps://localhost:993",
			TargetUsername:          "alice@example.test",
			TargetPasswordEncrypted: sql.NullString{String: targetPassEnc, Valid: true},
			TargetRoot:              targetRoot,
			ConflictStrategy:        "SKIP",
			Status:                  "QUEUED",
		},
		previewItems: previewItems,
		blocksByPath: blocksByPath,
		hashesByPath: hashesByPath,
		dataKeys:     runDataKeys,
		job: &db.RestoreJob{
			ID:               "rjob-1",
			UserID:           "user-1",
			BackupJobID:      sql.NullString{String: "bjob-mail-1", Valid: true},
			BackupSnapshotID: sql.NullString{String: "snap-1", Valid: true},
			ResourceType:     db.MailBackupResourceType,
			SelectedPaths:    db.StringArray{""},
			TargetProvider:   "imap",
			TargetURL:        "imaps://localhost:993",
			TargetUsername:   "alice@example.test",
			TargetRoot:       targetRoot,
			ConflictStrategy: "SKIP",
			Threads:          4,
		},
		run: &db.RestoreRun{
			ID:                  "rrun-1",
			RestoreJobID:        "rjob-1",
			Generation:          1,
			Status:              "QUEUED",
			TargetCaseSensitive: true,
		},
		runQueued: true,
		runStatus: "QUEUED",
	}
	return repo, store
}

func TestMailRestorePreviewExecuteAndNoDuplicates(t *testing.T) {
	t1 := time.Date(2026, 3, 10, 9, 15, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 2, 18, 45, 0, 0, time.UTC)
	msg1 := []byte("From: bob@example.test\r\nTo: alice@example.test\r\nSubject: Welcome\r\nDate: Tue, 10 Mar 2026 09:15:00 +0000\r\nMessage-ID: <m1@example.test>\r\n\r\nHello!\r\n")
	msg2 := []byte("From: carol@example.test\r\nTo: alice@example.test\r\nSubject: Roadmap\r\nDate: Thu, 02 Apr 2026 18:45:00 +0000\r\nMessage-ID: <m2@example.test>\r\n\r\nPlan.\r\n")
	existing := []byte("From: news@example.test\r\nSubject: Keep\r\nDate: Fri, 03 Apr 2026 10:00:00 +0000\r\nMessage-ID: <keep@example.test>\r\n\r\nSafe.\r\n")

	tgtSrv := imaptest.New(t, imaptest.Options{
		Users: map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 500,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Seen`}, InternalDate: t2, Body: existing},
				},
			},
		},
	})

	repo, rStore := buildMailTestSnapshot(t, 1, "/Restored 2027-01-01", "secret", []string{"INBOX", "Work/Projects"}, []mailTestMessageSpec{
		{
			folder: "/INBOX", relPath: "INBOX/101-1.eml", body: msg1, receivedAt: t1,
			flags: []string{`\Seen`, `\Flagged`}, keywords: []string{`$Important`},
			messageID: "<m1@example.test>", sender: "bob@example.test", subject: "Welcome", sentDate: "Tue, 10 Mar 2026 09:15:00 +0000",
		},
		{
			folder: "/Work/Projects", relPath: "Work/Projects/202-5.eml", body: msg2, receivedAt: t2,
			flags: []string{`\Answered`}, keywords: []string{`ProjectA`},
			messageID: "<m2@example.test>", sender: "carol@example.test", subject: "Roadmap", sentDate: "Thu, 02 Apr 2026 18:45:00 +0000",
		},
	})

	coord := mustNewTestCoordinator(t, Config{
		Store:         rStore,
		EncryptionKey: encryptedTestSecret,
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
	})

	for i := 0; i < 30; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	if rStore.previewStats == nil {
		t.Fatalf("expected preview stats, got err=%q", rStore.previewErr)
	}
	if rStore.previewStats.Files != 2 || rStore.previewStats.Directories != 2 {
		t.Fatalf("preview stats = %d files / %d dirs, want 2 / 2", rStore.previewStats.Files, rStore.previewStats.Directories)
	}
	if rStore.runStatus != "COMPLETED" {
		t.Fatalf("runStatus = %q (err=%q), want COMPLETED", rStore.runStatus, rStore.runErrorCode)
	}

	inboxMsgs := testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX")
	if len(inboxMsgs) != 1 || !bytes.Equal(inboxMsgs[0].Body, msg1) {
		t.Fatalf("restored INBOX mismatch: count=%d", len(inboxMsgs))
	}
	if !inboxMsgs[0].InternalDate.UTC().Equal(t1) {
		t.Fatalf("restored INBOX date = %v, want %v", inboxMsgs[0].InternalDate.UTC(), t1)
	}
	for _, f := range []string{`\Seen`, `\Flagged`, `$Important`} {
		if !slices.Contains(inboxMsgs[0].Flags, f) {
			t.Fatalf("restored INBOX flags = %v, missing %q", inboxMsgs[0].Flags, f)
		}
	}

	projMsgs := testMailboxMessages(tgtSrv, "Restored 2027-01-01/Work/Projects")
	if len(projMsgs) != 1 || !bytes.Equal(projMsgs[0].Body, msg2) {
		t.Fatalf("restored Work/Projects mismatch: count=%d", len(projMsgs))
	}
	for _, f := range []string{`\Answered`, `ProjectA`} {
		if !slices.Contains(projMsgs[0].Flags, f) {
			t.Fatalf("restored Work/Projects flags = %v, missing %q", projMsgs[0].Flags, f)
		}
	}

	// Existing unrelated message in target INBOX must remain untouched.
	if got := testMailboxMessages(tgtSrv, "INBOX"); len(got) != 1 || !bytes.Equal(got[0].Body, existing) {
		t.Fatalf("target INBOX was modified")
	}

	// Repeated restore to the same dated folder must create NO duplicates.
	rStore.preview = nil
	rStore.runQueued = true
	rStore.runStatus = "QUEUED"
	for i := 0; i < 20; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("repeat PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX")); got != 1 {
		t.Fatalf("repeated restore created duplicates in INBOX: %d", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2027-01-01/Work/Projects")); got != 1 {
		t.Fatalf("repeated restore created duplicates in Work/Projects: %d", got)
	}
}

func TestMailRestoreEncryptedFormatV2AndDroppedKeywordsWarning(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	body := []byte("From: cfo@example.test\r\nSubject: Secret\r\nDate: Fri, 01 May 2026 12:00:00 +0000\r\nMessage-ID: <enc1@example.test>\r\n\r\nEncrypted.\r\n")

	tgtSrv := imaptest.New(t, imaptest.Options{
		Users:      map[string]string{"alice@example.test": "secret"},
		NoKeywords: true,
		Mailboxes:  []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})
	repo, rStore := buildMailTestSnapshot(t, int(backuprepo.FormatVersionEncrypted), "/Wiederhergestellt 2027-01-01", "secret", []string{"INBOX"}, []mailTestMessageSpec{
		{
			folder: "/INBOX", relPath: "INBOX/77-10.eml", body: body, receivedAt: t1,
			flags: []string{`\Seen`, `\Draft`}, keywords: []string{`$CustomTag`},
			messageID: "<enc1@example.test>", sender: "cfo@example.test", subject: "Secret", sentDate: "Fri, 01 May 2026 12:00:00 +0000",
		},
	})
	rStore.preview = nil

	coord := mustNewTestCoordinator(t, Config{
		Store:         rStore,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
	})
	for i := 0; i < 20; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	restored := testMailboxMessages(tgtSrv, "Wiederhergestellt 2027-01-01/INBOX")
	if len(restored) != 1 || !bytes.Equal(restored[0].Body, body) {
		t.Fatalf("encrypted restored mismatch: count=%d", len(restored))
	}
	if !restored[0].InternalDate.UTC().Equal(t1) {
		t.Fatalf("date = %v, want %v", restored[0].InternalDate.UTC(), t1)
	}
	if !slices.Contains(restored[0].Flags, `\Seen`) || !slices.Contains(restored[0].Flags, `\Draft`) {
		t.Fatalf("flags = %v, want \\Seen and \\Draft", restored[0].Flags)
	}
	if slices.Contains(restored[0].Flags, `$CustomTag`) {
		t.Fatalf("unsupported keyword should not be appended when NoKeywords=true")
	}
}

func TestMailRestoreRejectedMessageContinuesAndMailboxFullStopsRun(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	badBody := []byte("From: a@example.test\r\nSubject: Oversized\r\nDate: Mon, 01 Jun 2026 08:00:00 +0000\r\nMessage-ID: <bad@example.test>\r\n\r\nREJECT_ME\r\n")
	goodBody := []byte("From: a@example.test\r\nSubject: Good\r\nDate: Mon, 01 Jun 2026 08:01:00 +0000\r\nMessage-ID: <good@example.test>\r\n\r\nOK\r\n")
	specs := []mailTestMessageSpec{
		{folder: "/INBOX", relPath: "INBOX/10-1.eml", body: badBody, receivedAt: t1, flags: []string{`\Seen`}, messageID: "<bad@example.test>", sender: "a@example.test", subject: "Oversized", sentDate: "Mon, 01 Jun 2026 08:00:00 +0000"},
		{folder: "/INBOX", relPath: "INBOX/10-2.eml", body: goodBody, receivedAt: t1, flags: []string{`\Seen`}, messageID: "<good@example.test>", sender: "a@example.test", subject: "Good", sentDate: "Mon, 01 Jun 2026 08:01:00 +0000"},
	}

	t.Run("rejected message is listed while restore continues", func(t *testing.T) {
		tgtSrv := imaptest.New(t, imaptest.Options{
			Users:     map[string]string{"alice@example.test": "secret"},
			Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
			RejectMessageFunc: func(_ string, body []byte) (bool, string) {
				return bytes.Contains(body, []byte("REJECT_ME")), "message too large"
			},
		})
		repo, rStore := buildMailTestSnapshot(t, 1, "/Restored 2027-01-01", "secret", []string{"INBOX"}, specs)
		rStore.preview = nil
		coord := mustNewTestCoordinator(t, Config{
			Store:         rStore,
			EncryptionKey: encryptedTestSecret,
			RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
				return repo, nil
			},
			RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
				return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
			},
		})
		for i := 0; i < 20; i++ {
			worked, err := coord.PollOnce(context.Background())
			if err != nil {
				t.Fatalf("PollOnce #%d: %v", i, err)
			}
			if !worked {
				break
			}
		}
		if rStore.runStatus != "PARTIAL" {
			t.Fatalf("runStatus = %q, want PARTIAL", rStore.runStatus)
		}
		var rejected, completed int
		for _, it := range rStore.items {
			if it.IsDir {
				continue
			}
			if it.Status == "FAILED" && it.ErrorCode.String == "IMAP_MESSAGE_TOO_LARGE" {
				rejected++
			}
			if it.Status == "COMPLETED" {
				completed++
			}
		}
		if rejected != 1 || completed != 1 {
			t.Fatalf("rejected=%d completed=%d, want 1 and 1", rejected, completed)
		}
		restored := testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX")
		if len(restored) != 1 || !bytes.Equal(restored[0].Body, goodBody) {
			t.Fatalf("good message should still be restored, got %d messages", len(restored))
		}
	})

	t.Run("full mailbox stops restore immediately with IMAP_MAILBOX_FULL", func(t *testing.T) {
		tgtSrv := imaptest.New(t, imaptest.Options{
			Users:       map[string]string{"alice@example.test": "secret"},
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
			MailboxFull: true,
		})
		repo, rStore := buildMailTestSnapshot(t, 1, "/Restored 2027-01-01", "secret", []string{"INBOX"}, specs)
		rStore.preview = nil
		coord := mustNewTestCoordinator(t, Config{
			Store:         rStore,
			EncryptionKey: encryptedTestSecret,
			RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
				return repo, nil
			},
			RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
				return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
			},
		})
		for i := 0; i < 20; i++ {
			worked, err := coord.PollOnce(context.Background())
			if err != nil {
				t.Fatalf("PollOnce #%d: %v", i, err)
			}
			if !worked {
				break
			}
		}
		if rStore.runStatus != "FAILED" || rStore.runErrorCode != "IMAP_MAILBOX_FULL" {
			t.Fatalf("runStatus=%q errorCode=%q, want FAILED / IMAP_MAILBOX_FULL", rStore.runStatus, rStore.runErrorCode)
		}
		var cancelled int
		for _, it := range rStore.items {
			if !it.IsDir && it.Status == "CANCELLED" && it.ErrorCode.String == "IMAP_MAILBOX_FULL" {
				cancelled++
			}
		}
		if cancelled != 1 {
			t.Fatalf("expected remaining pending message to be cancelled, got %d", cancelled)
		}
	})
}

func TestMailRestoreSingleMessageAndFolderTogether(t *testing.T) {
	t1 := time.Date(2026, 3, 10, 9, 15, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 2, 18, 45, 0, 0, time.UTC)
	singleMsg := []byte("From: bob@example.test\r\nTo: alice@example.test\r\nSubject: Single Invoice\r\nDate: Tue, 10 Mar 2026 09:15:00 +0000\r\nMessage-ID: <single@example.test>\r\n\r\nSingle.\r\n")
	sentMsg := []byte("From: alice@example.test\r\nTo: carol@example.test\r\nSubject: Sent Note\r\nDate: Thu, 02 Apr 2026 18:45:00 +0000\r\nMessage-ID: <sent@example.test>\r\n\r\nSent.\r\n")

	tgtSrv := imaptest.New(t, imaptest.Options{
		Users:     map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})

	// Only "Sent" is selected as a directory; "INBOX/101-1.eml" is selected as a
	// single message without selecting the "INBOX" folder itself.
	repo, rStore := buildMailTestSnapshot(t, 1, "/Restored 2027-01-01", "secret", []string{"Sent"}, []mailTestMessageSpec{
		{
			folder: "/INBOX", relPath: "INBOX/101-1.eml", body: singleMsg, receivedAt: t1,
			flags: []string{`\Seen`}, messageID: "<single@example.test>",
			sender: "bob@example.test", subject: "Single Invoice", sentDate: "Tue, 10 Mar 2026 09:15:00 +0000",
		},
		{
			folder: "/Sent", relPath: "Sent/202-1.eml", body: sentMsg, receivedAt: t2,
			flags: []string{`\Seen`}, messageID: "<sent@example.test>",
			sender: "alice@example.test", subject: "Sent Note", sentDate: "Thu, 02 Apr 2026 18:45:00 +0000",
		},
	})
	rStore.preview.SelectedPaths = db.StringArray{"INBOX/101-1.eml", "Sent"}
	rStore.job.SelectedPaths = db.StringArray{"INBOX/101-1.eml", "Sent"}

	coord := mustNewTestCoordinator(t, Config{
		Store:         rStore,
		EncryptionKey: encryptedTestSecret,
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
	})

	for i := 0; i < 30; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	if rStore.previewStats == nil {
		t.Fatalf("expected preview stats, got err=%q", rStore.previewErr)
	}
	if rStore.previewStats.Files != 2 || rStore.previewStats.Directories != 1 {
		t.Fatalf("preview stats = %d files / %d dirs, want 2 / 1", rStore.previewStats.Files, rStore.previewStats.Directories)
	}
	if rStore.runStatus != "COMPLETED" {
		t.Fatalf("runStatus = %q (err=%q), want COMPLETED", rStore.runStatus, rStore.runErrorCode)
	}

	inboxMsgs := testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX")
	if len(inboxMsgs) != 1 || !bytes.Equal(inboxMsgs[0].Body, singleMsg) {
		t.Fatalf("restored single INBOX message mismatch: count=%d", len(inboxMsgs))
	}
	sentMsgs := testMailboxMessages(tgtSrv, "Restored 2027-01-01/Sent")
	if len(sentMsgs) != 1 || !bytes.Equal(sentMsgs[0].Body, sentMsg) {
		t.Fatalf("restored Sent folder mismatch: count=%d", len(sentMsgs))
	}
}

func TestMailRestoreIntoOriginalFoldersWithMappingAndDuplicatePreview(t *testing.T) {
	t1 := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 7, 3, 11, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	t5 := time.Date(2026, 7, 5, 13, 0, 0, 0, time.UTC)

	bodyExistingA := []byte("From: alice@example.test\r\nSubject: Existing A\r\nDate: Wed, 01 Jul 2026 09:00:00 +0000\r\nMessage-ID: <existing-a@example.test>\r\n\r\nAlready in INBOX\r\n")
	bodyMissingC := []byte("From: bob@example.test\r\nSubject: Missing C\r\nDate: Thu, 02 Jul 2026 10:00:00 +0000\r\nMessage-ID: <missing-c@example.test>\r\n\r\nGap to fill in INBOX\r\n")
	bodyExistingBNoID := []byte("From: me@example.test\r\nSubject: Existing Sent Without ID\r\nDate: Fri, 03 Jul 2026 11:00:00 +0000\r\n\r\nAlready in Gesendete Objekte\r\n")
	bodyMissingD := []byte("From: me@example.test\r\nSubject: Missing Sent D\r\nDate: Sat, 04 Jul 2026 12:00:00 +0000\r\nMessage-ID: <missing-d@example.test>\r\n\r\nGap to fill in Sent\r\n")
	bodyMissingE := []byte("From: pm@example.test\r\nSubject: Project Update\r\nDate: Sun, 05 Jul 2026 13:00:00 +0000\r\nMessage-ID: <missing-e@example.test>\r\n\r\nCustom mapped folder\r\n")
	bodyUnrelatedX := []byte("From: other@example.test\r\nSubject: Unrelated Existing\r\nDate: Mon, 06 Jul 2026 14:00:00 +0000\r\nMessage-ID: <unrelated-x@example.test>\r\n\r\nMust not be deleted\r\n")

	tgtSrv := imaptest.New(t, imaptest.Options{
		Users: map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 10,
				Messages: []imaptest.Message{
					// Existing A has only \Seen on target, while snapshot has \Flagged+\Answered.
					// Its state on the target MUST remain unchanged.
					{UID: 1, InternalDate: t1, Flags: []string{`\Seen`}, Body: bodyExistingA},
					{UID: 2, InternalDate: t5, Flags: []string{`\Seen`}, Body: bodyUnrelatedX},
				},
			},
			{
				Name:        "Gesendete Objekte",
				Delimiter:   '/',
				Attrs:       []string{`\Sent`},
				UIDValidity: 20,
				Messages: []imaptest.Message{
					// Existing B without Message-ID; matched by Date + From + Subject + Size.
					{UID: 1, InternalDate: t3, Flags: []string{`\Seen`}, Body: bodyExistingBNoID},
				},
			},
		},
	})

	specs := []mailTestMessageSpec{
		{
			folder: "/INBOX", relPath: "INBOX/10-1.eml", body: bodyExistingA,
			receivedAt: t1, flags: []string{`\Flagged`, `\Answered`},
			messageID: "<existing-a@example.test>", sender: "alice@example.test", subject: "Existing A", sentDate: "Wed, 01 Jul 2026 09:00:00 +0000",
		},
		{
			folder: "/INBOX", relPath: "INBOX/10-2.eml", body: bodyMissingC,
			receivedAt: t2, flags: []string{`\Seen`, `\Flagged`}, keywords: []string{`$Important`},
			messageID: "<missing-c@example.test>", sender: "bob@example.test", subject: "Missing C", sentDate: "Thu, 02 Jul 2026 10:00:00 +0000",
		},
		{
			folder: "/Sent", relPath: "Sent/20-1.eml", body: bodyExistingBNoID,
			receivedAt: t3, flags: []string{`\Flagged`},
			messageID: "", sender: "me@example.test", subject: "Existing Sent Without ID", sentDate: "Fri, 03 Jul 2026 11:00:00 +0000",
		},
		{
			folder: "/Sent", relPath: "Sent/20-2.eml", body: bodyMissingD,
			receivedAt: t4, flags: []string{`\Seen`},
			messageID: "<missing-d@example.test>", sender: "me@example.test", subject: "Missing Sent D", sentDate: "Sat, 04 Jul 2026 12:00:00 +0000",
		},
		{
			folder: "/Projects", relPath: "Projects/30-1.eml", body: bodyMissingE,
			receivedAt: t5, flags: []string{`\Answered`},
			messageID: "<missing-e@example.test>", sender: "pm@example.test", subject: "Project Update", sentDate: "Sun, 05 Jul 2026 13:00:00 +0000",
		},
	}

	mapping := db.StringMap{
		"/INBOX":    "/INBOX",
		"/Sent":     "/Gesendete Objekte",
		"/Projects": "/Archive/Projects",
	}
	repo, rStore := buildMailTestSnapshot(t, 1, "/", "secret", []string{"INBOX", "Sent", "Projects"}, specs)
	rStore.preview.MailFolderMapping = mapping
	rStore.job.MailFolderMapping = mapping

	coord := mustNewTestCoordinator(t, Config{
		Store:         rStore,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"), nil
		},
	})

	// Phase 1: Preview
	worked, err := coord.PollOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("preview PollOnce worked=%v err=%v", worked, err)
	}
	if rStore.previewStats == nil {
		t.Fatal("expected preview stats to be persisted")
	}
	if rStore.previewStats.Files != 5 {
		t.Fatalf("preview Files = %d, want 5", rStore.previewStats.Files)
	}
	if rStore.previewStats.ExistingFiles != 2 || rStore.previewStats.ExpectedSkips != 2 {
		t.Fatalf("preview ExistingFiles=%d ExpectedSkips=%d, want 2 and 2", rStore.previewStats.ExistingFiles, rStore.previewStats.ExpectedSkips)
	}
	if added := rStore.previewStats.Files - rStore.previewStats.ExpectedSkips - rStore.previewStats.UnavailableItems; added != 3 {
		t.Fatalf("preview added messages = %d, want 3", added)
	}
	if rStore.previewStats.MergeableDirectories != 2 {
		t.Fatalf("preview MergeableDirectories = %d, want 2 (/INBOX and /Gesendete Objekte)", rStore.previewStats.MergeableDirectories)
	}

	// Phase 2: Execute restore
	for i := 0; i < 40; i++ {
		worked, err = coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	// INBOX: existing A (flags unchanged!), unrelated X (not deleted!), and missing C (added).
	inboxMsgs := testMailboxMessages(tgtSrv, "INBOX")
	if len(inboxMsgs) != 3 {
		t.Fatalf("INBOX message count = %d, want 3 (existing A, unrelated X, added C)", len(inboxMsgs))
	}
	if !bytes.Equal(inboxMsgs[0].Body, bodyExistingA) {
		t.Fatalf("INBOX[0] should remain existing A")
	}
	if slices.Contains(inboxMsgs[0].Flags, `\Flagged`) || slices.Contains(inboxMsgs[0].Flags, `\Answered`) || !slices.Contains(inboxMsgs[0].Flags, `\Seen`) {
		t.Fatalf("existing A flags were modified: got %v, want only \\Seen", inboxMsgs[0].Flags)
	}
	if !bytes.Equal(inboxMsgs[1].Body, bodyUnrelatedX) {
		t.Fatalf("unrelated message X must not be deleted or overwritten")
	}
	if !bytes.Equal(inboxMsgs[2].Body, bodyMissingC) || !inboxMsgs[2].InternalDate.UTC().Equal(t2) {
		t.Fatalf("missing C was not restored properly: date=%v", inboxMsgs[2].InternalDate.UTC())
	}
	if !slices.Contains(inboxMsgs[2].Flags, `\Seen`) || !slices.Contains(inboxMsgs[2].Flags, `\Flagged`) || !slices.Contains(inboxMsgs[2].Flags, `$Important`) {
		t.Fatalf("missing C flags/keywords = %v, want \\Seen, \\Flagged, $Important", inboxMsgs[2].Flags)
	}

	// Gesendete Objekte: existing B (flags unchanged!) and missing D (added).
	sentMsgs := testMailboxMessages(tgtSrv, "Gesendete Objekte")
	if len(sentMsgs) != 2 {
		t.Fatalf("Gesendete Objekte count = %d, want 2", len(sentMsgs))
	}
	if slices.Contains(sentMsgs[0].Flags, `\Flagged`) || !slices.Contains(sentMsgs[0].Flags, `\Seen`) {
		t.Fatalf("existing B flags were modified: got %v, want only \\Seen", sentMsgs[0].Flags)
	}
	if !bytes.Equal(sentMsgs[1].Body, bodyMissingD) || !sentMsgs[1].InternalDate.UTC().Equal(t4) {
		t.Fatalf("missing D was not restored into Gesendete Objekte")
	}

	// Custom mapped folder /Projects -> /Archive/Projects
	projMsgs := testMailboxMessages(tgtSrv, "Archive/Projects")
	if len(projMsgs) != 1 || !bytes.Equal(projMsgs[0].Body, bodyMissingE) || !projMsgs[0].InternalDate.UTC().Equal(t5) {
		t.Fatalf("Archive/Projects messages = %d, want 1 (missing E)", len(projMsgs))
	}
	// Unmapped source folders must NOT have been created on the target.
	if unmappedSent := testMailboxMessages(tgtSrv, "Sent"); len(unmappedSent) != 0 {
		t.Fatalf("unmapped Sent folder should not receive messages, got %d", len(unmappedSent))
	}
	if unmappedProj := testMailboxMessages(tgtSrv, "Projects"); len(unmappedProj) != 0 {
		t.Fatalf("unmapped Projects folder should not receive messages, got %d", len(unmappedProj))
	}

	// Verify skipped restore items recorded RESTORE_TARGET_EXISTS.
	var skipped, completed int
	for _, it := range rStore.items {
		if it.IsDir {
			continue
		}
		if it.Status == "SKIPPED" && it.ErrorCode.String == "RESTORE_TARGET_EXISTS" {
			skipped++
		}
		if it.Status == "COMPLETED" {
			completed++
		}
	}
	if skipped != 2 || completed != 3 {
		t.Fatalf("restore items skipped=%d completed=%d, want 2 and 3", skipped, completed)
	}
}

type rateLimitAfterFirstAppendTarget struct {
	*storage.IMAPProvider
	srv        *imaptest.Server
	appended   int
	limitAfter int
}

func (t *rateLimitAfterFirstAppendTarget) AppendMailMessage(ctx context.Context, folder string, body io.Reader, size int64, opts storage.MailAppendOptions) (storage.MailAppendResult, error) {
	if t.limitAfter > 0 && t.appended >= t.limitAfter {
		t.srv.SetRateLimit(true, "Daily upload limit exceeded")
	}
	res, err := t.IMAPProvider.AppendMailMessage(ctx, folder, body, size, opts)
	if err != nil {
		return storage.MailAppendResult{}, err
	}
	t.appended++
	return res, nil
}

func TestMailRestorePausesAtProviderLimitAndResumesWithoutLosingProgress(t *testing.T) {
	body1 := []byte("Message-ID: <rl-r1@example.test>\r\nDate: Tue, 10 Mar 2026 08:00:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: First Restore\r\n\r\nBody one.\r\n")
	body2 := []byte("Message-ID: <rl-r2@example.test>\r\nDate: Tue, 10 Mar 2026 09:00:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Second Restore\r\n\r\nBody two.\r\n")

	specs := []mailTestMessageSpec{
		{
			folder:     "/INBOX",
			relPath:    "INBOX/1-1.eml",
			body:       body1,
			receivedAt: time.Date(2026, 3, 10, 8, 5, 0, 0, time.UTC),
			flags:      []string{`\Seen`},
			messageID:  "<rl-r1@example.test>",
			sender:     "Alice <alice@example.test>",
			subject:    "First Restore",
			sentDate:   "Tue, 10 Mar 2026 08:00:00 +0000",
		},
		{
			folder:     "/INBOX",
			relPath:    "INBOX/1-2.eml",
			body:       body2,
			receivedAt: time.Date(2026, 3, 10, 9, 5, 0, 0, time.UTC),
			flags:      []string{`\Flagged`},
			messageID:  "<rl-r2@example.test>",
			sender:     "Bob <bob@example.test>",
			subject:    "Second Restore",
			sentDate:   "Tue, 10 Mar 2026 09:00:00 +0000",
		},
	}

	tgtSrv := imaptest.New(t, imaptest.Options{
		Users:     map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})
	repo, rStore := buildMailTestSnapshot(t, 1, "/Restored 2027-01-01", "secret", []string{"INBOX"}, specs)
	rStore.preview = nil

	totalAppended := 0
	limitArmed := true
	coord := mustNewTestCoordinator(t, Config{
		Store:         rStore,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			limitAfter := 0
			if limitArmed {
				limitAfter = 1
			}
			return &rateLimitAfterFirstAppendTarget{
				IMAPProvider: newTestIMAPTarget(t, tgtSrv, "alice@example.test", "secret"),
				srv:          tgtSrv,
				appended:     totalAppended,
				limitAfter:   limitAfter,
			}, nil
		},
	})

	beforePause := time.Now().UTC()
	for i := 0; i < 10; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("PollOnce #%d: %v", i, err)
		}
		totalAppended = len(testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX"))
		if !worked {
			break
		}
	}

	if rStore.runStatus != "WAITING_RATE_LIMIT" {
		t.Fatalf("after limit: runStatus = %q, want WAITING_RATE_LIMIT", rStore.runStatus)
	}
	if !rStore.run.ResumeAfter.Valid || !rStore.run.ResumeAfter.Time.After(beforePause) {
		t.Fatalf("run.ResumeAfter = %+v, want valid future timestamp", rStore.run.ResumeAfter)
	}
	var completedCount, pendingCount int
	for _, it := range rStore.items {
		if it.IsDir {
			continue
		}
		switch it.Status {
		case "COMPLETED":
			completedCount++
		case "PENDING":
			pendingCount++
			if it.Attempts != 0 {
				t.Fatalf("rate-limited item attempts = %d, want 0", it.Attempts)
			}
		}
	}
	if completedCount != 1 || pendingCount != 1 {
		t.Fatalf("after pause: completed=%d pending=%d, want 1 and 1", completedCount, pendingCount)
	}

	if worked, err := coord.PollOnce(context.Background()); err != nil || worked {
		t.Fatalf("PollOnce before resume_after = (%v, %v), want (false, nil)", worked, err)
	}

	limitArmed = false
	tgtSrv.SetRateLimit(false, "")
	rStore.run.ResumeAfter = sql.NullTime{Time: time.Now().UTC().Add(-time.Minute), Valid: true}

	for i := 0; i < 10; i++ {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("resume PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}
	if rStore.runStatus != "COMPLETED" {
		t.Fatalf("after resume: runStatus = %q, want COMPLETED", rStore.runStatus)
	}
	restored := testMailboxMessages(tgtSrv, "Restored 2027-01-01/INBOX")
	if len(restored) != 2 {
		t.Fatalf("restored message count = %d, want 2", len(restored))
	}
}

func TestMailRestoreRefreshesExpiredOAuthTokenOnResume(t *testing.T) {
	enc := func(val, domain string) string {
		e, err := crypto.EncryptWithDomain(val, encryptedTestSecret, domain)
		if err != nil {
			t.Fatalf("EncryptWithDomain: %v", err)
		}
		return e
	}
	storedAccess := enc("expired-restore-access", crypto.DomainOAuthAccessToken)
	storedRefresh := sql.NullString{String: enc("restore-refresh", crypto.DomainOAuthRefreshToken), Valid: true}
	storedExp := sql.NullTime{Time: time.Now().Add(-15 * time.Minute), Valid: true}

	store := &oauthResumeRestoreStore{
		access:    storedAccess,
		refresh:   storedRefresh,
		expiresAt: storedExp,
	}
	var refreshedCount int
	coord := &Coordinator{
		store:         store,
		encryptionKey: encryptedTestSecret,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			EncryptionKey: encryptedTestSecret,
			Refresh: func(_ context.Context, provider, refreshToken string) (*oauth.TokenResponse, error) {
				if provider != "outlook" || refreshToken != "restore-refresh" {
					t.Errorf("Refresh(%q, %q) unexpected", provider, refreshToken)
				}
				refreshedCount++
				return &oauth.TokenResponse{
					AccessToken:  "fresh-restore-access",
					RefreshToken: "fresh-restore-refresh",
					ExpiresIn:    3600,
				}, nil
			},
		}),
	}
	freshEnc, err := coord.ensureFreshRestoreTargetOAuthToken(context.Background(), "user-1", "run-oauth", "outlook", "oauth://outlook", oauth.StoredToken{
		Access:    storedAccess,
		Refresh:   storedRefresh,
		ExpiresAt: storedExp,
	})
	if err != nil {
		t.Fatalf("ensureFreshRestoreTargetOAuthToken() error = %v", err)
	}
	if refreshedCount != 1 {
		t.Fatalf("refreshedCount = %d, want 1", refreshedCount)
	}
	plain, err := crypto.DecryptWithDomain(freshEnc, encryptedTestSecret, crypto.DomainOAuthAccessToken)
	if err != nil || plain != "fresh-restore-access" {
		t.Fatalf("decrypted access token = (%q, %v), want fresh-restore-access", plain, err)
	}
}

type oauthResumeRestoreStore struct {
	stubStore
	access    string
	refresh   sql.NullString
	expiresAt sql.NullTime
}

func (s *oauthResumeRestoreStore) GetRestoreRunCredentialSnapshotContext(context.Context, string) (string, sql.NullString, sql.NullTime, error) {
	return s.access, s.refresh, s.expiresAt, nil
}
func (s *oauthResumeRestoreStore) RestoreRunTokenSink(string) db.OAuthTokenSink { return s }
func (s *oauthResumeRestoreStore) Persist(_ context.Context, tokens db.EncryptedOAuthTokens, _ string) error {
	s.access = tokens.Access
	s.refresh = tokens.NullRefresh()
	s.expiresAt = tokens.NullExpiresAt()
	return nil
}
