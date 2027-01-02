package processor

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/indexer"
	"backend/internal/storage"
)

type memFileExportEntry struct {
	data         []byte
	modifiedTime time.Time
}

// memFileExportTarget is an in-memory file-storage target implementing
// migrationTarget, storage.FileHasher, and storage.MetadataApplier.
type memFileExportTarget struct {
	mu               sync.Mutex
	verificationMode storage.VerificationMode
	dirs             map[string]bool
	files            map[string]memFileExportEntry
	uploadCount      int
	lastResourceType string
}

func newMemFileExportTarget(mode storage.VerificationMode) *memFileExportTarget {
	return &memFileExportTarget{
		verificationMode: mode,
		dirs:             map[string]bool{"/": true},
		files:            make(map[string]memFileExportEntry),
	}
}

func (m *memFileExportTarget) Connect(context.Context) (bool, error) { return true, nil }
func (m *memFileExportTarget) Close() error                          { return nil }
func (m *memFileExportTarget) SupportsAtomicRename() bool            { return true }
func (m *memFileExportTarget) VerificationMode() storage.VerificationMode {
	return m.verificationMode
}

func (m *memFileExportTarget) CreateDirectory(_ context.Context, resourceType, dirPath string) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastResourceType = resourceType
	m.dirs[path.Clean(dirPath)] = true
	return nil
}

func (m *memFileExportTarget) CreateParentDirectories(_ context.Context, resourceType, filePath string) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastResourceType = resourceType
	dir := path.Dir(path.Clean(filePath))
	for dir != "/" && dir != "." {
		m.dirs[dir] = true
		dir = path.Dir(dir)
	}
	return nil
}

func (m *memFileExportTarget) FileExists(_ context.Context, resourceType, filePath string) (bool, int64, error) {
	if resourceType != "files" {
		return false, 0, fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.files[path.Clean(filePath)]
	if !ok {
		return false, 0, nil
	}
	return true, int64(len(entry.data)), nil
}

func (m *memFileExportTarget) GetDirectoryListing(_ context.Context, resourceType, dirPath string) ([]storage.CloudResource, error) {
	if resourceType != "files" {
		return nil, fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cleanDir := path.Clean(dirPath)
	var out []storage.CloudResource
	for p, entry := range m.files {
		if path.Dir(p) == cleanDir {
			out = append(out, storage.CloudResource{
				Name:         path.Base(p),
				Path:         p,
				Size:         int64(len(entry.data)),
				IsDir:        false,
				LastModified: entry.modifiedTime,
			})
		}
	}
	for d := range m.dirs {
		if d != "/" && path.Dir(d) == cleanDir {
			out = append(out, storage.CloudResource{
				Name:  path.Base(d),
				Path:  d,
				IsDir: true,
			})
		}
	}
	return out, nil
}

func (m *memFileExportTarget) StreamUpload(_ context.Context, resourceType, filePath string, reader io.Reader, _ int64) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastResourceType = resourceType
	m.files[path.Clean(filePath)] = memFileExportEntry{data: data}
	m.uploadCount++
	return nil
}

func (m *memFileExportTarget) StreamUploadChunked(ctx context.Context, resourceType, filePath string, reader io.Reader, size int64, _ chan<- int64) error {
	return m.StreamUpload(ctx, resourceType, filePath, reader, size)
}

func (m *memFileExportTarget) DeleteFile(_ context.Context, resourceType, filePath string) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, path.Clean(filePath))
	return nil
}

func (m *memFileExportTarget) RenameFile(_ context.Context, resourceType, oldPath, newPath string) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.files[path.Clean(oldPath)]
	if !ok {
		return storage.ErrNotFound
	}
	delete(m.files, path.Clean(oldPath))
	m.files[path.Clean(newPath)] = entry
	return nil
}

func (m *memFileExportTarget) GetFileHash(_ context.Context, resourceType, filePath string) (string, error) {
	if resourceType != "files" {
		return "", fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.files[path.Clean(filePath)]
	if !ok {
		return "", storage.ErrNotFound
	}
	sum := md5.Sum(entry.data)
	return "MD5:" + hex.EncodeToString(sum[:]), nil
}

func (m *memFileExportTarget) ApplyMetadata(_ context.Context, resourceType, filePath string, meta storage.FileMetadata) error {
	if resourceType != "files" {
		return fmt.Errorf("%w: %s", storage.ErrUnsupportedResourceType, resourceType)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := path.Clean(filePath)
	entry, ok := m.files[p]
	if !ok {
		return storage.ErrNotFound
	}
	entry.modifiedTime = meta.ModifiedTime
	m.files[p] = entry
	return nil
}

func TestMailExportToFileStorageEndToEndAndCatchUp(t *testing.T) {
	raw1 := []byte("Message-ID: <exp1@example.test>\r\nDate: Wed, 15 Apr 2026 14:30:00 +0000\r\nFrom: alice@example.test\r\nSubject: Invoice: Q1/2026?\r\n\r\nHello export 1\r\n")
	raw2 := []byte("Message-ID: <exp2@example.test>\r\nDate: Wed, 15 Apr 2026 15:00:00 +0000\r\nFrom: bob@example.test\r\nSubject:   \r\n\r\nNo subject body\r\n")
	raw3 := []byte("Message-ID: <exp3@example.test>\r\nDate: Thu, 16 Apr 2026 09:15:00 +0000\r\nFrom: carol@example.test\r\nSubject: Report\r\n\r\nNested folder body\r\n")

	t1 := time.Date(2026, 4, 15, 14, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 15, 15, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 4, 16, 9, 15, 0, 0, time.UTC)

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"src.example.test"},
		Users:            map[string]string{"alice@example.test": "secret"},
		DefaultDelimiter: '/',
		Mailboxes: []imaptest.Mailbox{
			{
				Name: "INBOX", Delimiter: '/', UIDValidity: 10,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Seen`}, InternalDate: t1, Body: raw1},
					{UID: 2, Flags: nil, InternalDate: t2, Body: raw2},
				},
			},
			{
				Name: "Work", Delimiter: '/', UIDValidity: 11, Attrs: []string{`\HasChildren`},
			},
			{
				Name: "Work/Reports", Delimiter: '/', UIDValidity: 12,
				Messages: []imaptest.Message{
					{UID: 1, Flags: []string{`\Flagged`}, InternalDate: t3, Body: raw3},
				},
			},
			{
				Name: "EmptyFolder", Delimiter: '/', UIDValidity: 13,
			},
		},
	})

	encKey := strings.Repeat("k", 32)
	encSrcPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt source password: %v", err)
	}

	target := newMemFileExportTarget(storage.VerificationCryptographicHash)

	mig := &db.Migration{
		ID:                      "mig-export-1",
		UserID:                  sql.NullString{String: "user-1", Valid: true},
		SourceProvider:          "imap",
		TargetProvider:          "google", // uses MD5 native hash + case-insensitive rules
		SourceURL:               "imaps://src.example.test:993",
		TargetURL:               "oauth://google",
		SourceUsername:          "alice@example.test",
		SourcePasswordEncrypted: encSrcPass,
		TargetDir:               "/MailExport",
		SelectedMails:           []string{"/INBOX", "/Work", "/EmptyFolder"},
		ConflictStrategy:        "SKIP",
		Threads:                 4,
		Status:                  "INDEXING",
		DiscoveryGeneration:     1,
	}
	store := &memMailWorkflowStore{mig: mig}

	idx, err := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: imapSourceFactoryForServer(srcSrv),
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	idx.Start(context.Background(), mig.ID)

	if store.mig.Status != "RUNNING" {
		t.Fatalf("after indexing status = %q, want RUNNING (err=%v)", store.mig.Status, store.mig.ErrorMessage)
	}

	srcClient := newTestIMAPClientForServer(t, srcSrv, "src.example.test", "alice@example.test", "secret")
	proc := &Processor{
		migrations: store,
		tasks:      store,
		workerID:   "w-export",
	}

	runPending := func() {
		t.Helper()
		for _, task := range store.tasks {
			if task.Status != "PENDING" {
				continue
			}
			if err := proc.executeMigrationTransfer(context.Background(), store.mig, task, srcClient, target, nil); err != nil {
				t.Fatalf("executeMigrationTransfer(%s): %v", task.FilePath, err)
			}
		}
	}

	runPending()

	// Verify 3 messages exported with exact raw content, mtime, and hash verification.
	if len(target.files) != 3 {
		t.Fatalf("exported files = %d (%v), want 3", len(target.files), mapKeys(target.files))
	}

	id1 := storage.MailExportShortID(storage.MailDuplicateQuery{
		MessageID: "<exp1@example.test>", Date: "Wed, 15 Apr 2026 14:30:00 +0000",
		From: "alice@example.test", Subject: "Invoice: Q1/2026?", Size: int64(len(raw1)),
	})
	id2 := storage.MailExportShortID(storage.MailDuplicateQuery{
		MessageID: "<exp2@example.test>", Date: "Wed, 15 Apr 2026 15:00:00 +0000",
		From: "bob@example.test", Subject: "", Size: int64(len(raw2)),
	})
	id3 := storage.MailExportShortID(storage.MailDuplicateQuery{
		MessageID: "<exp3@example.test>", Date: "Thu, 16 Apr 2026 09:15:00 +0000",
		From: "carol@example.test", Subject: "Report", Size: int64(len(raw3)),
	})

	p1 := "/MailExport/INBOX/2026-04-15_1430_Invoice: Q1_2026?_" + id1 + ".eml"
	p2 := "/MailExport/INBOX/2026-04-15_1500_no_subject_" + id2 + ".eml"
	p3 := "/MailExport/Work/Reports/2026-04-16_0915_Report_" + id3 + ".eml"

	for p, want := range map[string]struct {
		raw []byte
		mt  time.Time
	}{
		p1: {raw1, t1},
		p2: {raw2, t2},
		p3: {raw3, t3},
	} {
		entry, ok := target.files[p]
		if !ok {
			t.Fatalf("missing expected exported file %q; got %v", p, mapKeys(target.files))
		}
		if !bytes.Equal(entry.data, want.raw) {
			t.Errorf("exported content mismatch for %q", p)
		}
		if !entry.modifiedTime.Equal(want.mt) {
			t.Errorf("exported mtime for %q = %v, want %v", p, entry.modifiedTime, want.mt)
		}
	}

	if !target.dirs["/MailExport/EmptyFolder"] {
		t.Errorf("expected empty folder /MailExport/EmptyFolder to be created, got dirs=%v", target.dirs)
	}
	if !target.dirs["/MailExport/INBOX"] {
		t.Errorf("expected /MailExport/INBOX directory to be created, got dirs=%v", target.dirs)
	}

	for _, task := range store.tasks {
		if task.Status != "COMPLETED" {
			t.Errorf("task %s status = %q, want COMPLETED", task.FilePath, task.Status)
		}
		if !task.IsDirectory() && !task.ChecksumVerified {
			t.Errorf("task %s ChecksumVerified = false, want true (inline MD5 verification)", task.FilePath)
		}
	}

	// Catch-up run: add 1 new message to INBOX and re-index on the same migration.
	raw4 := []byte("Message-ID: <exp4@example.test>\r\nDate: Fri, 17 Apr 2026 10:00:00 +0000\r\nFrom: dave@example.test\r\nSubject: Late arrival\r\n\r\nCatch-up body\r\n")
	t4 := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)
	srcSrv.AddMessage("INBOX", imaptest.Message{UID: 3, InternalDate: t4, Body: raw4})

	store.mig.Status = "INDEXING"
	store.mig.DiscoveryComplete = false
	store.mig.DiscoveryGeneration++
	idx.Start(context.Background(), mig.ID)
	uploadsBeforeCatchUp := target.uploadCount
	runPending()

	if target.uploadCount != uploadsBeforeCatchUp+1 {
		t.Fatalf("catch-up uploaded %d files, want 1", target.uploadCount-uploadsBeforeCatchUp)
	}
	if len(target.files) != 4 {
		t.Fatalf("after catch-up total files = %d, want 4", len(target.files))
	}

	// Fresh export migration to the same target directory skips all 4 existing .eml files via SKIP.
	mig2 := *mig
	mig2.ID = "mig-export-2"
	mig2.Status = "INDEXING"
	mig2.DiscoveryComplete = false
	mig2.DiscoveryGeneration = 1
	store2 := &memMailWorkflowStore{mig: &mig2}
	idx2, err := indexer.NewIndexer(indexer.Config{
		Migrations:    store2,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: imapSourceFactoryForServer(srcSrv),
	})
	if err != nil {
		t.Fatalf("NewIndexer(2): %v", err)
	}
	idx2.Start(context.Background(), mig2.ID)
	proc2 := &Processor{migrations: store2, tasks: store2, workerID: "w-export-2"}
	uploadsBeforeRepeat := target.uploadCount
	for _, task := range store2.tasks {
		if task.Status != "PENDING" {
			continue
		}
		if err := proc2.executeMigrationTransfer(context.Background(), store2.mig, task, srcClient, target, nil); err != nil {
			t.Fatalf("repeat executeMigrationTransfer(%s): %v", task.FilePath, err)
		}
	}
	if target.uploadCount != uploadsBeforeRepeat {
		t.Fatalf("repeat export uploaded %d files, want 0 (all skipped via SKIP)", target.uploadCount-uploadsBeforeRepeat)
	}
	var skippedMessages int
	for _, task := range store2.tasks {
		if !task.IsDirectory() && task.Status == "SKIPPED" {
			skippedMessages++
		}
	}
	if skippedMessages != 4 {
		t.Fatalf("repeat export skipped %d messages, want 4", skippedMessages)
	}

	// Source mailbox must NEVER receive any mutating IMAP command.
	if muts := srcSrv.MutatingCommands(); len(muts) > 0 {
		t.Fatalf("source mailbox received mutating commands: %v", muts)
	}
}

func TestMailExportGmailLabelsAndArchive(t *testing.T) {
	rawM1 := []byte("Message-ID: <gm-exp1@gmail.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Multi-label\r\n\r\nBody M1\r\n")
	rawM2 := []byte("Message-ID: <gm-exp2@gmail.test>\r\nDate: Mon, 02 Mar 2026 10:00:00 +0000\r\nFrom: b@example.test\r\nSubject: Archived only\r\n\r\nBody M2\r\n")
	rawM3 := []byte("Message-ID: <gm-exp3@gmail.test>\r\nDate: Mon, 02 Mar 2026 11:00:00 +0000\r\nFrom: c@example.test\r\nSubject: Work only\r\n\r\nBody M3\r\n")

	m1Labels := []string{`\Inbox`, "Work", "Receipts"}
	m3Labels := []string{"Work"}

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{
				Name: "INBOX", Delimiter: '/', UIDValidity: 1,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
				},
			},
			{
				Name: "Work", Delimiter: '/', UIDValidity: 2,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
					{UID: 2, GmailMsgID: 2003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC), Body: rawM3},
				},
			},
			{
				Name: "Receipts", Delimiter: '/', UIDValidity: 3,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
				},
			},
			{
				Name: "[Gmail]", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Noselect`, `\HasChildren`},
			},
			{
				Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\All`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 2001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
					{UID: 2, GmailMsgID: 2002, Flags: []string{`\Seen`}, Labels: nil, InternalDate: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC), Body: rawM2},
					{UID: 3, GmailMsgID: 2003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC), Body: rawM3},
				},
			},
		},
	})

	encKey := strings.Repeat("g", 32)
	encSrcPass, err := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt source password: %v", err)
	}

	target := newMemFileExportTarget(storage.VerificationSizeOnly)
	mig := &db.Migration{
		ID:                      "mig-gmail-export",
		UserID:                  sql.NullString{String: "user-1", Valid: true},
		SourceProvider:          "gmail",
		TargetProvider:          "nextcloud",
		SourceURL:               "imaps://imap.gmail.com:993",
		TargetURL:               "https://nc.example.test",
		SourceUsername:          "alice@gmail.com",
		SourcePasswordEncrypted: encSrcPass,
		TargetDir:               "/",
		SelectedMails:           []string{"/INBOX", "/Work", "/Receipts", "/[Gmail]/All Mail"},
		ConflictStrategy:        "SKIP",
		Threads:                 4,
		Status:                  "INDEXING",
		DiscoveryGeneration:     1,
	}
	store := &memMailWorkflowStore{mig: mig}
	idx, err := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: gmailSourceFactoryForServer(srcSrv),
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	idx.Start(context.Background(), mig.ID)

	srcClient := newTestGmailClientForServer(t, srcSrv, "alice@gmail.com", "secret")
	proc := &Processor{migrations: store, tasks: store, workerID: "w-gmail-export"}
	for _, task := range store.tasks {
		if task.Status != "PENDING" {
			continue
		}
		if err := proc.executeMigrationTransfer(context.Background(), store.mig, task, srcClient, target, nil); err != nil {
			t.Fatalf("executeMigrationTransfer(%s): %v", task.FilePath, err)
		}
	}

	// Expected exported files:
	// - M1 in /INBOX, /Work, /Receipts (3 files)
	// - M3 in /Work (1 file)
	// - M2 (label-less) in /Archive (1 file)
	// Total = 5 files; M1 and M3 must NOT appear in /Archive.
	var inboxFiles, workFiles, receiptsFiles, archiveFiles []string
	for p := range target.files {
		switch path.Dir(p) {
		case "/INBOX":
			inboxFiles = append(inboxFiles, p)
		case "/Work":
			workFiles = append(workFiles, p)
		case "/Receipts":
			receiptsFiles = append(receiptsFiles, p)
		case "/Archive":
			archiveFiles = append(archiveFiles, p)
		default:
			t.Errorf("unexpected exported file directory: %q", p)
		}
	}
	if len(inboxFiles) != 1 || len(workFiles) != 2 || len(receiptsFiles) != 1 || len(archiveFiles) != 1 {
		t.Fatalf("folder counts INBOX=%d Work=%d Receipts=%d Archive=%d, want 1/2/1/1 (files=%v)",
			len(inboxFiles), len(workFiles), len(receiptsFiles), len(archiveFiles), mapKeys(target.files))
	}
	if !bytes.Equal(target.files[archiveFiles[0]].data, rawM2) {
		t.Errorf("Archive file content does not match label-less message M2")
	}

	if muts := srcSrv.MutatingCommands(); len(muts) > 0 {
		t.Fatalf("source Gmail mailbox received mutating commands: %v", muts)
	}
}

func imapSourceFactoryForServer(srv *imaptest.Server) indexer.SourceFactoryFunc {
	return func(_ context.Context, _ string, rawURL, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
		p, err := storage.NewIMAPProviderWithTransport(rawURL, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		}, srv.CertPool())
		if err != nil {
			return nil, err
		}
		return p, nil
	}
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
