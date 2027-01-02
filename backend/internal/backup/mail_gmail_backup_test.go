package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/restore"
	"backend/internal/storage"
)

func newTestGmailSource(t *testing.T, srv *imaptest.Server, user, pass string) *storage.IMAPProvider {
	t.Helper()
	dialer := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}
	p, err := storage.NewIMAPProviderWithTransport("imaps://imap.gmail.com:993", user, pass, dialer, srv.CertPool())
	if err != nil {
		t.Fatalf("NewIMAPProviderWithTransport(gmail): %v", err)
	}
	return p
}

func TestMailBackupGmailStoresContentOnceRecordsAllLabelsIncludesUnlabeledAndTracksLabelChangesWithoutRedownload(t *testing.T) {
	received1 := time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)
	received2 := time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	received3 := time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)

	body1 := []byte("Message-ID: <gm-1@gmail.test>\r\nDate: Tue, 10 Mar 2026 09:00:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: Multi-label message\r\n\r\nBody 1\r\n")
	body2 := []byte("Message-ID: <gm-2@gmail.test>\r\nDate: Tue, 10 Mar 2026 10:00:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Archived without label\r\n\r\nBody 2\r\n")
	body3 := []byte("Message-ID: <gm-3@gmail.test>\r\nDate: Tue, 10 Mar 2026 11:00:00 +0000\r\nFrom: Carol <carol@example.test>\r\nSubject: Single label message\r\n\r\nBody 3\r\n")
	spamBody := []byte("Message-ID: <gm-spam@gmail.test>\r\nDate: Tue, 10 Mar 2026 12:00:00 +0000\r\nFrom: Spam <spam@example.test>\r\nSubject: Spam\r\n\r\nSpam\r\n")

	m1Labels := []string{`\Inbox`, "Work", "Work/Projects"}
	m3Labels := []string{"Work"}

	srv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{
				Name: "INBOX", Delimiter: '/', UIDValidity: 1,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: received1, Body: body1},
				},
			},
			{
				Name: "Work", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\HasChildren`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: received1, Body: body1},
					{UID: 2, GmailMsgID: 1003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: received3, Body: body3},
				},
			},
			{
				Name: "Work/Projects", Delimiter: '/', UIDValidity: 3,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: received1, Body: body1},
				},
			},
			{
				Name: "[Gmail]", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Noselect`, `\HasChildren`},
			},
			{
				Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\All`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: received1, Body: body1},
					{UID: 2, GmailMsgID: 1002, Flags: []string{`\Seen`}, Labels: nil, InternalDate: received2, Body: body2},
					{UID: 3, GmailMsgID: 1003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: received3, Body: body3},
				},
			},
			{
				Name: "[Gmail]/Spam", Delimiter: '/', UIDValidity: 6, Attrs: []string{`\Junk`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1004, Flags: nil, Labels: []string{`\Junk`}, Body: spamBody},
				},
			},
			{
				Name: "[Gmail]/Trash", Delimiter: '/', UIDValidity: 7, Attrs: []string{`\Trash`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1005, Flags: nil, Labels: []string{`\Trash`}, Body: spamBody},
				},
			},
		},
	})

	job := formatTestJob(1)
	job.SourceProvider = "gmail"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "mails"
	job.SelectedPaths = nil

	target := &minimalBackupTarget{files: map[string][]byte{}}
	run1 := &db.BackupRun{ID: "run-gm-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	store := newInMemoryMailBackupStore(job, run1)

	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestGmailSource(t, srv, "alice@gmail.com", "secret"), target, nil
		},
	})

	worked, err := coord.PollOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("run 1 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run1.State != "COMPLETED" {
		t.Fatalf("run1.State = %q (err=%q), want COMPLETED", run1.State, run1.ErrorCode.String)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srv.MutatingCommands())
	}

	// Each unique message must be downloaded and stored once despite appearing in multiple Gmail folders.
	if got := srv.BodyFetchCount(); got != 3 {
		t.Fatalf("run 1 BodyFetchCount() = %d, want 3", got)
	}

	metaByMsgID := func(snapID string) map[string]db.MailSnapshotMetadata {
		out := make(map[string]db.MailSnapshotMetadata)
		for _, it := range store.items[snapID] {
			if it.IsDir {
				continue
			}
			var m db.MailSnapshotMetadata
			if err := json.Unmarshal(it.Metadata, &m); err != nil {
				t.Fatalf("unmarshal metadata for %q: %v", it.RelativePath, err)
			}
			if _, dup := out[m.MessageID]; dup {
				t.Fatalf("duplicate snapshot item for message %q", m.MessageID)
			}
			out[m.MessageID] = m
		}
		return out
	}

	snap1 := metaByMsgID(store.latestSnapshotID)
	if len(snap1) != 3 {
		t.Fatalf("snapshot 1 message count = %d, want 3", len(snap1))
	}

	m1 := snap1["<gm-1@gmail.test>"]
	if m1.GmailMsgID != 1001 {
		t.Fatalf("m1 GmailMsgID = %d, want 1001", m1.GmailMsgID)
	}
	if !slices.Equal(m1.Labels, []string{"Work", "Work/Projects", `\Inbox`}) {
		t.Fatalf("m1 Labels = %v, want [Work Work/Projects \\Inbox]", m1.Labels)
	}

	m2, ok := snap1["<gm-2@gmail.test>"]
	if !ok {
		t.Fatal("unlabeled message <gm-2@gmail.test> missing from snapshot 1")
	}
	if m2.GmailMsgID != 1002 {
		t.Fatalf("m2 GmailMsgID = %d, want 1002", m2.GmailMsgID)
	}
	if len(m2.Labels) != 0 {
		t.Fatalf("m2 Labels = %v, want empty", m2.Labels)
	}

	m3 := snap1["<gm-3@gmail.test>"]
	if m3.GmailMsgID != 1003 {
		t.Fatalf("m3 GmailMsgID = %d, want 1003", m3.GmailMsgID)
	}
	if !slices.Equal(m3.Labels, []string{"Work"}) {
		t.Fatalf("m3 Labels = %v, want [Work]", m3.Labels)
	}

	// Now mutate labels on Gmail: add Receipts to M1, and move M3 from Work to Receipts.
	if !srv.SetGmailLabels(1001, []string{`\Inbox`, "Work", "Work/Projects", "Receipts"}) {
		t.Fatal("SetGmailLabels(1001) failed")
	}
	if !srv.SetGmailLabels(1003, []string{"Receipts"}) {
		t.Fatal("SetGmailLabels(1003) failed")
	}
	srv.ResetBodyFetchCount()

	run2 := &db.BackupRun{ID: "run-gm-2", Generation: 2, Trigger: "MANUAL", State: "SCANNING"}
	store.startNextRun(run2)
	worked, err = coord.PollOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("run 2 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run2.State != "COMPLETED" {
		t.Fatalf("run2.State = %q (err=%q), want COMPLETED", run2.State, run2.ErrorCode.String)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands on run 2: %v", srv.MutatingCommands())
	}

	// Changed labels must be recorded without re-downloading any message content.
	if got := srv.BodyFetchCount(); got != 0 {
		t.Fatalf("run 2 BodyFetchCount() = %d, want 0 (label change must not re-download)", got)
	}
	if run2.DeduplicatedBytes != run2.TotalBytes {
		t.Fatalf("run 2 DeduplicatedBytes = %d, TotalBytes = %d; want full reuse", run2.DeduplicatedBytes, run2.TotalBytes)
	}

	snap2 := metaByMsgID(store.latestSnapshotID)
	if len(snap2) != 3 {
		t.Fatalf("snapshot 2 message count = %d, want 3", len(snap2))
	}
	if !slices.Equal(snap2["<gm-1@gmail.test>"].Labels, []string{"Receipts", "Work", "Work/Projects", `\Inbox`}) {
		t.Fatalf("snap2 m1 Labels = %v, want [Receipts Work Work/Projects \\Inbox]", snap2["<gm-1@gmail.test>"].Labels)
	}
	if len(snap2["<gm-2@gmail.test>"].Labels) != 0 {
		t.Fatalf("snap2 m2 Labels = %v, want empty", snap2["<gm-2@gmail.test>"].Labels)
	}
	if !slices.Equal(snap2["<gm-3@gmail.test>"].Labels, []string{"Receipts"}) {
		t.Fatalf("snap2 m3 Labels = %v, want [Receipts]", snap2["<gm-3@gmail.test>"].Labels)
	}
}

func TestMailBackupGmailEncryptedCatalogCopyContainsLabelsAndRestoresEndToEnd(t *testing.T) {
	t1 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	body1 := []byte("Message-ID: <cat-gm-1@gmail.test>\r\nDate: Tue, 12 May 2026 09:00:00 +0000\r\nFrom: Alice <alice@example.test>\r\nSubject: Multi-label catalog\r\n\r\nEncrypted body 1.\r\n")
	body2 := []byte("Message-ID: <cat-gm-2@gmail.test>\r\nDate: Tue, 12 May 2026 10:00:00 +0000\r\nFrom: Bob <bob@example.test>\r\nSubject: Unlabeled catalog\r\n\r\nEncrypted body 2.\r\n")
	passphrase := []byte("correct-horse-battery-staple-gmail")
	m1Labels := []string{`\Inbox`, "Work", "Work/Projects"}

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "src-pass"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{
				Name: "INBOX", Delimiter: '/', UIDValidity: 1,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: t1, Body: body1},
				},
			},
			{
				Name: "Work", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\HasChildren`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: t1, Body: body1},
				},
			},
			{
				Name: "Work/Projects", Delimiter: '/', UIDValidity: 3,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: t1, Body: body1},
				},
			},
			{
				Name: "[Gmail]", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Noselect`, `\HasChildren`},
			},
			{
				Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\All`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: t1, Body: body1},
					{UID: 2, GmailMsgID: 2002, Flags: []string{`\Seen`}, Labels: nil, InternalDate: t2, Body: body2},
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
	job.SourceProvider = "gmail"
	job.TargetProvider = "nextcloud"
	job.ResourceType = db.MailBackupResourceType
	job.SelectedPaths = nil

	repoTarget := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-gm-enc-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
	bStore := newInMemoryMailBackupStore(job, run)

	bCoord := mustNewTestCoordinator(t, Config{
		Store: bStore,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return newTestGmailSource(t, srcSrv, "alice@gmail.com", "src-pass"), repoTarget, nil
		},
	})
	if worked, err := bCoord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("encrypted Gmail backup PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run.State != "COMPLETED" {
		t.Fatalf("encrypted Gmail backup run.State = %q, want COMPLETED", run.State)
	}
	srcSrv.Close()

	// Write encrypted catalog copy (CLMCAT01) from the backup snapshot.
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
			SelectedPaths:  []string{""},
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
		writeRec(db.BackupCatalogRecord{Pack: &db.BackupCatalogPack{SHA256: pk.SHA256, Size: pk.SizeBytes}})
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
	snapItems := bStore.items[bStore.latestSnapshotID]
	writeRec(db.BackupCatalogRecord{Snapshot: &db.BackupCatalogSnapshot{
		State:         "READY",
		CreatedAt:     t2,
		SelectedRoots: []string{""},
		TotalFiles:    run.TotalFiles,
		TotalBytes:    run.TotalBytes,
	}})
	for _, it := range snapItems {
		var blkOrds []int
		for _, id := range it.BlockIDs {
			blkOrds = append(blkOrds, blockIndex[id])
		}
		var mt *time.Time
		if !it.Mtime.IsZero() {
			u := it.Mtime.UTC()
			mt = &u
		}
		writeRec(db.BackupCatalogRecord{Item: &db.BackupCatalogItem{
			Path:     it.RelativePath,
			IsDir:    it.IsDir,
			Size:     it.SizeBytes,
			Mtime:    mt,
			Metadata: it.Metadata,
			SHA256:   it.FileSHA256,
			State:    it.State,
			Blocks:   blkOrds,
		}})
	}
	if err := cw.Close(); err != nil {
		t.Fatalf("CatalogWriter.Close: %v", err)
	}

	// Read back the catalog copy as a fresh instance would during import and verify labels are present.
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
	dec := json.NewDecoder(plainCatalog)
	importedKeys := db.RestoreDataKeys{}
	var importedPacks []*db.BackupCatalogPack
	var importedBlocks []*db.BackupCatalogBlock
	var previewItems []db.RestorePreviewItem
	blocksByPath := map[string][]db.RestoreItemBlock{}
	hashesByPath := map[string][]byte{}
	catalogMetaBySubject := map[string]db.MailSnapshotMetadata{}

	for {
		var rec db.BackupCatalogRecord
		err := dec.Decode(&rec)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Decode catalog record: %v", err)
		}
		switch {
		case rec.Key != nil:
			rawKey, unwrapErr := privKey.UnwrapDataKey(rec.Key.ID, rec.Key.Wrapped)
			if unwrapErr != nil {
				t.Fatalf("UnwrapDataKey: %v", unwrapErr)
			}
			encKey, encErr := crypto.EncryptWithDomain(string(rawKey.Bytes()), e2eMailEncryptionSecret, crypto.DomainRestoreDataKey)
			if encErr != nil {
				t.Fatalf("EncryptWithDomain: %v", encErr)
			}
			importedKeys[rec.Key.ID] = encKey
		case rec.Pack != nil:
			importedPacks = append(importedPacks, rec.Pack)
		case rec.Block != nil:
			importedBlocks = append(importedBlocks, rec.Block)
		case rec.Item != nil:
			pi := db.RestorePreviewItem{
				RelativePath: rec.Item.Path,
				IsDir:        rec.Item.IsDir,
				SizeBytes:    rec.Item.Size,
				State:        rec.Item.State,
				Metadata:     rec.Item.Metadata,
			}
			if rec.Item.Mtime != nil {
				pi.SourceMTime = sql.NullTime{Time: *rec.Item.Mtime, Valid: true}
			}
			previewItems = append(previewItems, pi)
			if !rec.Item.IsDir {
				var m db.MailSnapshotMetadata
				if err := json.Unmarshal(rec.Item.Metadata, &m); err != nil {
					t.Fatalf("unmarshal imported catalog metadata: %v", err)
				}
				catalogMetaBySubject[m.Subject] = m
				hashesByPath[rec.Item.Path] = rec.Item.SHA256
				for ord, bIdx := range rec.Item.Blocks {
					blk := importedBlocks[bIdx]
					pk := importedPacks[blk.Pack]
					blocksByPath[rec.Item.Path] = append(blocksByPath[rec.Item.Path], db.RestoreItemBlock{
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
		}
	}
	// Assert catalog copy contains all labels and GmailMsgID.
	if !slices.Equal(catalogMetaBySubject["Multi-label catalog"].Labels, []string{"Work", "Work/Projects", `\Inbox`}) {
		t.Fatalf("catalog M1 labels = %v, want [Work Work/Projects \\Inbox]", catalogMetaBySubject["Multi-label catalog"].Labels)
	}
	if catalogMetaBySubject["Multi-label catalog"].GmailMsgID != 2001 {
		t.Fatalf("catalog M1 GmailMsgID = %d, want 2001", catalogMetaBySubject["Multi-label catalog"].GmailMsgID)
	}
	if len(catalogMetaBySubject["Unlabeled catalog"].Labels) != 0 {
		t.Fatalf("catalog M2 labels = %v, want empty", catalogMetaBySubject["Unlabeled catalog"].Labels)
	}
	if catalogMetaBySubject["Unlabeled catalog"].GmailMsgID != 2002 {
		t.Fatalf("catalog M2 GmailMsgID = %d, want 2002", catalogMetaBySubject["Unlabeled catalog"].GmailMsgID)
	}

	// Restore from the imported catalog copy into a classic IMAP mailbox under a dated folder.
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		Users:            map[string]string{"bob@other.test": "tgt-pass"},
		DefaultDelimiter: '/',
		Mailboxes:        []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
	})

	rStore := newE2EMailRestoreStore(
		t,
		int(backuprepo.FormatVersionEncrypted),
		job.RepositoryID,
		"/Restored 2026-05-12",
		"bob@other.test", "tgt-pass",
		previewItems, blocksByPath, hashesByPath, importedKeys,
	)
	rStore.preview.Status = "READY"
	repoSrc := &mapRepoSource{files: repoTarget.files}

	rCoord, err := restore.NewCoordinator(restore.Config{
		Store:         rStore,
		EncryptionKey: e2eMailEncryptionSecret,
		OAuthLocker:   stubLocker{},
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RepositorySource, error) {
			return repoSrc, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RestoreTarget, error) {
			return newTestIMAPSource(t, tgtSrv, "bob@other.test", "tgt-pass"), nil
		},
	})
	if err != nil {
		t.Fatalf("restore.NewCoordinator: %v", err)
	}
	for {
		worked, err := rCoord.PollOnce(context.Background())
		if err != nil {
			t.Fatalf("restore PollOnce: %v", err)
		}
		if !worked {
			break
		}
	}

	for _, wantMB := range []string{
		"Restored 2026-05-12/INBOX",
		"Restored 2026-05-12/Work",
		"Restored 2026-05-12/Work/Projects",
		"Restored 2026-05-12/Archive",
	} {
		mb, ok := tgtSrv.GetMailbox(wantMB)
		if !ok || len(mb.Messages) != 1 {
			t.Fatalf("target mailbox %q: ok=%v count=%d, want 1", wantMB, ok, len(mb.Messages))
		}
	}
}
