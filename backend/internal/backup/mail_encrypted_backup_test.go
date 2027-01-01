package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

// mailCatalogCopyStore adapts inMemoryMailBackupStore to catalogCopyStore so we
// can test exporting a real encrypted mail backup's catalog copy to a target.
type mailCatalogCopyStore struct {
	store     *inMemoryMailBackupStore
	keys      backuprepo.KeyPair
	last      db.BackupCatalogCopy
	confirmed int
}

func (s *mailCatalogCopyStore) GetBackupCatalogCopyContext(context.Context, string) (db.BackupCatalogCopy, bool, error) {
	return s.last, len(s.store.snapshots) > 0, nil
}

func (s *mailCatalogCopyStore) GetBackupKeysContext(context.Context, string, string) (*db.BackupKeys, error) {
	return &db.BackupKeys{KeyPair: s.keys}, nil
}

func (s *mailCatalogCopyStore) ExportBackupCatalogContext(_ context.Context, _ string, emit func(db.BackupCatalogRecord) error) (int, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()

	jobRec := &db.BackupCatalogJob{
		SourceProvider: s.store.job.SourceProvider,
		SelectedPaths:  append([]string(nil), s.store.job.SelectedPaths...),
	}
	if rt := s.store.job.EffectiveResourceType(); rt != db.DefaultBackupResourceType {
		jobRec.ResourceType = rt
	}
	if err := emit(db.BackupCatalogRecord{Job: jobRec}); err != nil {
		return 0, err
	}
	for id, wrapped := range s.store.dataKeys {
		if err := emit(db.BackupCatalogRecord{Key: &db.BackupCatalogKey{ID: id, Wrapped: wrapped}}); err != nil {
			return 0, err
		}
	}
	packIndex := map[string]int{}
	for _, p := range s.store.packs {
		packIndex[p.ID] = len(packIndex)
		if err := emit(db.BackupCatalogRecord{Pack: &db.BackupCatalogPack{SHA256: p.SHA256, Size: p.SizeBytes}}); err != nil {
			return 0, err
		}
	}
	blockIndex := map[string]int{}
	for id, b := range s.store.recorded {
		blockIndex[id] = len(blockIndex)
		if err := emit(db.BackupCatalogRecord{Block: &db.BackupCatalogBlock{
			Pack:          packIndex[s.store.blockPack[id]],
			Offset:        b.PayloadOffset,
			Length:        b.PayloadLength,
			PlaintextSize: b.PlaintextSize,
			SHA256:        b.Hash,
			PackBlockID:   b.PackBlockID,
			DataKeyID:     b.DataKeyID,
		}}); err != nil {
			return 0, err
		}
	}
	for id, snap := range s.store.snapshots {
		if snap.State != "READY" && snap.State != "PARTIAL" {
			continue
		}
		if err := emit(db.BackupCatalogRecord{Snapshot: &db.BackupCatalogSnapshot{
			State:         snap.State,
			CreatedAt:     snap.CreatedAt,
			SelectedRoots: append([]string(nil), s.store.job.SelectedPaths...),
			TotalFiles:    snap.TotalFiles,
			TotalDirs:     snap.TotalDirs,
			TotalBytes:    snap.TotalBytes,
		}}); err != nil {
			return 0, err
		}
		for _, item := range s.store.items[id] {
			var blocks []int
			for _, bid := range item.BlockIDs {
				blocks = append(blocks, blockIndex[bid])
			}
			var mtime *time.Time
			if !item.Mtime.IsZero() {
				t := item.Mtime.UTC()
				mtime = &t
			}
			if err := emit(db.BackupCatalogRecord{Item: &db.BackupCatalogItem{
				Path:     item.RelativePath,
				IsDir:    item.IsDir,
				Size:     item.SizeBytes,
				Mtime:    mtime,
				Metadata: append(json.RawMessage(nil), item.Metadata...),
				SHA256:   append([]byte(nil), item.FileSHA256...),
				State:    item.State,
				Blocks:   blocks,
			}}); err != nil {
				return 0, err
			}
		}
	}
	return 0, nil
}

func (s *mailCatalogCopyStore) RecordBackupCatalogCopyContext(_ context.Context, _ string, stored db.BackupCatalogCopy) error {
	s.last = stored
	return nil
}

func (s *mailCatalogCopyStore) ConfirmBackupCatalogCopiesContext(context.Context, string, []byte) error {
	s.confirmed++
	return nil
}

// recordingImportStore collects every decoded record from an import.
type recordingImportStore struct {
	copies  db.BackupImportCopies
	records []db.BackupCatalogRecord
	failure string
}

func (s *recordingImportStore) GetBackupImportCopiesContext(context.Context, string) (db.BackupImportCopies, error) {
	return s.copies, nil
}

func (s *recordingImportStore) ImportBackupCatalogContext(_ context.Context, _ db.Lease, _ string, next func(*db.BackupCatalogRecord) error) error {
	var records []db.BackupCatalogRecord
	for {
		var record db.BackupCatalogRecord
		if err := next(&record); errors.Is(err, io.EOF) {
			s.records = records
			return nil
		} else if err != nil {
			return err
		}
		records = append(records, record)
	}
}

func (s *recordingImportStore) FailBackupImportContext(_ context.Context, _ db.Lease, _, code string) error {
	s.failure = code
	return nil
}

func TestEncryptedMailBackupHidesMailDetailsFromTargetAndExportsV2CatalogCopy(t *testing.T) {
	const (
		secretSubject = "Top Secret Acquisition Plan"
		secretSender  = "ceo@secret-corp.example"
		secretDate    = "Mon, 15 Jun 2026 11:30:00 +0000"
		secretFolder  = "ConfidentialBoard"
		secretMsgID   = "<acquisition-99@secret-corp.example>"
		secretBody    = "Confidential merger terms and valuation figures."
	)
	receivedAt := time.Date(2026, 6, 15, 11, 35, 0, 0, time.UTC)
	rawMessage := []byte(
		"Message-ID: " + secretMsgID + "\r\n" +
			"Date: " + secretDate + "\r\n" +
			"From: Chief Executive <" + secretSender + ">\r\n" +
			"Subject: " + secretSubject + "\r\n" +
			"\r\n" +
			secretBody + "\r\n",
	)

	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				UIDValidity: 101,
				Messages: []imaptest.Message{
					{
						UID:          7,
						Flags:        []string{`\Seen`, `\Flagged`, `$Important`},
						InternalDate: receivedAt,
						Body:         rawMessage,
					},
				},
			},
			{
				Name:        secretFolder,
				UIDValidity: 202,
				Messages: []imaptest.Message{
					{
						UID:          3,
						Flags:        []string{`\Answered`},
						InternalDate: receivedAt,
						Body:         rawMessage,
					},
				},
			},
		},
	})

	keys, err := backuprepo.GenerateKeyPair(formatTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	job := formatTestJob(2)
	job.SourceProvider = "imap"
	job.ResourceType = db.MailBackupResourceType
	job.SelectedPaths = nil
	job.EncryptionPublicKey = keys.PublicKey

	run := &db.BackupRun{ID: "run-enc-mail-1", Generation: 1, State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run)
	target := &uploadHookTarget{minimalBackupTarget: minimalBackupTarget{files: map[string][]byte{}}}
	source := newTestIMAPSource(t, srv, "user@example.test", "secret")

	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return source, target, nil
		},
	})
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("run.State = %q (err=%q), want COMPLETED", run.State, run.ErrorCode.String)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source mailbox received mutating commands: %v", srv.MutatingCommands())
	}

	// Write the encrypted catalog copy to the target.
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	copierStore := &mailCatalogCopyStore{store: store, keys: keys}
	if err := (catalogCopier{store: copierStore}).run(context.Background(), job, format, target); err != nil {
		t.Fatalf("catalogCopier.run(): %v", err)
	}

	// Verify the catalog copy uses header version 2 (refused by pre-mail instances).
	copies, err := listCatalogCopies(context.Background(), target, job.RepositoryRoot)
	if err != nil || len(copies) != 1 {
		t.Fatalf("listCatalogCopies() = (%d, %v), want 1", len(copies), err)
	}
	header, err := readCatalogCopyHeader(context.Background(), target, copies[0].path)
	if err != nil {
		t.Fatalf("readCatalogCopyHeader(): %v", err)
	}
	if header.Version != backuprepo.CatalogVersionMails {
		t.Errorf("catalog copy header.Version = %d, want %d", header.Version, backuprepo.CatalogVersionMails)
	}

	// Verify that NOTHING at the target leaks subjects, senders, dates, folder
	// names, message IDs, or message contents.
	secrets := []string{secretSubject, secretSender, secretDate, secretFolder, secretMsgID, secretBody}
	for filePath, data := range target.files {
		for _, secret := range secrets {
			if strings.Contains(filePath, secret) {
				t.Errorf("target path %q leaks %q", filePath, secret)
			}
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("target file %q leaks %q", filePath, secret)
			}
		}
	}

	// Import the catalog copy using only the target and passphrase.
	const encKey = "test-import-secret-key"
	_, importCopies, err := PrepareImport(context.Background(), target, backuprepo.NewDerivationLimiter(1, 0), encKey, job.TargetDir, job.RepositoryID, []byte(encryptedTestPassphrase))
	if err != nil || len(importCopies) != 1 {
		t.Fatalf("PrepareImport() = (%d copies, %v), want 1", len(importCopies), err)
	}
	impStore := &recordingImportStore{copies: importCopies}
	workflow := catalogImport{
		store:         impStore,
		encryptionKey: encKey,
		connect:       func(context.Context, *db.BackupJob) (TargetProvider, error) { return target, nil },
		onImported:    func() {},
	}
	if err := workflow.run(context.Background(), &db.BackupMaintenance{CoordinatorGeneration: 1}, job); err != nil {
		t.Fatalf("catalogImport.run(): %v", err)
	}
	if impStore.failure != "" {
		t.Fatalf("import failed with %q", impStore.failure)
	}

	// Inspect imported records: resource_type, folders, state, and mail fields.
	var (
		gotJob   *db.BackupCatalogJob
		gotKeys  = map[string][]byte{}
		gotPacks []*db.BackupCatalogPack
		gotBlks  []*db.BackupCatalogBlock
		gotDirs  []string
		gotMsgs  []*db.BackupCatalogItem
	)
	for _, rec := range impStore.records {
		switch {
		case rec.Job != nil:
			gotJob = rec.Job
		case rec.Key != nil:
			gotKeys[rec.Key.ID] = rec.Key.Wrapped
		case rec.Pack != nil:
			gotPacks = append(gotPacks, rec.Pack)
		case rec.Block != nil:
			gotBlks = append(gotBlks, rec.Block)
		case rec.Item != nil && rec.Item.IsDir:
			gotDirs = append(gotDirs, rec.Item.Path)
		case rec.Item != nil && !rec.Item.IsDir:
			gotMsgs = append(gotMsgs, rec.Item)
		}
	}
	if gotJob == nil || gotJob.ResourceType != db.MailBackupResourceType || gotJob.SourceProvider != "imap" {
		t.Fatalf("imported job = %+v, want resource_type=%q source_provider=imap", gotJob, db.MailBackupResourceType)
	}
	slices.Sort(gotDirs)
	if !slices.Equal(gotDirs, []string{secretFolder, "INBOX"}) {
		t.Errorf("imported folders = %v, want [%s INBOX]", gotDirs, secretFolder)
	}
	if len(gotMsgs) != 2 {
		t.Fatalf("imported messages = %d, want 2", len(gotMsgs))
	}

	// Verify mail metadata fields and decrypt blocks to verify exact message bytes.
	private, err := keys.Unlock(formatTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	defer private.Destroy()

	foundInboxMsg := false
	for _, msg := range gotMsgs {
		var meta db.MailSnapshotMetadata
		if err := json.Unmarshal(msg.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal mail metadata for %s: %v", msg.Path, err)
		}
		if meta.Subject != secretSubject || !strings.Contains(meta.Sender, secretSender) || meta.MessageID != secretMsgID || meta.SentDate != secretDate {
			t.Errorf("mail metadata for %s = %+v, missing expected fields", msg.Path, meta)
		}
		if meta.Folder == "/INBOX" {
			foundInboxMsg = true
			if meta.UIDValidity != 101 || meta.UID != 7 {
				t.Errorf("INBOX identity = (%d, %d), want (101, 7)", meta.UIDValidity, meta.UID)
			}
			if !slices.Contains(meta.Flags, `\Seen`) || !slices.Contains(meta.Flags, `\Flagged`) || !slices.Contains(meta.Keywords, `$Important`) {
				t.Errorf("INBOX flags/keywords = (%v, %v), want \\Seen, \\Flagged, $Important", meta.Flags, meta.Keywords)
			}
		}
		// Decrypt blocks from the target pack using only the imported catalog + passphrase.
		var rebuilt bytes.Buffer
		for _, pos := range msg.Blocks {
			blk := gotBlks[pos]
			pack := gotPacks[blk.Pack]
			packPath, err := repositoryPath(job.RepositoryRoot, "packs", hexEncode(pack.SHA256)+".pack")
			if err != nil {
				t.Fatal(err)
			}
			packBytes := target.files[packPath]
			dk, err := private.UnwrapDataKey(blk.DataKeyID, gotKeys[blk.DataKeyID])
			if err != nil {
				t.Fatalf("unwrap data key: %v", err)
			}
			plain, err := format.OpenBlock(backuprepo.BlockRef{
				ID:   backuprepo.BlockID(blk.PackBlockID),
				Hash: [sha256.Size]byte(blk.SHA256),
			}, packBytes[blk.Offset:blk.Offset+int64(blk.Length)], dk)
			if err != nil {
				t.Fatalf("open block: %v", err)
			}
			rebuilt.Write(plain)
		}
		if !bytes.Equal(rebuilt.Bytes(), rawMessage) {
			t.Errorf("decrypted message %s differs from original", msg.Path)
		}
	}
	if !foundInboxMsg {
		t.Error("imported catalog did not contain INBOX message")
	}
}

func hexEncode(b []byte) string {
	const hexChars = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[2*i] = hexChars[v>>4]
		out[2*i+1] = hexChars[v&0x0f]
	}
	return string(out)
}

func TestCatalogImportRejectsV1CopyClaimingMailResourceType(t *testing.T) {
	const encKey = "test-key"
	f := newCopyFixture(t)
	// Write a v1 copy (files job) whose record claims resource_type="mails".
	f.job.ResourceType = db.DefaultBackupResourceType
	f.store.record = db.BackupCatalogRecord{Job: &db.BackupCatalogJob{SourceProvider: "imap", ResourceType: db.MailBackupResourceType}}
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := (catalogCopier{store: f.store}).run(context.Background(), f.job, format, f.target); err != nil {
		t.Fatalf("store copy: %v", err)
	}
	_, copies, err := PrepareImport(context.Background(), f.target, backuprepo.NewDerivationLimiter(1, 0), encKey, f.job.TargetDir, f.job.RepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatalf("PrepareImport: %v", err)
	}
	impStore := &recordingImportStore{copies: copies}
	workflow := catalogImport{
		store:         impStore,
		encryptionKey: encKey,
		connect:       func(context.Context, *db.BackupJob) (TargetProvider, error) { return f.target, nil },
		onImported:    func() {},
	}
	if err := workflow.run(context.Background(), &db.BackupMaintenance{CoordinatorGeneration: 1}, f.job); err != nil {
		t.Fatalf("workflow.run(): %v", err)
	}
	if impStore.failure != codeImportDamaged {
		t.Errorf("failure = %q, want %q", impStore.failure, codeImportDamaged)
	}
	if len(impStore.records) != 0 {
		t.Errorf("imported %d records, want 0", len(impStore.records))
	}
}

func TestCatalogImportAcceptsLegacyV1FileCopy(t *testing.T) {
	const encKey = "test-key"
	f := newCopyFixture(t)
	// Legacy copy: header v1, job omits resource_type.
	f.job.ResourceType = ""
	f.store.record = db.BackupCatalogRecord{Job: &db.BackupCatalogJob{SourceProvider: "nextcloud", SelectedPaths: []string{"/docs"}}}
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := (catalogCopier{store: f.store}).run(context.Background(), f.job, format, f.target); err != nil {
		t.Fatalf("store copy: %v", err)
	}
	copies, err := listCatalogCopies(context.Background(), f.target, f.job.RepositoryRoot)
	if err != nil || len(copies) != 1 {
		t.Fatalf("listCatalogCopies() = (%d, %v)", len(copies), err)
	}
	header, err := readCatalogCopyHeader(context.Background(), f.target, copies[0].path)
	if err != nil || header.Version != backuprepo.CatalogVersionFiles {
		t.Fatalf("header = (%+v, %v), want version %d", header, err, backuprepo.CatalogVersionFiles)
	}
	_, importCopies, err := PrepareImport(context.Background(), f.target, backuprepo.NewDerivationLimiter(1, 0), encKey, f.job.TargetDir, f.job.RepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatalf("PrepareImport: %v", err)
	}
	impStore := &recordingImportStore{copies: importCopies}
	workflow := catalogImport{
		store:         impStore,
		encryptionKey: encKey,
		connect:       func(context.Context, *db.BackupJob) (TargetProvider, error) { return f.target, nil },
		onImported:    func() {},
	}
	if err := workflow.run(context.Background(), &db.BackupMaintenance{CoordinatorGeneration: 1}, f.job); err != nil {
		t.Fatalf("workflow.run(): %v", err)
	}
	if impStore.failure != "" || len(impStore.records) != 1 || impStore.records[0].Job == nil || impStore.records[0].Job.SourceProvider != "nextcloud" {
		t.Fatalf("failure=%q records=%+v", impStore.failure, impStore.records)
	}
}

// Compile-time check that storage.IMAPProvider satisfies SourceProvider.
var _ SourceProvider = (*storage.IMAPProvider)(nil)
