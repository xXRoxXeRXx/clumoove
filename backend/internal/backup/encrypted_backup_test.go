package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/observability"
	"backend/internal/storage"
)

const (
	encryptedTestMarker     = `{"repository_id":"11111111-2222-3333-4444-555555555555","format_version":2,"block_size":4194304,"target_pack_size":67108864,"compression":"none","encryption":"aes-256-gcm"}` + "\n"
	encryptedTestPassphrase = "correct horse battery staple"
)

// encryptedBackup is one v2 repository that several workers back up to in turn.
type encryptedBackup struct {
	t      *testing.T
	keys   backuprepo.KeyPair
	job    *db.BackupJob
	store  *inMemoryBoxBackupStore
	source *minimalBackupSource
	target *uploadHookTarget
	logs   bytes.Buffer
	runs   int
}

// uploadHookTarget lets a test observe, change or fail an upload, and change
// what a download returns.
type uploadHookTarget struct {
	minimalBackupTarget
	onUpload   func(path string, data []byte) ([]byte, error)
	onDownload func(data []byte) []byte
	onDelete   func(path string)
}

func (t *uploadHookTarget) DeleteFile(ctx context.Context, resourceType, path string) error {
	if t.onDelete != nil {
		t.onDelete(path)
	}
	return t.minimalBackupTarget.DeleteFile(ctx, resourceType, path)
}

func (t *uploadHookTarget) StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error) {
	reader, err := t.minimalBackupTarget.StreamDownload(ctx, resourceType, path)
	if err != nil || t.onDownload == nil {
		return reader, err
	}
	data, err := io.ReadAll(reader)
	return io.NopCloser(bytes.NewReader(t.onDownload(data))), err
}

func (t *uploadHookTarget) StreamUpload(ctx context.Context, resourceType, path string, stream io.Reader, size int64) error {
	data, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	if t.onUpload != nil {
		if data, err = t.onUpload(path, data); err != nil {
			return err
		}
	}
	return t.minimalBackupTarget.StreamUpload(ctx, resourceType, path, bytes.NewReader(data), size)
}

func newEncryptedBackup(t *testing.T) *encryptedBackup {
	t.Helper()
	keys, err := backuprepo.GenerateKeyPair(formatTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	job := formatTestJob(2)
	job.EncryptionPublicKey = keys.PublicKey
	job.SelectedPaths = nil
	return &encryptedBackup{
		t: t, keys: keys, job: job,
		store:  newInMemoryBoxBackupStore(job, nil),
		source: &minimalBackupSource{resources: map[string]storage.CloudResource{}, contents: map[string][]byte{}},
		target: &uploadHookTarget{minimalBackupTarget: minimalBackupTarget{files: map[string][]byte{}}},
	}
}

func (b *encryptedBackup) addFile(path string, content []byte) {
	b.source.resources[path] = storage.CloudResource{Path: path, Size: int64(len(content)), LastModified: time.Date(2026, 4, 10, 9, 30, 0, 0, time.UTC)}
	b.source.contents[path] = content
	b.job.SelectedPaths = append(b.job.SelectedPaths, path)
}

// run executes one backup run with a new worker and returns its outcome.
func (b *encryptedBackup) run() *db.BackupRun {
	b.t.Helper()
	b.runs++
	run := &db.BackupRun{ID: fmt.Sprintf("run-%d", b.runs), Generation: b.runs, State: "SCANNING"}
	b.store.run, b.store.runClaimed = run, false
	coord := mustNewTestCoordinator(b.t, Config{
		Store: b.store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return b.source, b.target, nil
		},
	})
	ctx := observability.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&b.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if worked, err := coord.PollOnce(ctx); err != nil || !worked {
		b.t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	return run
}

func (b *encryptedBackup) mustRun() {
	b.t.Helper()
	if run := b.run(); run.State != "COMPLETED" {
		b.t.Fatalf("run = (%q, %q), want COMPLETED\n%s", run.State, run.ErrorCode.String, b.logs.String())
	}
}

func (b *encryptedBackup) packPaths() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(b.target.files)), func(name string) bool {
		return name == formatTestMarkerPath || strings.HasSuffix(name, ".catalog")
	})
}

func (b *encryptedBackup) dataKeys() map[string]*backuprepo.DataKey {
	b.t.Helper()
	private, err := b.keys.Unlock(formatTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		b.t.Fatal(err)
	}
	keys := map[string]*backuprepo.DataKey{}
	for id, wrapped := range b.store.dataKeys {
		if keys[id], err = private.UnwrapDataKey(id, wrapped); err != nil {
			b.t.Fatalf("unwrap data key %s: %v", id, err)
		}
	}
	return keys
}

// assertReadable reads every file of every visible snapshot with nothing but
// the passphrase, the catalog and the target.
func (b *encryptedBackup) assertReadable() {
	b.t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		b.t.Fatal(err)
	}
	keys := b.dataKeys()
	for id, snapshot := range b.store.snapshots {
		if snapshot.State != "READY" {
			continue
		}
		for _, item := range b.store.items[id] {
			var content []byte
			for _, blockID := range item.BlockIDs {
				block := b.store.recorded[blockID]
				pack := b.target.files[b.store.packs[b.store.blockPack[blockID]].RemotePath]
				ref := backuprepo.BlockRef{ID: backuprepo.BlockID(block.PackBlockID), Hash: [sha256.Size]byte(block.Hash)}
				plaintext, err := format.OpenBlock(ref, pack[block.PayloadOffset:block.PayloadOffset+int64(block.PayloadLength)], keys[block.DataKeyID])
				if err != nil {
					b.t.Fatalf("%s in %s: %v", item.RelativePath, id, err)
				}
				content = append(content, plaintext...)
			}
			if !bytes.Equal(content, b.source.contents["/"+item.RelativePath]) {
				b.t.Errorf("%s in %s differs from the original", item.RelativePath, id)
			}
		}
	}
}

func TestEncryptedBackupHidesContentsFromTheTarget(t *testing.T) {
	b := newEncryptedBackup(t)
	secret := []byte("the quick brown fox keeps this to itself")
	b.addFile("/diary-of-alice.txt", secret)
	b.addFile("/large.bin", bytes.Repeat([]byte("0123456789abcdef"), backuprepo.BlockSize/16+3))
	b.target.onUpload = func(path string, data []byte) ([]byte, error) {
		if strings.Contains(path, "/packs/") && len(b.store.dataKeys) != 1 {
			t.Errorf("%d data keys stored when a pack was uploaded, want 1", len(b.store.dataKeys))
		}
		return data, nil
	}

	b.mustRun()

	if got := string(b.target.files[formatTestMarkerPath]); got != encryptedTestMarker {
		t.Errorf("marker = %q, want %q", got, encryptedTestMarker)
	}
	if packs := b.packPaths(); len(packs) != 1 {
		t.Fatalf("packs = %v, want one", packs)
	}
	forbidden := map[string][]byte{"plaintext": secret, "large plaintext": []byte("0123456789abcdef0123"), "file name": []byte("diary")}
	for _, block := range b.store.recorded {
		forbidden["content hash"] = block.Hash
		forbidden["hex content hash"] = []byte(hex.EncodeToString(block.Hash))
		for path, data := range b.target.files {
			for name, needle := range forbidden {
				if bytes.Contains(data, needle) || strings.Contains(path, string(needle)) {
					t.Errorf("target file %s contains the %s", path, name)
				}
			}
		}
	}
	if len(b.store.checkedPack) != 1 {
		t.Errorf("checked packs = %v, want the sample check to cover the new pack", b.store.checkedPack)
	}
	b.assertReadable()
}

func TestEncryptedBackupKeepsSecretsOutOfLogsAndCatalog(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.mustRun()
	b.target.onUpload = func(string, []byte) ([]byte, error) { return nil, errors.New("disk full") }
	b.addFile("/more.txt", []byte("more"))
	if run := b.run(); run.State != "FAILED" {
		t.Fatalf("run with failing upload = %q, want FAILED", run.State)
	}

	stored := fmt.Sprintf("%s %+v %+v %+v", b.logs.String(), b.store.recorded, b.store.dataKeys, *b.job)
	if strings.Contains(stored, encryptedTestPassphrase) {
		t.Error("passphrase was logged or stored")
	}
	keys := b.dataKeys()
	if len(keys) != 2 {
		t.Fatalf("data keys = %d, want one per run", len(keys))
	}
	for _, key := range keys {
		raw := key.Bytes()
		for _, encoded := range []string{hex.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw), strings.Trim(fmt.Sprint(raw), "[]"), string(raw)} {
			if strings.Contains(stored, encoded) {
				t.Error("plaintext data key was logged or stored")
			}
		}
	}
}

func TestSecondEncryptedRunReusesBlocksUnderItsOwnKey(t *testing.T) {
	b := newEncryptedBackup(t)
	first := bytes.Repeat([]byte("a"), backuprepo.BlockSize)
	b.addFile("/a.bin", first)
	b.mustRun()
	firstPacks := b.packPaths()

	// The new file shares its first block with the first run.
	b.addFile("/b.bin", append(bytes.Clone(first), "new tail"...))
	b.mustRun()

	packs := b.packPaths()
	if len(packs) != 2 {
		t.Fatalf("packs = %v, want one more than %v", packs, firstPacks)
	}
	if len(b.store.recorded) != 2 {
		t.Errorf("recorded blocks = %d, want the shared block stored once", len(b.store.recorded))
	}
	used := map[string]bool{}
	for _, block := range b.store.recorded {
		used[block.DataKeyID] = true
	}
	if len(b.store.dataKeys) != 2 || len(used) != 2 {
		t.Errorf("data keys = %d stored, %d used; want 2 each", len(b.store.dataKeys), len(used))
	}
	b.assertReadable()
}

func TestEncryptedBackupSucceedsAfterAnInterruptedRun(t *testing.T) {
	for _, test := range []struct {
		name      string
		interrupt func(*encryptedBackup)
		wantKeys  int
	}{
		{name: "during the upload", wantKeys: 2, interrupt: func(b *encryptedBackup) {
			b.target.onUpload = func(path string, data []byte) ([]byte, error) {
				if strings.Contains(path, "/packs/") {
					b.target.onUpload = nil
					return nil, errors.New("connection lost")
				}
				return data, nil
			}
		}},
		{name: "after the pack was recorded", wantKeys: 2, interrupt: func(b *encryptedBackup) {
			b.store.catalogErr = errors.New("connection lost")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newEncryptedBackup(t)
			b.addFile("/a.txt", []byte("first file"))
			test.interrupt(b)
			if run := b.run(); run.State != "FAILED" {
				t.Fatalf("interrupted run = %q, want FAILED", run.State)
			}

			b.addFile("/b.txt", []byte("second file"))
			b.mustRun()

			if len(b.store.dataKeys) != test.wantKeys {
				t.Errorf("data keys = %d, want %d", len(b.store.dataKeys), test.wantKeys)
			}
			b.assertReadable()
		})
	}
}

func TestEncryptedBackupRejectsAPackDamagedDuringUpload(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.target.onUpload = func(path string, data []byte) ([]byte, error) {
		if strings.Contains(path, "/packs/") {
			data[40] ^= 1
		}
		return data, nil
	}

	if run := b.run(); run.State != "FAILED" {
		t.Errorf("run = %q, want FAILED", run.State)
	}
	if len(b.store.packs) != 0 || len(b.store.recorded) != 0 {
		t.Errorf("catalog holds %d packs and %d blocks, want none", len(b.store.packs), len(b.store.recorded))
	}
}

func TestSampleCheckDetectsAChangedEncryptedPackWithoutItsKey(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.mustRun()
	b.target.files[b.packPaths()[0]][40] ^= 1

	// Nothing changed at the source, so this run never holds a data key.
	run := b.run()

	if run.State != "FAILED" || run.ErrorCode.String != "BACKUP_VERIFICATION_FAILED" || len(b.store.damagedPacks) != 1 {
		t.Errorf("run = (%q, %q), damaged packs %v; want a failed verification", run.State, run.ErrorCode.String, b.store.damagedPacks)
	}
	if len(b.store.dataKeys) != 1 {
		t.Errorf("data keys = %d, want none for a run without new blocks", len(b.store.dataKeys))
	}
}

func TestRepositoryOfAnotherFormatStopsTheRunBeforeAnyPack(t *testing.T) {
	for _, test := range []struct {
		name    string
		version int
		marker  string
	}{
		{name: "v1 worker in a v2 repository", version: 1, marker: encryptedTestMarker},
		{name: "v2 worker in a v1 repository", version: 2, marker: formatTestMarker},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newEncryptedBackup(t)
			b.addFile("/note.txt", []byte("note"))
			b.job.FormatVersion = test.version
			b.target.files[formatTestMarkerPath] = []byte(test.marker)

			run := b.run()

			if run.State != "FAILED" || run.ErrorCode.String != "BACKUP_REPOSITORY_FORMAT_INVALID" {
				t.Errorf("run = (%q, %q), want BACKUP_REPOSITORY_FORMAT_INVALID", run.State, run.ErrorCode.String)
			}
			if len(b.packPaths()) != 0 || string(b.target.files[formatTestMarkerPath]) != test.marker {
				t.Errorf("target was changed: %v", b.packPaths())
			}
		})
	}
}

func TestEncryptedJobWithoutPublicKeyNeverUploadsAPack(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.job.EncryptionPublicKey = nil

	if run := b.run(); run.State != "FAILED" {
		t.Errorf("run = %q, want FAILED", run.State)
	}
	if packs := b.packPaths(); len(packs) != 0 {
		t.Errorf("packs = %v, want none", packs)
	}
}
