package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"

	"github.com/google/uuid"
)

// createImport queues an import, as the API does, and claims it as a worker.
func (d backupTestDatabase) createImport(t *testing.T) (jobID string, lease Lease) {
	t.Helper()
	ctx := context.Background()
	target := BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://import.example.test"}
	if err := d.QueryRow(`INSERT INTO connection_profiles (user_id, name, provider) VALUES ($1, $2, 'nextcloud') RETURNING id`, d.userID, uuid.NewString()).Scan(&target.ProfileID); err != nil {
		t.Fatal(err)
	}
	jobID, err := createBackupImportContext(ctx, d.DB, CreateBackupImportParams{
		UserID: d.userID, Target: target, TargetDir: "/backup", RepositoryID: uuid.NewString(),
		KeyPair: backuprepo.KeyPair{PublicKey: []byte("public"), Private: backuprepo.ProtectedKey{Ciphertext: []byte("encrypted"), Salt: []byte("salt"), KDF: backuprepo.KDFParams{Time: 3, MemoryKiB: 65536, Threads: 4}}},
		Copies:  BackupImportCopies{{Sequence: 7, KeyEncrypted: "key"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := NewBackupStore(d.DB).ClaimNextBackupMaintenanceForWorkerContext(ctx, "worker")
	if err != nil || task == nil || task.Kind != "IMPORT" || task.BackupJobID != jobID {
		t.Fatalf("claim = (%+v, %v), want the import", task, err)
	}
	return jobID, task.Lease()
}

// recordReader hands out records as they come out of a decrypted copy.
func recordReader(records []BackupCatalogRecord) func(*BackupCatalogRecord) error {
	return func(record *BackupCatalogRecord) error {
		if len(records) == 0 {
			return io.EOF
		}
		encoded, err := json.Marshal(records[0])
		if err != nil {
			return err
		}
		records = records[1:]
		return json.Unmarshal(encoded, record)
	}
}

// testCatalog is a valid copy with one directory, one file of two blocks and one
// empty file.
func testCatalog(t *testing.T) []BackupCatalogRecord {
	t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = "aaaaaaaa-0000-4000-8000-000000000001"
	hash := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	length := format.PayloadLength(10)
	mtime := time.Date(2026, 4, 10, 9, 30, 0, 0, time.UTC)
	return []BackupCatalogRecord{
		{Job: &BackupCatalogJob{SourceProvider: "nextcloud", SelectedPaths: []string{"/docs"}}},
		{Key: &BackupCatalogKey{ID: keyID, Wrapped: []byte("wrapped")}},
		{Pack: &BackupCatalogPack{SHA256: hash(1), Size: 1000}},
		{Block: &BackupCatalogBlock{Offset: 52, Length: length, PlaintextSize: 10, SHA256: hash(2), PackBlockID: bytes.Repeat([]byte{1}, 16), DataKeyID: keyID}},
		{Block: &BackupCatalogBlock{Offset: 200, Length: length, PlaintextSize: 10, SHA256: hash(3), PackBlockID: bytes.Repeat([]byte{2}, 16), DataKeyID: keyID}},
		{Snapshot: &BackupCatalogSnapshot{State: "READY", CreatedAt: mtime, SelectedRoots: []string{"/docs"}, TotalFiles: 2, TotalDirs: 1, TotalBytes: 20}},
		{Item: &BackupCatalogItem{Path: "docs", IsDir: true, State: "AVAILABLE"}},
		{Item: &BackupCatalogItem{Path: "docs/ä.txt", Size: 20, Mtime: &mtime, Metadata: json.RawMessage(`{"tags": ["x"]}`), SHA256: hash(4), State: "AVAILABLE", Blocks: []int{1, 0}}},
		{Item: &BackupCatalogItem{Path: "docs/empty", SHA256: hash(5), State: "AVAILABLE"}},
	}
}

func TestImportedCatalogIsExportedUnchanged(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx := context.Background()
	jobID, lease := database.createImport(t)
	records := testCatalog(t)
	if err := importBackupCatalogContext(ctx, database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(records)); err != nil {
		t.Fatal(err)
	}
	job, err := getBackupJobForOwnerContext(ctx, database.DB, jobID, database.userID)
	if err != nil {
		t.Fatal(err)
	}
	if !job.Imported || job.Status != "IMPORTED" || job.SourceProvider != "nextcloud" || job.TotalFiles != 2 || job.TotalBytes != 20 || !job.LastRunAt.Valid || len(AllowedBackupActions(job.Status)) != 0 {
		t.Errorf("job = %+v", job)
	}
	// The order of the blocks in the copy is free, that of a file is not.
	content := func(records []BackupCatalogRecord) string {
		var blocks []*BackupCatalogBlock
		var lines []string
		for _, record := range records {
			if record.Block != nil {
				blocks = append(blocks, record.Block)
				continue
			}
			line, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if record.Item != nil {
				for _, position := range record.Item.Blocks {
					block, _ := json.Marshal(blocks[position])
					line = append(line, block...)
				}
				line = bytes.ReplaceAll(line, []byte(`"blocks":[0,1]`), []byte(`"blocks":[1,0]`))
			}
			lines = append(lines, string(line))
		}
		// Items come in the order of their random IDs.
		items := lines[len(lines)-3:]
		for i := range items {
			for j := range i {
				if items[i] < items[j] {
					items[i], items[j] = items[j], items[i]
				}
			}
		}
		return strings.ReplaceAll(strings.Join(lines, "\n"), `{"tags": ["x"]}`, `{"tags":["x"]}`)
	}
	var exported []BackupCatalogRecord
	if omitted, err := exportBackupCatalogContext(ctx, database.DB, jobID, BackupCatalogSizeLimit, func(record BackupCatalogRecord) error {
		var copied BackupCatalogRecord
		encoded, err := json.Marshal(record)
		if err == nil {
			err = json.Unmarshal(encoded, &copied)
		}
		if copied.Snapshot != nil {
			copied.Snapshot.CreatedAt = copied.Snapshot.CreatedAt.UTC()
		}
		if copied.Item != nil && copied.Item.Mtime != nil {
			*copied.Item.Mtime = copied.Item.Mtime.UTC()
		}
		exported = append(exported, copied)
		return err
	}); err != nil || omitted != 0 {
		t.Fatal(omitted, err)
	}
	if got, want := content(exported), content(records); got != want {
		t.Errorf("exported:\n%s\nwant:\n%s", got, want)
	}
}

func TestImportRejectsInvalidCatalogs(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx := context.Background()
	jobID, lease := database.createImport(t)
	for name, change := range map[string]func(r []BackupCatalogRecord) []BackupCatalogRecord{
		"empty":                    func(r []BackupCatalogRecord) []BackupCatalogRecord { return nil },
		"no job":                   func(r []BackupCatalogRecord) []BackupCatalogRecord { return r[1:] },
		"second job":               func(r []BackupCatalogRecord) []BackupCatalogRecord { return append(r[:1], r...) },
		"empty record":             func(r []BackupCatalogRecord) []BackupCatalogRecord { return append(r, BackupCatalogRecord{}) },
		"pack after a snapshot":    func(r []BackupCatalogRecord) []BackupCatalogRecord { return append(r, r[2]) },
		"item without a snapshot":  func(r []BackupCatalogRecord) []BackupCatalogRecord { return append(r[:5], r[6:]...) },
		"provider name":            func(r []BackupCatalogRecord) []BackupCatalogRecord { r[0].Job.SourceProvider = "<b>"; return r },
		"key ID":                   func(r []BackupCatalogRecord) []BackupCatalogRecord { r[1].Key.ID = "1"; return r },
		"unknown key":              func(r []BackupCatalogRecord) []BackupCatalogRecord { r[3].Block.DataKeyID = uuid.NewString(); return r },
		"pack hash":                func(r []BackupCatalogRecord) []BackupCatalogRecord { r[2].Pack.SHA256 = []byte("../.."); return r },
		"unknown pack":             func(r []BackupCatalogRecord) []BackupCatalogRecord { r[3].Block.Pack = 1; return r },
		"negative pack":            func(r []BackupCatalogRecord) []BackupCatalogRecord { r[3].Block.Pack = -1; return r },
		"block outside the pack":   func(r []BackupCatalogRecord) []BackupCatalogRecord { r[3].Block.Offset = 999; return r },
		"block length":             func(r []BackupCatalogRecord) []BackupCatalogRecord { r[3].Block.Length++; return r },
		"unknown block":            func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.Blocks = []int{0, 2}; return r },
		"file size":                func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.Size = 21; return r },
		"path outside the backup":  func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.Path = "docs/../../etc"; return r },
		"absolute path":            func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.Path = "/etc"; return r },
		"path with a zero byte":    func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.Path = "a\x00b"; return r },
		"duplicate path":           func(r []BackupCatalogRecord) []BackupCatalogRecord { r[8].Item.Path = r[7].Item.Path; return r },
		"directory with a content": func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.IsDir = true; return r },
		"item state":               func(r []BackupCatalogRecord) []BackupCatalogRecord { r[7].Item.State = "OTHER"; return r },
		"continued directory": func(r []BackupCatalogRecord) []BackupCatalogRecord {
			return append(r[:7], BackupCatalogRecord{MoreBlocks: []int{0}})
		},
		"continued beyond the size": func(r []BackupCatalogRecord) []BackupCatalogRecord {
			return append(r[:8], BackupCatalogRecord{MoreBlocks: []int{0}})
		},
		"continued without a file": func(r []BackupCatalogRecord) []BackupCatalogRecord {
			return append(r[:6], BackupCatalogRecord{MoreBlocks: []int{0}})
		},
		"too many blocks": func(r []BackupCatalogRecord) []BackupCatalogRecord {
			r[7].Item.Blocks, r[7].Item.Size = make([]int, maxRecordBlocks+1), 10*(maxRecordBlocks+1)
			return r
		},
		"snapshot state": func(r []BackupCatalogRecord) []BackupCatalogRecord { r[5].Snapshot.State = "EXPIRED"; return r },
	} {
		if err := importBackupCatalogContext(ctx, database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(change(testCatalog(t)))); !errors.Is(err, ErrBackupCatalogInvalid) {
			t.Errorf("%s: import = %v, want ErrBackupCatalogInvalid", name, err)
		}
	}
	var rows int
	if err := database.QueryRow(`SELECT (SELECT COUNT(*) FROM backup_packs) + (SELECT COUNT(*) FROM backup_data_keys) + (SELECT COUNT(*) FROM backup_snapshots) + (SELECT COUNT(*) FROM backup_runs)`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("rejected copies left %d rows (%v)", rows, err)
	}
	if err := importBackupCatalogContext(ctx, database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(testCatalog(t))); err != nil {
		t.Errorf("valid copy after rejected ones: %v", err)
	}
}

func TestImportStopsWhenItsClaimOrItsUserIsGone(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx := context.Background()
	jobID, lease := database.createImport(t)
	stale := Lease{ID: lease.ID, Epoch: lease.Epoch + 1}
	if err := importBackupCatalogContext(ctx, database.DB, stale, jobID, BackupCatalogSizeLimit, recordReader(testCatalog(t))); err == nil {
		t.Error("import with a claim of another worker succeeded")
	}
	if err := failBackupImportContext(ctx, database.DB, stale, jobID, "BACKUP_IMPORT_FAILED"); err != nil {
		t.Fatal(err)
	}
	status := func() (status string, keysLeft bool) {
		t.Helper()
		if err := database.QueryRow(`SELECT status, import_copies IS NOT NULL FROM backup_jobs WHERE id = $1`, jobID).Scan(&status, &keysLeft); err != nil {
			t.Fatal(err)
		}
		return status, keysLeft
	}
	if got, _ := status(); got != "IMPORTING" {
		t.Errorf("status = %s, want a stale claim to change nothing", got)
	}
	if _, err := database.Exec(`INSERT INTO users (email, password_hash, display_name, role) VALUES ('admin@example.test', 'hash', 'Admin', 'ADMIN')`); err != nil {
		t.Fatal(err)
	}
	if _, err := suspendUser(database.DB, database.userID); err != nil {
		t.Fatal(err)
	}
	if got, keysLeft := status(); got != "IMPORT_FAILED" || keysLeft {
		t.Errorf("after the suspension: status = %s, catalog keys left = %v", got, keysLeft)
	}
	if err := importBackupCatalogContext(ctx, database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(testCatalog(t))); err == nil {
		t.Error("import for a suspended user succeeded")
	}
}

func TestCatalogCopiesUpgradeExistingInstallation(t *testing.T) {
	database := newBackupTestDatabase(t)
	existing := database.createJob(t)
	if _, err := database.Exec(`
		ALTER TABLE backup_jobs DROP COLUMN catalog_copy_sequence, DROP COLUMN catalog_copied_at, DROP COLUMN imported, DROP COLUMN import_copies,
			DROP COLUMN catalog_copy_hash, DROP COLUMN catalog_copy_omitted, DROP COLUMN catalog_copy_outdated_at, DROP COLUMN import_size,
			DROP CONSTRAINT backup_jobs_status_check, ADD CONSTRAINT backup_jobs_status_check CHECK (status IN ('IDLE','QUEUED','SCANNING','RUNNING','VERIFYING','PAUSED','FAILED','DELETING'));
		ALTER TABLE backup_maintenance DROP CONSTRAINT backup_maintenance_kind_check, ADD CONSTRAINT backup_maintenance_kind_check CHECK (kind IN ('RETENTION','COMPACTION','DELETE_REPOSITORY','VERIFY'))`); err != nil {
		t.Fatal(err)
	}

	database.migrate(t)
	database.migrate(t)

	job, err := getBackupJobForOwnerContext(context.Background(), database.DB, existing, database.userID)
	if err != nil || job.Imported || job.CatalogCopySequence != 0 || job.CatalogCopiedAt.Valid {
		t.Errorf("existing job = (%+v, %v)", job, err)
	}
	jobID, lease := database.createImport(t)
	if err := importBackupCatalogContext(context.Background(), database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(testCatalog(t))); err != nil {
		t.Errorf("import after the upgrade: %v", err)
	}
}

// catalogSize is the size of the records as an import reads them.
func catalogSize(records []BackupCatalogRecord) (size int64) {
	next := recordReader(records)
	for {
		var record BackupCatalogRecord
		if next(&record) != nil {
			return size
		}
		size += record.size()
	}
}

func (d backupTestDatabase) export(t *testing.T, jobID string, limit int64) (records []BackupCatalogRecord, omitted int) {
	t.Helper()
	omitted, err := exportBackupCatalogContext(context.Background(), d.DB, jobID, limit, func(record BackupCatalogRecord) error {
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		var copied BackupCatalogRecord
		records = append(records, copied)
		return json.Unmarshal(encoded, &records[len(records)-1])
	})
	if err != nil {
		t.Fatal(err)
	}
	return records, omitted
}

func TestLongBlockListsAreSplitIntoRecords(t *testing.T) {
	database := newBackupTestDatabase(t)
	jobID, lease := database.createImport(t)
	const count = 2*maxRecordBlocks + 1
	records := testCatalog(t)
	blocks := make([]int, count)
	for i := range blocks {
		blocks[i] = i % 2
	}
	records[7].Item.Size, records[7].Item.Blocks = 10*count, blocks[:maxRecordBlocks]
	records = append(records[:8], BackupCatalogRecord{MoreBlocks: blocks[maxRecordBlocks : 2*maxRecordBlocks]}, BackupCatalogRecord{MoreBlocks: blocks[2*maxRecordBlocks:]}, records[8])
	if err := importBackupCatalogContext(context.Background(), database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(records)); err != nil {
		t.Fatal(err)
	}
	exported, _ := database.export(t, jobID, BackupCatalogSizeLimit)
	var got []int
	more := 0
	for _, record := range exported {
		if len(record.MoreBlocks) > 0 {
			more++
			got = append(got, record.MoreBlocks...)
		} else if record.Item != nil {
			got = append(got, record.Item.Blocks...)
		}
	}
	if len(got) != count || more != 2 {
		t.Fatalf("exported %d blocks with %d further records, want %d with 2", len(got), more, count)
	}
	for i := range got {
		if (got[i] == got[0]) != (i%2 == 0) {
			t.Fatalf("block %d is out of order", i)
		}
	}
}

func TestExportLeavesOutTheOldestSnapshotsThatDoNotFit(t *testing.T) {
	database := newBackupTestDatabase(t)
	jobID, lease := database.createImport(t)
	records := testCatalog(t)
	one := records[5:]
	const snapshots = 5
	records = records[:5:5]
	for n := range snapshots {
		snapshot := *one[0].Snapshot
		snapshot.CreatedAt = snapshot.CreatedAt.Add(time.Duration(n) * time.Hour)
		records = append(records, BackupCatalogRecord{Snapshot: &snapshot})
		records = append(records, one[1:]...)
	}
	if err := importBackupCatalogContext(context.Background(), database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(records)); err != nil {
		t.Fatal(err)
	}
	all, omitted := database.export(t, jobID, BackupCatalogSizeLimit)
	if omitted != 0 {
		t.Fatalf("%d snapshots omitted without need", omitted)
	}
	again, _ := database.export(t, jobID, BackupCatalogSizeLimit)
	if first, _ := json.Marshal(all); true {
		if second, _ := json.Marshal(again); !bytes.Equal(first, second) {
			t.Error("two exports of the same catalog differ")
		}
	}
	seen := map[int]bool{}
	for limit := int64(1); limit < 2*catalogSize(all); limit += 500 {
		exported, omitted := database.export(t, jobID, limit)
		var created []time.Time
		for _, record := range exported {
			if record.Snapshot != nil {
				created = append(created, record.Snapshot.CreatedAt)
			}
		}
		if len(created)+omitted != snapshots {
			t.Fatalf("limit %d: %d exported and %d omitted, want %d in total", limit, len(created), omitted, snapshots)
		}
		if len(created) == 0 {
			continue
		}
		seen[len(created)] = true
		if size := catalogSize(exported); size > limit {
			t.Errorf("limit %d: exported %d", limit, size)
		}
		oldest := one[0].Snapshot.CreatedAt.Add(time.Duration(omitted) * time.Hour)
		for _, at := range created {
			if at.Before(oldest) {
				t.Errorf("limit %d: exported the snapshot of %s instead of a newer one", limit, at)
			}
		}
	}
	if len(seen) != snapshots {
		t.Errorf("numbers of exported snapshots = %v, want each from 1 to %d", seen, snapshots)
	}
}

func TestImportsOfOneUserShareALimit(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx := context.Background()
	size := catalogSize(testCatalog(t))
	first, lease := database.createImport(t)
	if err := importBackupCatalogContext(ctx, database.DB, lease, first, size-1, recordReader(testCatalog(t))); !errors.Is(err, ErrBackupImportTooLarge) {
		t.Fatalf("import above the limit = %v, want ErrBackupImportTooLarge", err)
	}
	if err := importBackupCatalogContext(ctx, database.DB, lease, first, size, recordReader(testCatalog(t))); err != nil {
		t.Fatalf("import at the limit: %v", err)
	}
	database.mustExec(t, `UPDATE backup_maintenance SET state = 'COMPLETED', finished_at = CURRENT_TIMESTAMP`)
	second, lease := database.createImport(t)
	records := testCatalog(t)
	records[1].Key.ID = uuid.NewString()
	records[3].Block.DataKeyID, records[4].Block.DataKeyID = records[1].Key.ID, records[1].Key.ID
	if err := importBackupCatalogContext(ctx, database.DB, lease, second, 2*size-1, recordReader(records)); !errors.Is(err, ErrBackupImportTooLarge) {
		t.Errorf("second import above the common limit = %v, want ErrBackupImportTooLarge", err)
	}
	if err := importBackupCatalogContext(ctx, database.DB, lease, second, 2*size, recordReader(records)); err != nil {
		t.Errorf("second import at the common limit: %v", err)
	}
}

// testMailCatalog returns a valid mail backup catalog with folders and messages
// carrying all recorded mail fields.
func testMailCatalog(t *testing.T) []BackupCatalogRecord {
	t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = "bbbbbbbb-0000-4000-8000-000000000001"
	hash := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	length := format.PayloadLength(15)
	receivedAt := time.Date(2026, 5, 12, 14, 20, 0, 0, time.UTC)
	sentAt := time.Date(2026, 5, 12, 14, 19, 30, 0, time.UTC)
	metaJSON, err := json.Marshal(MailSnapshotMetadata{
		Folder:      "/INBOX",
		Mailbox:     "INBOX",
		UIDValidity: 42,
		UID:         7,
		ReceivedAt:  &receivedAt,
		Flags:       []string{`\Flagged`, `\Seen`},
		Keywords:    []string{"$Important", "work"},
		Labels:      []string{"INBOX", "Projects"},
		MessageID:   "<msg-7@example.test>",
		Subject:     "Quarterly report",
		Sender:      "Alice <alice@example.test>",
		SentDate:    "Tue, 12 May 2026 14:19:30 +0000",
		SentAt:      &sentAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return []BackupCatalogRecord{
		{Job: &BackupCatalogJob{SourceProvider: "gmail", ResourceType: MailBackupResourceType, SelectedPaths: []string{"/INBOX"}}},
		{Key: &BackupCatalogKey{ID: keyID, Wrapped: []byte("wrapped")}},
		{Pack: &BackupCatalogPack{SHA256: hash(11), Size: 1000}},
		{Block: &BackupCatalogBlock{Offset: 52, Length: length, PlaintextSize: 15, SHA256: hash(12), PackBlockID: bytes.Repeat([]byte{3}, 16), DataKeyID: keyID}},
		{Snapshot: &BackupCatalogSnapshot{State: "READY", CreatedAt: receivedAt, SelectedRoots: []string{"/INBOX"}, TotalFiles: 1, TotalDirs: 1, TotalBytes: 15}},
		{Item: &BackupCatalogItem{Path: "INBOX", IsDir: true, State: "AVAILABLE"}},
		{Item: &BackupCatalogItem{Path: "INBOX/42-7.eml", Size: 15, Mtime: &receivedAt, Metadata: metaJSON, SHA256: hash(13), State: "AVAILABLE", Blocks: []int{0}}},
	}
}

func TestCatalogImportValidatesMailRecords(t *testing.T) {
	newImporter := func(resourceType string) *catalogImport {
		imp := &catalogImport{
			jobID:    uuid.NewString(),
			root:     "/backup/.clumoove-backup/repo",
			keys:     map[string]bool{},
			packIDs:  uuid.New(),
			blockIDs: uuid.New(),
			limit:    BackupCatalogSizeLimit,
			snapshot: uuid.NewString(),
			blocks:   []int32{15},
		}
		if resourceType != "" {
			imp.jobResourceType = resourceType
		}
		return imp
	}

	// Job resource_type acceptance: empty -> files, files -> files, mails -> mails, others -> invalid.
	for _, tc := range []struct {
		name         string
		job          BackupCatalogJob
		wantType     string
		wantInvalid  bool
	}{
		{name: "legacy omitted resource_type", job: BackupCatalogJob{SourceProvider: "nextcloud", SelectedPaths: []string{"/docs"}}, wantType: DefaultBackupResourceType},
		{name: "explicit files", job: BackupCatalogJob{SourceProvider: "nextcloud", ResourceType: DefaultBackupResourceType, SelectedPaths: []string{"/docs"}}, wantType: DefaultBackupResourceType},
		{name: "mails whole mailbox", job: BackupCatalogJob{SourceProvider: "gmail", ResourceType: MailBackupResourceType}, wantType: MailBackupResourceType},
		{name: "mails selected folders", job: BackupCatalogJob{SourceProvider: "imap", ResourceType: MailBackupResourceType, SelectedPaths: []string{"/INBOX"}}, wantType: MailBackupResourceType},
		{name: "unsupported resource_type", job: BackupCatalogJob{SourceProvider: "nextcloud", ResourceType: "calendars"}, wantInvalid: true},
		{name: "selected path with nul byte", job: BackupCatalogJob{SourceProvider: "imap", ResourceType: MailBackupResourceType, SelectedPaths: []string{"/IN\x00BOX"}}, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp := newImporter("")
			err := imp.addJob(&tc.job)
			if tc.wantInvalid {
				if !errors.Is(err, ErrBackupCatalogInvalid) {
					t.Fatalf("addJob() = %v, want ErrBackupCatalogInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("addJob() = %v", err)
			}
			if imp.jobResourceType != tc.wantType {
				t.Errorf("jobResourceType = %q, want %q", imp.jobResourceType, tc.wantType)
			}
		})
	}

	// Mail item validation.
	records := testMailCatalog(t)
	validDir := *records[5].Item
	validMsg := *records[6].Item

	imp := newImporter(MailBackupResourceType)
	if err := imp.addItem(&validDir); err != nil {
		t.Fatalf("valid mail dir: %v", err)
	}
	if err := imp.addItem(&validMsg); err != nil {
		t.Fatalf("valid mail msg: %v", err)
	}
	if err := imp.finishItem(); err != nil {
		t.Fatalf("finishItem(): %v", err)
	}

	for name, mutate := range map[string]func(*BackupCatalogItem){
		"missing metadata on available mail": func(it *BackupCatalogItem) { it.Metadata = nil },
		"non-object metadata":                func(it *BackupCatalogItem) { it.Metadata = json.RawMessage(`["not","object"]`) },
		"wrong field type in metadata":       func(it *BackupCatalogItem) { it.Metadata = json.RawMessage(`{"folder":"/INBOX","uid_validity":"bad","uid":1}`) },
		"missing folder in metadata":         func(it *BackupCatalogItem) { it.Metadata = json.RawMessage(`{"uid_validity":1,"uid":1}`) },
		"zero uid_validity in metadata":      func(it *BackupCatalogItem) { it.Metadata = json.RawMessage(`{"folder":"/INBOX","uid_validity":0,"uid":1}`) },
		"zero uid in metadata":               func(it *BackupCatalogItem) { it.Metadata = json.RawMessage(`{"folder":"/INBOX","uid_validity":1,"uid":0}`) },
		"nul byte in metadata":               func(it *BackupCatalogItem) { it.Metadata = json.RawMessage("{\"folder\":\"/INBOX\",\"uid_validity\":1,\"uid\":1,\"subject\":\"a\x00b\"}") },
	} {
		t.Run(name, func(t *testing.T) {
			copyItem := validMsg
			mutate(&copyItem)
			if err := newImporter(MailBackupResourceType).addItem(&copyItem); !errors.Is(err, ErrBackupCatalogInvalid) {
				t.Errorf("%s: addItem() = %v, want ErrBackupCatalogInvalid", name, err)
			}
		})
	}
}

func TestImportedMailCatalogRoundTripsResourceTypeAndMailFields(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx := context.Background()
	jobID, lease := database.createImport(t)
	records := testMailCatalog(t)
	if err := importBackupCatalogContext(ctx, database.DB, lease, jobID, BackupCatalogSizeLimit, recordReader(records)); err != nil {
		t.Fatal(err)
	}
	job, err := getBackupJobForOwnerContext(ctx, database.DB, jobID, database.userID)
	if err != nil {
		t.Fatal(err)
	}
	if job.EffectiveResourceType() != MailBackupResourceType || job.SourceProvider != "gmail" || !job.Imported || job.Status != "IMPORTED" {
		t.Fatalf("job = %+v", job)
	}
	exported, omitted := database.export(t, jobID, BackupCatalogSizeLimit)
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0", omitted)
	}
	if len(exported) == 0 || exported[0].Job == nil || exported[0].Job.ResourceType != MailBackupResourceType {
		t.Fatalf("exported job = %+v, want resource_type=%q", exported[0].Job, MailBackupResourceType)
	}
	var gotMeta MailSnapshotMetadata
	foundMsg := false
	for _, rec := range exported {
		if rec.Item != nil && !rec.Item.IsDir {
			foundMsg = true
			if err := json.Unmarshal(rec.Item.Metadata, &gotMeta); err != nil {
				t.Fatalf("unmarshal exported mail metadata: %v", err)
			}
		}
	}
	if !foundMsg {
		t.Fatal("exported catalog did not include mail message item")
	}
	var wantMeta MailSnapshotMetadata
	if err := json.Unmarshal(records[6].Item.Metadata, &wantMeta); err != nil {
		t.Fatal(err)
	}
	if gotMeta.Folder != wantMeta.Folder || gotMeta.Mailbox != wantMeta.Mailbox ||
		gotMeta.UIDValidity != wantMeta.UIDValidity || gotMeta.UID != wantMeta.UID ||
		gotMeta.Subject != wantMeta.Subject || gotMeta.Sender != wantMeta.Sender ||
		gotMeta.MessageID != wantMeta.MessageID || gotMeta.SentDate != wantMeta.SentDate ||
		len(gotMeta.Flags) != len(wantMeta.Flags) || len(gotMeta.Keywords) != len(wantMeta.Keywords) ||
		len(gotMeta.Labels) != len(wantMeta.Labels) {
		t.Errorf("exported mail metadata = %+v, want %+v", gotMeta, wantMeta)
	}
}
