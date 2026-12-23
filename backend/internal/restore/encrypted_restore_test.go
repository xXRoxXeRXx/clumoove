package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/storage"
)

const (
	encryptedTestRepositoryID = "11111111-2222-3333-4444-555555555555"
	encryptedTestPassphrase   = "correct horse battery staple"
	encryptedTestSecret       = "01234567890123456789012345678901"
)

// encryptedRestoreStore adds a preview and its catalogued keys to the fake
// restore store, as the API and the worker see them.
type encryptedRestoreStore struct {
	*inMemoryBoxRestoreStore
	preview  db.RestorePreviewKeys
	consumed bool
	dataKeys db.RestoreDataKeys
}

func (s *encryptedRestoreStore) GetRestorePreviewKeysContext(context.Context, string, string) (*db.RestorePreviewKeys, error) {
	if s.consumed {
		return nil, db.ErrRestorePreviewInvalidState
	}
	return &s.preview, nil
}

func (s *encryptedRestoreStore) ConsumeRestorePreviewContext(_ context.Context, _, _ string, dataKeys db.RestoreDataKeys) (*db.RestoreJob, *db.RestoreRun, error) {
	s.consumed, s.dataKeys = true, dataKeys
	return &db.RestoreJob{ID: "rjob-1"}, &db.RestoreRun{ID: s.item.RestoreRunID}, nil
}

func (s *encryptedRestoreStore) GetRestoreRunDataKeysContext(context.Context, string) (db.RestoreDataKeys, error) {
	return s.dataKeys, nil
}

// encryptedRestore is one file of a v2 backup, stored by several backup runs.
type encryptedRestore struct {
	t             *testing.T
	repo, target  *boxRestoreFakeServer
	store         *encryptedRestoreStore
	content       []byte
	keys          []*backuprepo.DataKey
	withoutRanges bool
	offline       bool
	logs          bytes.Buffer
}

// newEncryptedRestore stores each run's chunks in a pack of its own, after a
// block that the restored file does not need.
func newEncryptedRestore(t *testing.T, runs ...[][]byte) *encryptedRestore {
	t.Helper()
	r := &encryptedRestore{t: t, repo: newBoxRestoreFakeServer("box-repo-token"), target: newBoxRestoreFakeServer("box-target-token")}
	t.Cleanup(r.repo.close)
	t.Cleanup(r.target.close)
	_, base := newBoxRestoreTestSetup(t, r.repo, r.target, []byte("unrelated v1 pack"), "/restored/target.bin", "RENAME")
	r.store = &encryptedRestoreStore{inMemoryBoxRestoreStore: base}

	pair, err := backuprepo.GenerateKeyPair(encryptedTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	r.store.repoConn.FormatVersion, r.store.repoConn.RepositoryID = 2, encryptedTestRepositoryID
	r.store.preview = db.RestorePreviewKeys{FormatVersion: 2, RepositoryID: encryptedTestRepositoryID, KeyPair: pair, WrappedDataKeys: map[string][]byte{}}
	r.store.blocks = nil

	folder := r.repo.addFolder("0", "encrypted")
	for i, chunks := range runs {
		key, wrapped, err := backuprepo.NewDataKey(encryptedTestRepositoryID, pair.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		r.keys = append(r.keys, key)
		r.store.preview.WrappedDataKeys[key.ID()] = wrapped
		name := fmt.Sprintf("%d.pack", i)
		pack, blocks := encryptPack(t, "/encrypted/"+name, key, append([][]byte{[]byte("a block of another file")}, chunks...))
		r.repo.addFile(folder, name, pack)
		for _, block := range blocks[1:] {
			block.Ordinal = len(r.store.blocks)
			r.store.blocks = append(r.store.blocks, block)
		}
		r.content = append(r.content, bytes.Join(chunks, nil)...)
	}
	hash := sha256.Sum256(r.content)
	r.store.item.SizeBytes, r.store.item.FileSHA256 = int64(len(r.content)), hash[:]
	return r
}

// encryptPack returns a v2 pack and what the catalog records about its blocks.
func encryptPack(t *testing.T, path string, key *backuprepo.DataKey, chunks [][]byte) ([]byte, []db.RestoreItemBlock) {
	t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	sealed := make([]backuprepo.StoredBlock, len(chunks))
	for i, chunk := range chunks {
		if sealed[i], err = format.SealBlock(backuprepo.Entry{Hash: sha256.Sum256(chunk), Data: chunk}, key); err != nil {
			t.Fatal(err)
		}
	}
	var encoded bytes.Buffer
	pack, err := format.EncodePack(&encoded, sealed)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []db.RestoreItemBlock
	if _, err := format.ValidatePack(bytes.NewReader(encoded.Bytes()), pack.ID, func(offset int64, block backuprepo.StoredBlock) error {
		i := len(blocks)
		blocks = append(blocks, db.RestoreItemBlock{
			PackPath: path, PackSHA256: pack.ID[:], PackSizeBytes: int64(encoded.Len()), PayloadOffset: offset, PayloadLength: len(block.Payload),
			BlockSHA256: sealed[i].Hash[:], PlaintextSize: len(chunks[i]), PackBlockID: sealed[i].ID[:], DataKeyID: key.ID(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes(), blocks
}

func (r *encryptedRestore) start(passphrase string) error {
	_, _, err := StartRun(context.Background(), r.store, backuprepo.NewDerivationLimiter(1, 0), encryptedTestSecret, "preview-1", "user-1", []byte(passphrase))
	return err
}

func (r *encryptedRestore) mustStart() {
	r.t.Helper()
	if err := r.start(encryptedTestPassphrase); err != nil {
		r.t.Fatalf("StartRun() error = %v", err)
	}
}

// poll lets a new worker process the item once.
func (r *encryptedRestore) poll() {
	r.t.Helper()
	r.store.itemClaimed, r.store.failedCode, r.store.retriedCode = false, "", ""
	packReaders, err := NewPackReaderLimiter(1)
	if err != nil {
		r.t.Fatal(err)
	}
	coord := mustNewTestCoordinator(r.t, Config{
		EncryptionKey: encryptedTestSecret, Store: r.store, PackReaders: packReaders,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			if r.offline {
				return nil, errors.New("connection refused")
			}
			if r.withoutRanges {
				// Hides the provider's range capability.
				return struct{ RepositorySource }{r.repo.newProvider(r.t)}, nil
			}
			return r.repo.newProvider(r.t), nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return r.target.newProvider(r.t), nil
		},
	})
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		r.t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
}

func (r *encryptedRestore) assertRestored() {
	r.t.Helper()
	if !r.store.completed {
		r.t.Fatalf("item not completed: retried %q, failed %q", r.store.retriedCode, r.store.failedCode)
	}
	provider := r.target.newProvider(r.t)
	defer provider.Close()
	reader, err := provider.StreamDownload(context.Background(), "files", "/restored/target.bin")
	if err != nil {
		r.t.Fatal(err)
	}
	defer reader.Close()
	if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, r.content) {
		r.t.Errorf("restored %d bytes (%v) that differ from the original %d bytes", len(got), err, len(r.content))
	}
}

func (r *encryptedRestore) assertFailed(code string) {
	r.t.Helper()
	if r.store.failedCode != code || r.store.retriedCode != "" || r.store.completed {
		r.t.Errorf("item = (failed %q, retried %q, completed %v), want a permanent %s", r.store.failedCode, r.store.retriedCode, r.store.completed, code)
	}
}

// twoRuns is a file whose blocks were written by two backup runs.
func twoRuns() [][][]byte {
	return [][][]byte{
		{bytes.Repeat([]byte("a"), backuprepo.BlockSize), []byte("second block")},
		{[]byte("changed tail")},
	}
}

func TestEncryptedRestoreMatchesTheOriginal(t *testing.T) {
	for _, withoutRanges := range []bool{false, true} {
		t.Run(fmt.Sprintf("without ranges %v", withoutRanges), func(t *testing.T) {
			r := newEncryptedRestore(t, twoRuns()...)
			r.withoutRanges = withoutRanges
			r.mustStart()

			r.poll()

			r.assertRestored()
			if withoutRanges {
				if r.repo.fullDownloads != 2 || len(r.repo.downloadRanges) != 0 {
					t.Errorf("downloads: full=%d ranges=%v, want each pack once", r.repo.fullDownloads, r.repo.downloadRanges)
				}
				return
			}
			var want []string
			for _, block := range r.store.blocks {
				want = append(want, fmt.Sprintf("bytes=%d-%d", block.PayloadOffset, block.PayloadOffset+int64(block.PayloadLength)-1))
			}
			if r.repo.fullDownloads != 0 || fmt.Sprint(r.repo.downloadRanges) != fmt.Sprint(want) {
				t.Errorf("downloads: full=%d ranges=%v, want only %v", r.repo.fullDownloads, r.repo.downloadRanges, want)
			}
		})
	}
}

func TestRestoreStartNeedsTheRightPassphraseAndKeepsThePreview(t *testing.T) {
	r := newEncryptedRestore(t, twoRuns()...)

	if err := r.start(""); !errors.Is(err, ErrPassphraseRequired) {
		t.Errorf("start without passphrase = %v, want ErrPassphraseRequired", err)
	}
	if err := r.start("incorrect horse battery staple"); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("start with a wrong passphrase = %v, want ErrWrongPassphrase", err)
	}
	if r.store.consumed || r.store.dataKeys != nil {
		t.Fatal("a refused passphrase used up the preview")
	}

	r.mustStart()
	r.poll()
	r.assertRestored()
}

func TestRestoreStartWithDamagedKeyMaterialKeepsThePreview(t *testing.T) {
	r := newEncryptedRestore(t, twoRuns()...)
	r.store.preview.WrappedDataKeys[r.keys[1].ID()][3] ^= 1

	err := r.start(encryptedTestPassphrase)

	if !errors.Is(err, backuprepo.ErrInvalidKeyMaterial) || r.store.consumed {
		t.Errorf("start = %v (consumed %v), want ErrInvalidKeyMaterial and an unused preview", err, r.store.consumed)
	}
}

func TestUnencryptedRestoreStartsWithoutKeys(t *testing.T) {
	r := newEncryptedRestore(t, twoRuns()...)
	r.store.preview = db.RestorePreviewKeys{FormatVersion: 1}

	if err := r.start(""); err != nil || !r.store.consumed || r.store.dataKeys != nil {
		t.Errorf("start = %v (consumed %v, keys %v), want a run without keys", err, r.store.consumed, r.store.dataKeys)
	}
}

func TestEncryptedRestoreStoresNoPlaintextSecrets(t *testing.T) {
	r := newEncryptedRestore(t, twoRuns()...)
	r.mustStart()
	r.poll()

	if len(r.store.dataKeys) != 2 {
		t.Errorf("stored data keys = %d, want 2", len(r.store.dataKeys))
	}
	stored := fmt.Sprintf("%v %s", r.store.dataKeys, r.logs.String())
	if strings.Contains(stored, encryptedTestPassphrase) {
		t.Error("passphrase was stored or logged")
	}
	for _, key := range r.keys {
		if raw := key.Bytes(); strings.Contains(stored, hex.EncodeToString(raw)) || strings.Contains(stored, string(raw)) {
			t.Error("plaintext data key was stored or logged")
		}
	}
}

func TestEncryptedRestoreContinuesWithANewWorker(t *testing.T) {
	r := newEncryptedRestore(t, twoRuns()...)
	r.mustStart()
	r.offline = true
	r.poll()
	if r.store.completed || r.store.retriedCode == "" {
		t.Fatalf("interrupted item = (completed %v, retried %q), want a retry", r.store.completed, r.store.retriedCode)
	}

	r.offline = false
	r.poll()

	r.assertRestored()
}

func TestMissingDataKeyIsNotReportedAsDamage(t *testing.T) {
	for name, change := range map[string]func(*encryptedRestore){
		"run without keys": func(r *encryptedRestore) { r.store.dataKeys = nil },
		"one key missing":  func(r *encryptedRestore) { delete(r.store.dataKeys, r.keys[1].ID()) },
		"unreadable key":   func(r *encryptedRestore) { r.store.dataKeys[r.keys[1].ID()] = "v1:00" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newEncryptedRestore(t, twoRuns()...)
			r.mustStart()
			change(r)

			r.poll()

			r.assertFailed("RESTORE_KEY_UNAVAILABLE")
			if r.repo.fullDownloads != 0 || len(r.repo.downloadRanges) != 0 {
				t.Errorf("downloads: full=%d ranges=%v, want none", r.repo.fullDownloads, r.repo.downloadRanges)
			}
		})
	}
}

func TestEncryptedRestoreRejectsMisplacedBlocks(t *testing.T) {
	for name, change := range map[string]func(*encryptedRestore){
		"swapped payloads": func(r *encryptedRestore) {
			a, b := &r.store.blocks[1], &r.store.blocks[2]
			a.PackPath, b.PackPath = b.PackPath, a.PackPath
			a.PackSHA256, b.PackSHA256 = b.PackSHA256, a.PackSHA256
			a.PayloadOffset, b.PayloadOffset = b.PayloadOffset, a.PayloadOffset
		},
		"plaintext block in an encrypted repository": func(r *encryptedRestore) {
			pack, id, offset := buildTestPackWithTwoBlocks(r.t, []byte("other"), []byte("plain block"))
			r.repo.addFile("0", "plain.pack", pack)
			hash := sha256.Sum256([]byte("plain block"))
			r.store.blocks[1] = db.RestoreItemBlock{Ordinal: 1, PackPath: "/plain.pack", PackSHA256: id[:], PackSizeBytes: int64(len(pack)),
				PayloadOffset: offset, PayloadLength: 11, BlockSHA256: hash[:], PlaintextSize: 11, PackBlockID: r.store.blocks[1].PackBlockID, DataKeyID: r.keys[0].ID()}
		},
		"encrypted repository read as v1": func(r *encryptedRestore) { r.store.repoConn.FormatVersion = 1 },
	} {
		for _, withoutRanges := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, without ranges %v", name, withoutRanges), func(t *testing.T) {
				// "second block" and "changed tail" have the same length.
				r := newEncryptedRestore(t, twoRuns()...)
				r.withoutRanges = withoutRanges
				r.mustStart()
				change(r)

				r.poll()

				r.assertFailed("RESTORE_TRANSFER_FAILED")
			})
		}
	}
}
