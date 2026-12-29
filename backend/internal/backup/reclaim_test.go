package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

// cleanupStore has packs that can be deleted and packs to compact. It logs the
// steps whose order protects the packs that a catalog copy still needs.
type cleanupStore struct {
	*copyStore
	steps       *[]string
	reclaimable []db.BackupPack
	candidates  []db.BackupPack
	live        []db.BackupLiveBlock
	claimLost   bool
	packsInUse  bool
	queued      []string
	retried     bool
}

func (s *cleanupStore) step(name string) { *s.steps = append(*s.steps, name) }

func (s *cleanupStore) RecordBackupCatalogCopyContext(ctx context.Context, jobID string, stored db.BackupCatalogCopy) error {
	s.step("record copy")
	return s.copyStore.RecordBackupCatalogCopyContext(ctx, jobID, stored)
}
func (s *cleanupStore) ExpireBackupSnapshotsContext(context.Context, string, int) error {
	s.step("expire")
	return nil
}
func (s *cleanupStore) ListBackupReclaimablePacksContext(context.Context, string, int) ([]db.BackupPack, error) {
	return slices.Clone(s.reclaimable), nil
}
func (s *cleanupStore) MarkBackupPackDeletePendingContext(_ context.Context, _ db.Lease, _, id string) (bool, error) {
	if s.claimLost {
		return false, nil
	}
	s.step("reserve " + id)
	return true, nil
}
func (s *cleanupStore) MarkBackupPackDeletedContext(_ context.Context, _, id string) error {
	s.step("forget " + id)
	return nil
}
func (s *cleanupStore) FindBackupCompactionCandidateContext(context.Context, string) (*db.BackupPack, error) {
	if len(s.candidates) == 0 {
		return nil, nil
	}
	return &s.candidates[0], nil
}
func (s *cleanupStore) ListBackupLiveBlocksContext(context.Context, string, string) ([]db.BackupLiveBlock, error) {
	return s.live, nil
}
func (s *cleanupStore) ReplaceBackupPackLocatorsContext(context.Context, string, string, string, []byte, int64, []db.BackupPackBlock, []string) (string, error) {
	s.step("replace " + s.candidates[0].ID)
	s.reclaimable = append(s.reclaimable, s.candidates[0])
	s.candidates = s.candidates[1:]
	return "replacement", nil
}
func (s *cleanupStore) EnqueueBackupMaintenanceContext(_ context.Context, _, kind string) error {
	s.queued = append(s.queued, kind)
	return nil
}
func (s *cleanupStore) DeleteUnusedBackupDataKeysContext(context.Context, string) error {
	s.step("drop keys")
	return nil
}
func (s *cleanupStore) ListBackupPacksForDeletionContext(context.Context, string, int) ([]db.BackupPack, error) {
	return s.reclaimable, nil
}
func (s *cleanupStore) HasBackupPacksContext(context.Context, string) (bool, error) {
	return s.packsInUse, nil
}
func (s *cleanupStore) RetryBackupMaintenanceContext(context.Context, db.Lease, string) error {
	s.retried = true
	return nil
}
func (s *cleanupStore) DeleteBackupJobAfterRepositoryCleanupContext(context.Context, string) (bool, error) {
	s.step("delete job")
	return true, nil
}

type cleanupFixture struct {
	*copyFixture
	store  *cleanupStore
	format backuprepo.Format
	steps  []string
}

// newCleanupFixture returns an encrypted repository. Paths in its log are base
// names, and the ones of catalog copies are just "copy".
func newCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	f := &cleanupFixture{copyFixture: newCopyFixture(t), format: format}
	f.store = &cleanupStore{copyStore: f.copyFixture.store, steps: &f.steps}
	name := func(file string) string {
		if strings.HasSuffix(file, ".catalog") {
			return "copy"
		}
		for _, pack := range append(slices.Clone(f.store.reclaimable), f.store.candidates...) {
			if pack.RemotePath == file {
				return pack.ID
			}
		}
		return path.Base(file)
	}
	f.target.onUpload = func(file string, data []byte) ([]byte, error) {
		if strings.HasSuffix(file, ".pack") {
			f.steps = append(f.steps, "upload pack")
		} else {
			f.steps = append(f.steps, "upload "+name(file))
		}
		return data, nil
	}
	f.target.onDelete = func(file string) { f.steps = append(f.steps, "delete "+name(file)) }
	return f
}

// pack stores a pack with one block for each ID.
func (f *cleanupFixture) pack(id string, blocks ...byte) db.BackupPack {
	f.t.Helper()
	var stored []backuprepo.StoredBlock
	for _, block := range blocks {
		stored = append(stored, backuprepo.StoredBlock{BlockRef: backuprepo.BlockRef{ID: backuprepo.BlockID{block}}, Payload: bytes.Repeat([]byte{block}, f.format.PayloadLength(1))})
	}
	var encoded bytes.Buffer
	if _, err := f.format.EncodePack(&encoded, stored); err != nil {
		f.t.Fatal(err)
	}
	return storePack(&f.target.minimalBackupTarget, id, encoded.Bytes())
}

// compactable adds a pack of which only the first of two blocks is needed.
func (f *cleanupFixture) compactable(id string, first byte) {
	f.t.Helper()
	f.store.candidates = append(f.store.candidates, f.pack(id, first, first+1))
	if len(f.store.candidates) == 1 {
		blockID := backuprepo.BlockID{first}
		f.store.live = []db.BackupLiveBlock{{ID: "block", Hash: make([]byte, 32), Size: 1, PackBlockID: blockID[:]}}
	}
}

func (f *cleanupFixture) assertSteps(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.steps, want) {
		f.t.Errorf("steps = %q\nwant    %q", f.steps, want)
	}
}

func (f *cleanupFixture) assertQueued(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.store.queued, want) {
		f.t.Errorf("queued = %q, want %q", f.store.queued, want)
	}
}

func (f *cleanupFixture) retain() error {
	return retention{store: f.store}.run(context.Background(), db.Lease{}, f.job, f.format, f.target)
}

func (f *cleanupFixture) compact() error {
	return compaction{store: f.store, packWriterSlots: make(chan struct{}, 1)}.run(context.Background(), db.Lease{}, f.job, f.format, f.target)
}

func TestRetentionDeletesPacksAfterTheCatalogCopy(t *testing.T) {
	f := newCleanupFixture(t)
	f.store.reclaimable = []db.BackupPack{f.pack("old", 1)}

	if err := f.retain(); err != nil {
		t.Fatal(err)
	}
	f.assertSteps("expire", "upload copy", "record copy", "reserve old", "delete old", "forget old", "drop keys")
	f.assertQueued()
}

func TestRetentionDeletesNoPackWithoutACatalogCopy(t *testing.T) {
	f := newCleanupFixture(t)
	f.store.reclaimable = []db.BackupPack{f.pack("old", 1)}
	f.store.recordErr = errors.New("database unavailable")

	if err := f.retain(); !errors.Is(err, f.store.recordErr) {
		t.Fatalf("run() = %v, want the database error", err)
	}
	f.assertSteps("expire", "upload copy", "record copy")
}

func TestRetentionQueuesWhatIsLeft(t *testing.T) {
	t.Run("more packs", func(t *testing.T) {
		f := newCleanupFixture(t)
		f.store.claimLost = true // skips the deletions
		f.store.reclaimable = make([]db.BackupPack, 1000)
		f.compactable("half", 1)
		if err := f.retain(); err != nil {
			t.Fatal(err)
		}
		f.assertQueued("RETENTION")
	})
	t.Run("a pack to compact", func(t *testing.T) {
		f := newCleanupFixture(t)
		f.compactable("half", 1)
		if err := f.retain(); err != nil {
			t.Fatal(err)
		}
		f.assertQueued("COMPACTION")
	})
}

func TestPackReclaimer(t *testing.T) {
	failure := errors.New("connection refused")
	for _, test := range []struct {
		name      string
		claimLost bool
		deleteErr error
		wantSteps []string
		wantKept  bool
	}{
		{name: "deleted", wantSteps: []string{"reserve old", "delete old", "forget old"}},
		{name: "not reserved", claimLost: true, wantKept: true},
		{name: "target refuses", deleteErr: failure, wantSteps: []string{"reserve old"}, wantKept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCleanupFixture(t)
			pack := f.pack("old", 1)
			f.store.reclaimable, f.store.claimLost = []db.BackupPack{pack}, test.claimLost

			more, err := packReclaimer{store: f.store}.run(context.Background(), db.Lease{}, f.job, failedDeletionTarget{f.target, test.deleteErr})

			if more || !errors.Is(err, test.deleteErr) {
				t.Errorf("run() = (%v, %v), want (false, %v)", more, err, test.deleteErr)
			}
			f.assertSteps(test.wantSteps...)
			if _, kept := f.target.files[pack.RemotePath]; kept != test.wantKept {
				t.Errorf("pack kept = %v, want %v", kept, test.wantKept)
			}
		})
	}
}

// failedDeletionTarget fails deletions with err, unless it is nil.
type failedDeletionTarget struct {
	*uploadHookTarget
	err error
}

func (t failedDeletionTarget) DeleteFile(ctx context.Context, resourceType, file string) error {
	if t.err != nil {
		return t.err
	}
	return t.uploadHookTarget.DeleteFile(ctx, resourceType, file)
}

func TestCompactionDeletesThePackAfterTheCatalogCopy(t *testing.T) {
	f := newCleanupFixture(t)
	f.compactable("half", 1)

	if err := f.compact(); err != nil {
		t.Fatal(err)
	}
	f.assertSteps("upload pack", "replace half", "upload copy", "record copy", "reserve half", "delete half", "forget half", "drop keys")
	f.assertQueued()
}

func TestCompactionKeepsOldPacksUntilTheLastIsCompacted(t *testing.T) {
	f := newCleanupFixture(t)
	f.compactable("first", 1)
	f.compactable("second", 3)

	if err := f.compact(); err != nil {
		t.Fatal(err)
	}
	f.assertSteps("upload pack", "replace first", "drop keys")
	f.assertQueued("COMPACTION")
}

func TestCompactionChangesNothingIfThePackIsDamaged(t *testing.T) {
	f := newCleanupFixture(t)
	f.compactable("half", 1)
	f.target.files[f.store.candidates[0].RemotePath][40] ^= 1

	if err := f.compact(); err == nil {
		t.Fatal("a damaged pack was compacted")
	}
	f.assertSteps()
}

func TestCompactionWaitsForAPackWriterSlot(t *testing.T) {
	f := newCleanupFixture(t)
	f.compactable("half", 1)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := compaction{store: f.store, packWriterSlots: slots}.run(ctx, db.Lease{}, f.job, f.format, f.target)

	if !errors.Is(err, context.Canceled) || len(slots) != 1 {
		t.Errorf("run() = %v with %d slots taken, want it cancelled and the slot untouched", err, len(slots))
	}
	f.assertSteps()
}

func TestRepositoryRemoval(t *testing.T) {
	for _, inUse := range []bool{false, true} {
		t.Run(fmt.Sprintf("packs in use %v", inUse), func(t *testing.T) {
			f := newCleanupFixture(t)
			f.mustCopyCatalog(1)
			f.target.files[f.job.RepositoryRoot+"/"+backuprepo.MarkerName] = []byte("marker")
			f.store.reclaimable, f.store.packsInUse = []db.BackupPack{f.pack("old", 1)}, inUse
			f.steps = nil

			if err := (repositoryRemoval{store: f.store}).run(context.Background(), &db.BackupMaintenance{}, f.job, f.target); err != nil {
				t.Fatal(err)
			}
			want := []string{"delete old", "forget old"}
			if !inUse {
				// The marker goes last at the target, and the job after it.
				want = append(want, "delete copy", "delete "+backuprepo.MarkerName, "delete job")
			}
			f.assertSteps(want...)
			if f.store.retried != inUse {
				t.Errorf("retried = %v, want %v", f.store.retried, inUse)
			}
		})
	}
}
