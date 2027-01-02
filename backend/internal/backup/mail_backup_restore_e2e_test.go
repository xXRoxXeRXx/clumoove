package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/restore"
	"backend/internal/storage"
)

const e2eMailEncryptionSecret = "the-e2e-mail-restore-encryption-secret-32-bytes"

type mapRepoSource struct {
	files map[string][]byte
}

func (r *mapRepoSource) Close() error                       { return nil }
func (r *mapRepoSource) Connect(context.Context) (bool, error) { return true, nil }
func (r *mapRepoSource) StreamDownload(_ context.Context, _, p string) (io.ReadCloser, error) {
	b, ok := r.files[p]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(b))), nil
}

// e2eMailRestoreStore bridges snapshots produced by backup.Coordinator into
// restore.Coordinator without requiring an external PostgreSQL instance.
type e2eMailRestoreStore struct {
	restore.Store
	mu           sync.Mutex
	repoConn     *db.BackupRepositoryConnection
	runTarget    *db.RestoreRunTargetConnection
	dataKeys     db.RestoreDataKeys
	preview      *db.RestorePreview
	previewStats *db.RestorePreviewStats
	previewErr   string
	previewItems []db.RestorePreviewItem
	blocksByPath map[string][]db.RestoreItemBlock
	hashesByPath map[string][]byte

	job          *db.RestoreJob
	run          *db.RestoreRun
	runQueued    bool
	items        []*db.RestoreItem
	nextItemIdx  int
	runStatus    string
	runErrorCode string
}

func newE2EMailRestoreStore(
	t *testing.T,
	formatVersion int,
	repoID string,
	targetRoot string,
	targetUser, targetPass string,
	previewItems []db.RestorePreviewItem,
	blocksByPath map[string][]db.RestoreItemBlock,
	hashesByPath map[string][]byte,
	dataKeys db.RestoreDataKeys,
) *e2eMailRestoreStore {
	t.Helper()
	targetPassEnc, err := crypto.EncryptWithDomain(targetPass, e2eMailEncryptionSecret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt target password: %v", err)
	}
	return &e2eMailRestoreStore{
		repoConn: &db.BackupRepositoryConnection{
			BackupJobID:   "bjob-e2e-mail",
			FormatVersion: formatVersion,
			RepositoryID:  repoID,
			UserID:        "user-e2e",
			Provider:      "local",
			URL:           "local:///",
		},
		runTarget: &db.RestoreRunTargetConnection{
			BackupJobID:             "bjob-e2e-mail",
			ResourceType:            db.MailBackupResourceType,
			TargetProvider:          "imap",
			TargetURL:               "imaps://localhost:993",
			TargetUsername:          targetUser,
			TargetRoot:              targetRoot,
			ConflictStrategy:        "SKIP",
			TargetPasswordEncrypted: targetPassEnc,
			TargetCaseSensitive:     true,
		},
		dataKeys: dataKeys,
		preview: &db.RestorePreview{
			ID:                      "prev-e2e",
			UserID:                  "user-e2e",
			BackupJobID:             "bjob-e2e-mail",
			BackupSnapshotID:        "snap-e2e",
			ResourceType:            db.MailBackupResourceType,
			SelectedPaths:           db.StringArray{""},
			TargetProvider:          "imap",
			TargetURL:               "imaps://localhost:993",
			TargetUsername:          targetUser,
			TargetPasswordEncrypted: sql.NullString{String: targetPassEnc, Valid: true},
			TargetRoot:              targetRoot,
			ConflictStrategy:        "SKIP",
			Status:                  "QUEUED",
		},
		previewItems: previewItems,
		blocksByPath: blocksByPath,
		hashesByPath: hashesByPath,
		job: &db.RestoreJob{
			ID:               "rjob-e2e",
			UserID:           "user-e2e",
			BackupJobID:      sql.NullString{String: "bjob-e2e-mail", Valid: true},
			BackupSnapshotID: sql.NullString{String: "snap-e2e", Valid: true},
			ResourceType:     db.MailBackupResourceType,
			SelectedPaths:    db.StringArray{""},
			TargetProvider:   "imap",
			TargetURL:        "imaps://localhost:993",
			TargetUsername:   targetUser,
			TargetRoot:       targetRoot,
			ConflictStrategy: "SKIP",
			Threads:          4,
		},
		run: &db.RestoreRun{
			ID:                  "rrun-e2e",
			RestoreJobID:        "rjob-e2e",
			Generation:          1,
			Status:              "QUEUED",
			TargetCaseSensitive: true,
		},
		runQueued: true,
		runStatus: "QUEUED",
	}
}

func (s *e2eMailRestoreStore) ExpireRestorePreviewsContext(context.Context) error          { return nil }
func (s *e2eMailRestoreStore) RecoverStaleRestorePlanningContext(context.Context) error    { return nil }
func (s *e2eMailRestoreStore) RecoverStaleRestoreItemsContext(context.Context) (int64, error) { return 0, nil }
func (s *e2eMailRestoreStore) ResumeDueRateLimitedRestoreRunsContext(context.Context, time.Time) (int, error) {
	return 0, nil
}
func (s *e2eMailRestoreStore) SkipBlockedRestoreItemsContext(context.Context) (int64, error)  { return 0, nil }
func (s *e2eMailRestoreStore) FinalizeCancellingRestoreRunsContext(context.Context) (int, error) { return 0, nil }
func (s *e2eMailRestoreStore) BackupRepositoryTokenSink(string) db.OAuthTokenSink          { return nil }
func (s *e2eMailRestoreStore) RestoreRunTokenSink(string) db.OAuthTokenSink                { return nil }
func (s *e2eMailRestoreStore) GetBackupRepositoryConnectionContext(context.Context, string) (*db.BackupRepositoryConnection, error) {
	return s.repoConn, nil
}
func (s *e2eMailRestoreStore) GetRestoreRunTargetConnectionContext(context.Context, string) (*db.RestoreRunTargetConnection, error) {
	return s.runTarget, nil
}
func (s *e2eMailRestoreStore) GetRestoreRunDataKeysContext(context.Context, string) (db.RestoreDataKeys, error) {
	return s.dataKeys, nil
}
func (s *e2eMailRestoreStore) GetRestoreRunCredentialSnapshotContext(context.Context, string) (string, sql.NullString, sql.NullTime, error) {
	return s.runTarget.TargetPasswordEncrypted, sql.NullString{}, sql.NullTime{}, nil
}
func (s *e2eMailRestoreStore) ClaimNextRestorePreviewForWorkerContext(context.Context, string) (*db.RestorePreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preview == nil || s.preview.Status != "QUEUED" {
		return nil, nil
	}
	s.preview.Status = "RUNNING"
	s.preview.CoordinatorGeneration++
	return s.preview, nil
}
func (s *e2eMailRestoreStore) RenewRestorePreviewLeaseContext(context.Context, string, int, string) (bool, error) {
	return true, nil
}
func (s *e2eMailRestoreStore) ListRestorePreviewItemsContext(context.Context, *db.RestorePreview) ([]db.RestorePreviewItem, error) {
	return s.previewItems, nil
}
func (s *e2eMailRestoreStore) CompleteRestorePreviewWithStatsFencedContext(_ context.Context, _ string, _ int, _ string, stats db.RestorePreviewStats) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := stats
	s.previewStats = &cp
	if s.preview != nil {
		s.preview.Status = "READY"
	}
	return true, nil
}
func (s *e2eMailRestoreStore) FailRestorePreviewFencedContext(_ context.Context, _ string, _ int, _, errCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.previewErr = errCode
	if s.preview != nil {
		s.preview.Status = "FAILED"
	}
	return nil
}
func (s *e2eMailRestoreStore) ClaimNextQueuedRestoreRunForWorkerContext(context.Context, string) (*db.RestoreJob, *db.RestoreRun, error) {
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
func (s *e2eMailRestoreStore) RenewRestorePlanningLeaseContext(context.Context, string, int, string) (bool, error) {
	return true, nil
}
func (s *e2eMailRestoreStore) ListRestoreRunSourceItemsContext(context.Context, *db.RestoreJob) ([]db.RestorePreviewItem, error) {
	return s.previewItems, nil
}
func (s *e2eMailRestoreStore) PlanRestoreRunContext(_ context.Context, _ *db.RestoreJob, run *db.RestoreRun, targets []db.RestoreTargetPath) (bool, error) {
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
			ID:                   fmt.Sprintf("e2e-ritem-%d", idx+1),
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
func (s *e2eMailRestoreStore) FailRestoreRunPlanningContext(_ context.Context, _ *db.RestoreRun, errCode string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runStatus = "FAILED"
	s.runErrorCode = errCode
	return true, nil
}
func (s *e2eMailRestoreStore) ClaimNextRestoreItemForWorkerContext(context.Context, string) (*db.RestoreItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStatus != "RUNNING" {
		return nil, nil
	}
	for s.nextItemIdx < len(s.items) {
		it := s.items[s.nextItemIdx]
		s.nextItemIdx++
		if it.Status == "PENDING" {
			it.Status = "RUNNING"
			return it, nil
		}
	}
	return nil, nil
}
func (s *e2eMailRestoreStore) HeartbeatRestoreItemContext(context.Context, db.Lease, string, string) (db.RestoreClaimState, error) {
	return db.RestoreClaimHeld, nil
}
func (s *e2eMailRestoreStore) ListRestoreItemBlocksContext(_ context.Context, itemID, _ string) ([]db.RestoreItemBlock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == itemID {
			return s.blocksByPath[it.SnapshotRelativePath], nil
		}
	}
	return nil, nil
}
func (s *e2eMailRestoreStore) ReserveRestoreTargetPathContext(context.Context, db.Lease, string, string, string) (bool, error) {
	return true, nil
}
func (s *e2eMailRestoreStore) SetRestoreItemTargetPathContext(context.Context, db.Lease, string, string) error {
	return nil
}
func (s *e2eMailRestoreStore) SetRestoreDirectoryTargetPathContext(context.Context, db.Lease, string, string, string) error {
	return nil
}
func (s *e2eMailRestoreStore) CompleteRestoreDirectoryContext(_ context.Context, lease db.Lease, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "COMPLETED"
		}
	}
	return nil
}
func (s *e2eMailRestoreStore) CompleteRestoreItemContext(_ context.Context, lease db.Lease, _ string, _ int64, verificationKind string) (bool, error) {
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
func (s *e2eMailRestoreStore) WarnRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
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
func (s *e2eMailRestoreStore) SkipRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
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
func (s *e2eMailRestoreStore) RetryRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) (bool, error) {
	return false, s.FailRestoreItemContext(context.Background(), lease, "", errorCode)
}
func (s *e2eMailRestoreStore) FailRestoreItemContext(_ context.Context, lease db.Lease, _, errorCode string) error {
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
func (s *e2eMailRestoreStore) FailRestoreRunContext(_ context.Context, lease db.Lease, _, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runStatus = "FAILED"
	s.runErrorCode = errorCode
	return nil
}
func (s *e2eMailRestoreStore) CancelRestoreItemContext(_ context.Context, lease db.Lease, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == lease.ID {
			it.Status = "CANCELLED"
		}
	}
	return nil
}
func (s *e2eMailRestoreStore) FinalizeCompletedRestoreRunsContext(context.Context) (int, error) {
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

// snapshotToRestoreData extracts restore preview items and block recipes from
// the snapshot produced by backup.Coordinator.
func snapshotToRestoreData(
	t *testing.T,
	bStore *inMemoryMailBackupStore,
) ([]db.RestorePreviewItem, map[string][]db.RestoreItemBlock, map[string][]byte) {
	t.Helper()
	snapItems := bStore.items[bStore.latestSnapshotID]
	previewItems := make([]db.RestorePreviewItem, 0, len(snapItems))
	blocksByPath := make(map[string][]db.RestoreItemBlock)
	hashesByPath := make(map[string][]byte)

	for _, it := range snapItems {
		var mtime sql.NullTime
		if !it.Mtime.IsZero() {
			mtime = sql.NullTime{Time: it.Mtime, Valid: true}
		}
		previewItems = append(previewItems, db.RestorePreviewItem{
			RelativePath: it.RelativePath,
			IsDir:        it.IsDir,
			SizeBytes:    it.SizeBytes,
			State:        it.State,
			SourceMTime:  mtime,
			Metadata:     append(json.RawMessage(nil), it.Metadata...),
		})
		if it.IsDir {
			continue
		}
		hashesByPath[it.RelativePath] = bytes.Clone(it.FileSHA256)
		var blocks []db.RestoreItemBlock
		for ord, blockID := range it.BlockIDs {
			rec := bStore.recorded[blockID]
			packID := bStore.blockPack[blockID]
			pk := bStore.packs[packID]
			blocks = append(blocks, db.RestoreItemBlock{
				Ordinal:       ord,
				PackPath:      pk.RemotePath,
				PackSHA256:    bytes.Clone(pk.SHA256),
				PackSizeBytes: pk.SizeBytes,
				PayloadOffset: rec.PayloadOffset,
				PayloadLength: rec.PayloadLength,
				BlockSHA256:   bytes.Clone(rec.Hash),
				PlaintextSize: rec.PlaintextSize,
				PackBlockID:   bytes.Clone(rec.PackBlockID),
				DataKeyID:     rec.DataKeyID,
			})
		}
		blocksByPath[it.RelativePath] = blocks
	}
	return previewItems, blocksByPath, hashesByPath
}

func TestMailBackupAndRestoreEndToEndToDifferentMailbox(t *testing.T) {
	t1 := time.Date(2026, 3, 10, 8, 15, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 2, 18, 45, 0, 0, time.UTC)
	msgInbox := []byte("Message-ID: <e2e-inbox@example.test>\r\nDate: Tue, 10 Mar 2026 08:10:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: Welcome Home\r\n\r\nOriginal body with signature.\r\n")
	msgProj := []byte("Message-ID: <e2e-proj@example.test>\r\nDate: Thu, 02 Apr 2026 18:40:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Q2 Architecture\r\n\r\nNested folder body.\r\n")
	msgJunk := []byte("Message-ID: <e2e-junk@example.test>\r\nDate: Thu, 02 Apr 2026 19:00:00 +0000\r\nFrom: Spam <spam@example.test>\r\nSubject: Buy Now\r\n\r\nSpam.\r\n")
	existingTarget := []byte("Message-ID: <keep-me@other.test>\r\nDate: Fri, 03 Apr 2026 10:00:00 +0000\r\nFrom: News <news@other.test>\r\nSubject: Existing\r\n\r\nMust not be touched.\r\n")

	// 1. Source mailbox (Account A).
	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"old@account-a.test": "src-pass"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 100,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Seen`, `\Flagged`, `$Important`}, InternalDate: t1, Body: msgInbox},
				},
			},
			{
				Name:        "Work/Projects",
				Delimiter:   '/',
				UIDValidity: 200,
				Messages: []imaptest.Message{
					{UID: 7, Flags: []string{`\Answered`, `ProjectA`}, InternalDate: t2, Body: msgProj},
				},
			},
			{
				Name:        "Junk",
				Attrs:       []string{`\Junk`},
				Delimiter:   '/',
				UIDValidity: 300,
				Messages:    []imaptest.Message{{UID: 1, Body: msgJunk}},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = db.MailBackupResourceType
	job.SelectedPaths = nil

	repoTarget := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-e2e-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	bStore := newInMemoryMailBackupStore(job, run)

	bCoord := mustNewTestCoordinator(t, Config{
		Store: bStore,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srcSrv, "old@account-a.test", "src-pass"), repoTarget, nil
		},
	})
	if worked, err := bCoord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("backup PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("backup run.State = %q, want COMPLETED", run.State)
	}
	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source mailbox received mutating commands: %v", srcSrv.MutatingCommands())
	}

	// 2. Original source account is now gone; restore into a completely different mailbox (Account B).
	srcSrv.Close()

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"new@account-b.test": "tgt-pass"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 900,
				Messages:    []imaptest.Message{{UID: 1, Flags: []string{`\Seen`}, InternalDate: t2, Body: existingTarget}},
			},
		},
	})

	previewItems, blocksByPath, hashesByPath := snapshotToRestoreData(t, bStore)
	rStore := newE2EMailRestoreStore(
		t, 1, job.RepositoryID, "/Restored 2027-01-02", "new@account-b.test", "tgt-pass",
		previewItems, blocksByPath, hashesByPath, nil,
	)

	rCoord, err := restore.NewCoordinator(restore.Config{
		Store:         rStore,
		EncryptionKey: e2eMailEncryptionSecret,
		OAuthLocker:   stubLocker{},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.PreviewTargetClient, error) {
			return newTestIMAPSource(t, tgtSrv, "new@account-b.test", "tgt-pass"), nil
		},
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RepositorySource, error) {
			return &mapRepoSource{files: repoTarget.files}, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RestoreTarget, error) {
			return newTestIMAPSource(t, tgtSrv, "new@account-b.test", "tgt-pass"), nil
		},
	})
	if err != nil {
		t.Fatalf("restore.NewCoordinator: %v", err)
	}

	for i := 0; i < 30; i++ {
		worked, err := rCoord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("restore PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	if rStore.previewStats == nil {
		t.Fatalf("expected preview stats, got err=%q", rStore.previewErr)
	}
	if rStore.previewStats.Files != 2 || rStore.previewStats.Directories != 3 {
		t.Fatalf("preview stats = %d messages / %d folders, want 2 / 3", rStore.previewStats.Files, rStore.previewStats.Directories)
	}
	if rStore.runStatus != "COMPLETED" {
		t.Fatalf("restore runStatus = %q (err=%q), want COMPLETED", rStore.runStatus, rStore.runErrorCode)
	}

	// Verify restored INBOX message content, received date, flags, and keywords.
	mbInbox, ok := tgtSrv.GetMailbox("Restored 2027-01-02/INBOX")
	if !ok || len(mbInbox.Messages) != 1 {
		t.Fatalf("Restored 2027-01-02/INBOX missing or wrong count: ok=%v", ok)
	}
	if !bytes.Equal(mbInbox.Messages[0].Body, msgInbox) {
		t.Fatalf("restored INBOX body mismatch")
	}
	if !mbInbox.Messages[0].InternalDate.UTC().Equal(t1) {
		t.Fatalf("restored INBOX date = %v, want %v", mbInbox.Messages[0].InternalDate.UTC(), t1)
	}
	for _, f := range []string{`\Seen`, `\Flagged`, `$Important`} {
		if !slices.Contains(mbInbox.Messages[0].Flags, f) {
			t.Fatalf("restored INBOX flags = %v, missing %q", mbInbox.Messages[0].Flags, f)
		}
	}

	// Verify restored Work/Projects message content, received date, flags, and keywords.
	mbProj, ok := tgtSrv.GetMailbox("Restored 2027-01-02/Work/Projects")
	if !ok || len(mbProj.Messages) != 1 {
		t.Fatalf("Restored 2027-01-02/Work/Projects missing or wrong count: ok=%v", ok)
	}
	if !bytes.Equal(mbProj.Messages[0].Body, msgProj) {
		t.Fatalf("restored Work/Projects body mismatch")
	}
	if !mbProj.Messages[0].InternalDate.UTC().Equal(t2) {
		t.Fatalf("restored Work/Projects date = %v, want %v", mbProj.Messages[0].InternalDate.UTC(), t2)
	}
	for _, f := range []string{`\Answered`, `ProjectA`} {
		if !slices.Contains(mbProj.Messages[0].Flags, f) {
			t.Fatalf("restored Work/Projects flags = %v, missing %q", mbProj.Messages[0].Flags, f)
		}
	}

	// Verify Junk was not backed up or restored, and target INBOX was untouched.
	if _, junkExists := tgtSrv.GetMailbox("Restored 2027-01-02/Junk"); junkExists {
		t.Fatalf("Junk folder should not have been restored")
	}
	mbOrigInbox, _ := tgtSrv.GetMailbox("INBOX")
	if len(mbOrigInbox.Messages) != 1 || !bytes.Equal(mbOrigInbox.Messages[0].Body, existingTarget) {
		t.Fatalf("pre-existing message in target INBOX was modified")
	}
}

func TestMailBackupEncryptedAndImportedCatalogCopyRestoreEndToEnd(t *testing.T) {
	t1 := time.Date(2026, 5, 12, 11, 20, 0, 0, time.UTC)
	body := []byte("Message-ID: <enc-cat@example.test>\r\nDate: Tue, 12 May 2026 11:15:00 +0000\r\nFrom: CEO <ceo@example.test>\r\nSubject: Board Minutes\r\n\r\nConfidential minutes.\r\n")
	passphrase := []byte("correct-horse-battery-staple-mail")

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"alice@orig.test": "src-pass"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 42,
				Messages: []imaptest.Message{
					{UID: 9, Flags: []string{`\Seen`, `\Draft`, `$Confidential`}, InternalDate: t1, Body: body},
				},
			},
		},
	})

	job := formatTestJob(int(backuprepo.FormatVersionEncrypted))
	kp, err := backuprepo.GenerateKeyPair(job.RepositoryID, passphrase)
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	job.EncryptionPublicKey = kp.PublicKey
	job.SourceProvider = "imap"
	job.TargetProvider = "nextcloud"
	job.ResourceType = db.MailBackupResourceType
	job.SelectedPaths = db.StringArray{"/INBOX"}

	repoTarget := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-enc-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	bStore := newInMemoryMailBackupStore(job, run)

	bCoord := mustNewTestCoordinator(t, Config{
		Store: bStore,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestIMAPSource(t, srcSrv, "alice@orig.test", "src-pass"), repoTarget, nil
		},
	})
	if worked, err := bCoord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("encrypted backup PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("encrypted backup run.State = %q, want COMPLETED", run.State)
	}
	srcSrv.Close()

	// Write an encrypted catalog copy (ADR 0002) and read it back as a new
	// Clumoove instance would during import, then restore solely from the
	// imported catalog records and repository packs.
	var catalogBuf bytes.Buffer
	cw, err := backuprepo.NewCatalogWriterForVersion(&catalogBuf, job.RepositoryID, 1, backuprepo.CatalogVersionForResourceType(job.ResourceType), kp)
	if err != nil {
		t.Fatalf("NewCatalogWriterForVersion: %v", err)
	}
	enc := json.NewEncoder(cw)
	writeRec := func(rec db.BackupCatalogRecord) {
		t.Helper()
		if err := enc.Encode(rec); err != nil {
			t.Fatalf("Encode catalog record: %v", err)
		}
	}
	writeRec(db.BackupCatalogRecord{
		Job: &db.BackupCatalogJob{
			SourceProvider: job.SourceProvider,
			ResourceType:   job.ResourceType,
			SelectedPaths:  []string{"/INBOX"},
		},
	})

	for keyID, wrapped := range bStore.dataKeys {
		writeRec(db.BackupCatalogRecord{Key: &db.BackupCatalogKey{ID: keyID, Wrapped: wrapped}})
	}
	packIndex := map[string]int{}
	packPathByOrd := map[int]string{}
	packOrd := 0
	for packID, pk := range bStore.packs {
		packIndex[packID] = packOrd
		packPathByOrd[packOrd] = pk.RemotePath
		writeRec(db.BackupCatalogRecord{Pack: &db.BackupCatalogPack{
			SHA256: pk.SHA256,
			Size:   pk.SizeBytes,
		}})
		packOrd++
	}
	blockIndex := map[string]int{}
	blockOrd := 0
	for blockID, rec := range bStore.recorded {
		blockIndex[blockID] = blockOrd
		writeRec(db.BackupCatalogRecord{Block: &db.BackupCatalogBlock{
			Pack:          packIndex[bStore.blockPack[blockID]],
			SHA256:        rec.Hash,
			PackBlockID:   rec.PackBlockID,
			DataKeyID:     rec.DataKeyID,
			Offset:        rec.PayloadOffset,
			Length:        rec.PayloadLength,
			PlaintextSize: rec.PlaintextSize,
		}})
		blockOrd++
	}
	writeRec(db.BackupCatalogRecord{Snapshot: &db.BackupCatalogSnapshot{
		State:         "READY",
		SelectedRoots: []string{"/INBOX"},
		CreatedAt:     time.Now().UTC(),
	}})
	for _, it := range bStore.items[bStore.latestSnapshotID] {
		var blkRefs []int
		for _, bid := range it.BlockIDs {
			blkRefs = append(blkRefs, blockIndex[bid])
		}
		var mtime *time.Time
		if !it.Mtime.IsZero() {
			mt := it.Mtime
			mtime = &mt
		}
		writeRec(db.BackupCatalogRecord{Item: &db.BackupCatalogItem{
			Path:     it.RelativePath,
			IsDir:    it.IsDir,
			Size:     it.SizeBytes,
			Mtime:    mtime,
			Metadata: it.Metadata,
			State:    it.State,
			SHA256:   it.FileSHA256,
			Blocks:   blkRefs,
		}})
	}
	if err := cw.Close(); err != nil {
		t.Fatalf("CatalogWriter.Close: %v", err)
	}

	// Import side: open private key with passphrase and parse catalog copy.
	privKey, err := kp.Unlock(job.RepositoryID, passphrase)
	if err != nil {
		t.Fatalf("KeyPair.Unlock: %v", err)
	}
	defer privKey.Destroy()
	catReader := bytes.NewReader(catalogBuf.Bytes())
	header, err := backuprepo.ReadCatalogHeader(catReader)
	if err != nil {
		t.Fatalf("ReadCatalogHeader: %v", err)
	}
	catKey, err := privKey.UnwrapCatalogKey(header)
	if err != nil {
		t.Fatalf("UnwrapCatalogKey: %v", err)
	}
	plainCatalog, err := backuprepo.OpenCatalog(catReader, header, catKey)
	if err != nil {
		t.Fatalf("OpenCatalog: %v", err)
	}

	var (
		importedResourceType string
		importedKeys         []db.BackupCatalogKey
		importedPacks        []db.BackupCatalogPack
		importedBlocks       []db.BackupCatalogBlock
		importedItems        []db.BackupCatalogItem
	)
	dec := json.NewDecoder(plainCatalog)
	for {
		var rec db.BackupCatalogRecord
		err := dec.Decode(&rec)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Decode imported catalog record: %v", err)
		}
		switch {
		case rec.Job != nil:
			importedResourceType = rec.Job.ResourceType
		case rec.Key != nil:
			importedKeys = append(importedKeys, *rec.Key)
		case rec.Pack != nil:
			importedPacks = append(importedPacks, *rec.Pack)
		case rec.Block != nil:
			importedBlocks = append(importedBlocks, *rec.Block)
		case rec.Item != nil:
			importedItems = append(importedItems, *rec.Item)
		}
	}
	if importedResourceType != db.MailBackupResourceType {
		t.Fatalf("importedResourceType = %q, want %q", importedResourceType, db.MailBackupResourceType)
	}

	runDataKeys := make(db.RestoreDataKeys, len(importedKeys))
	for _, k := range importedKeys {
		dk, err := privKey.UnwrapDataKey(k.ID, k.Wrapped)
		if err != nil {
			t.Fatalf("UnwrapDataKey(%q): %v", k.ID, err)
		}
		enc, err := crypto.EncryptWithDomain(string(dk.Bytes()), e2eMailEncryptionSecret, crypto.DomainRestoreDataKey)
		if err != nil {
			t.Fatalf("EncryptWithDomain data key: %v", err)
		}
		runDataKeys[k.ID] = enc
	}

	previewItems := make([]db.RestorePreviewItem, 0, len(importedItems))
	blocksByPath := make(map[string][]db.RestoreItemBlock)
	hashesByPath := make(map[string][]byte)
	for _, it := range importedItems {
		var mt sql.NullTime
		if it.Mtime != nil {
			mt = sql.NullTime{Time: *it.Mtime, Valid: true}
		}
		previewItems = append(previewItems, db.RestorePreviewItem{
			RelativePath: it.Path,
			IsDir:        it.IsDir,
			SizeBytes:    it.Size,
			State:        it.State,
			SourceMTime:  mt,
			Metadata:     it.Metadata,
		})
		if it.IsDir {
			continue
		}
		hashesByPath[it.Path] = it.SHA256
		for ord, bIdx := range it.Blocks {
			blk := importedBlocks[bIdx]
			pk := importedPacks[blk.Pack]
			blocksByPath[it.Path] = append(blocksByPath[it.Path], db.RestoreItemBlock{
				Ordinal:       ord,
				PackPath:      packPathByOrd[blk.Pack],
				PackSHA256:    pk.SHA256,
				PackSizeBytes: pk.Size,
				PayloadOffset: blk.Offset,
				PayloadLength: blk.Length,
				BlockSHA256:   blk.SHA256,
				PlaintextSize: blk.PlaintextSize,
				PackBlockID:   blk.PackBlockID,
				DataKeyID:     blk.DataKeyID,
			})
		}
	}

	// Restore from imported catalog copy into a new mailbox using German dated folder.
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:   imaptest.ModeImplicitTLS,
		Users:     map[string]string{"recovered@new.test": "new-pass"},
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})
	rStore := newE2EMailRestoreStore(
		t, int(backuprepo.FormatVersionEncrypted), job.RepositoryID,
		"/Wiederhergestellt 2027-01-02", "recovered@new.test", "new-pass",
		previewItems, blocksByPath, hashesByPath, runDataKeys,
	)
	rCoord, err := restore.NewCoordinator(restore.Config{
		Store:         rStore,
		EncryptionKey: e2eMailEncryptionSecret,
		OAuthLocker:   stubLocker{},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.PreviewTargetClient, error) {
			return newTestIMAPSource(t, tgtSrv, "recovered@new.test", "new-pass"), nil
		},
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RepositorySource, error) {
			return &mapRepoSource{files: repoTarget.files}, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RestoreTarget, error) {
			return newTestIMAPSource(t, tgtSrv, "recovered@new.test", "new-pass"), nil
		},
	})
	if err != nil {
		t.Fatalf("restore.NewCoordinator: %v", err)
	}

	for i := 0; i < 30; i++ {
		worked, err := rCoord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("restore PollOnce #%d: %v", i, err)
		}
		if !worked {
			break
		}
	}
	if rStore.runStatus != "COMPLETED" {
		t.Fatalf("imported catalog restore runStatus = %q (err=%q), want COMPLETED", rStore.runStatus, rStore.runErrorCode)
	}

	mb, ok := tgtSrv.GetMailbox("Wiederhergestellt 2027-01-02/INBOX")
	if !ok || len(mb.Messages) != 1 {
		t.Fatalf("Wiederhergestellt 2027-01-02/INBOX missing or wrong count: ok=%v", ok)
	}
	if !bytes.Equal(mb.Messages[0].Body, body) {
		t.Fatalf("restored encrypted body mismatch")
	}
	if !mb.Messages[0].InternalDate.UTC().Equal(t1) {
		t.Fatalf("restored date = %v, want %v", mb.Messages[0].InternalDate.UTC(), t1)
	}
	for _, f := range []string{`\Seen`, `\Draft`, `$Confidential`} {
		if !slices.Contains(mb.Messages[0].Flags, f) {
			t.Fatalf("restored flags = %v, missing %q", mb.Messages[0].Flags, f)
		}
	}
}
