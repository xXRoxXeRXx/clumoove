package backup

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/restore"
)

// maintainedStore adds repository maintenance to the in-memory catalog. It
// follows the rules of the SQL store for snapshots, blocks and packs.
type maintainedStore struct {
	*inMemoryBoxBackupStore
	queue     []*db.BackupMaintenance
	retryCode string

	targets    []db.BackupVerifyTarget
	jobDeleted bool
}

func (s *maintainedStore) ClaimNextQueuedBackupRunContext(context.Context) (*db.BackupJob, *db.BackupRun, error) {
	return nil, nil, nil
}
func (s *maintainedStore) ClaimNextBackupMaintenanceForWorkerContext(context.Context, string) (*db.BackupMaintenance, error) {
	if len(s.queue) == 0 {
		return nil, nil
	}
	next := s.queue[0]
	s.queue = s.queue[1:]
	return next, nil
}
func (s *maintainedStore) EnqueueBackupMaintenanceContext(_ context.Context, _, kind string) error {
	s.queue = append(s.queue, &db.BackupMaintenance{ID: "maintenance-" + kind, BackupJobID: s.job.ID, Kind: kind})
	return nil
}
func (s *maintainedStore) RetryBackupMaintenanceContext(_ context.Context, _ db.Lease, code string) error {
	s.retryCode = code
	return nil
}
func (s *maintainedStore) RenewBackupMaintenanceContext(context.Context, db.Lease) (bool, error) {
	return true, nil
}
func (s *maintainedStore) CompleteBackupMaintenanceContext(context.Context, db.Lease) error {
	return nil
}
func (s *maintainedStore) GetBackupJobForOwnerContext(context.Context, string, string) (*db.BackupJob, error) {
	return s.job, nil
}

// liveBlocks returns the blocks that a visible snapshot references.
func (s *maintainedStore) liveBlocks() map[string]bool {
	live := map[string]bool{}
	for id, snapshot := range s.snapshots {
		if snapshot.State != "READY" && snapshot.State != "PARTIAL" {
			continue
		}
		for _, item := range s.items[id] {
			for _, blockID := range item.BlockIDs {
				live[blockID] = true
			}
		}
	}
	return live
}

// packBlocks counts the live and dead blocks of a pack.
func (s *maintainedStore) packBlocks(packID string) (live, dead int) {
	alive := s.liveBlocks()
	for blockID, id := range s.blockPack {
		if id == packID && alive[blockID] {
			live++
		} else if id == packID {
			dead++
		}
	}
	return live, dead
}

// dropDeadBlocks forgets the blocks of a pack that no visible snapshot needs.
func (s *maintainedStore) dropDeadBlocks(packID string) {
	alive := s.liveBlocks()
	for blockID, id := range s.blockPack {
		if id == packID && !alive[blockID] {
			delete(s.blocks, string(s.recorded[blockID].Hash))
			delete(s.recorded, blockID)
			delete(s.blockPack, blockID)
		}
	}
}

func (s *maintainedStore) ExpireBackupSnapshotsContext(_ context.Context, _ string, keep int) error {
	visible := s.listVisibleSnapshots()
	// IDs count up, while quick runs can share a creation time.
	slices.SortFunc(visible, func(a, b *db.BackupSnapshot) int {
		return cmp.Or(cmp.Compare(len(b.ID), len(a.ID)), cmp.Compare(b.ID, a.ID))
	})
	for _, snapshot := range visible[min(keep, len(visible)):] {
		snapshot.State = "EXPIRED"
	}
	return nil
}
func (s *maintainedStore) ListBackupReclaimablePacksContext(context.Context, string, int) ([]db.BackupPack, error) {
	var packs []db.BackupPack
	for id, pack := range s.packs {
		if live, _ := s.packBlocks(id); live == 0 {
			packs = append(packs, pack)
		}
	}
	return packs, nil
}
func (s *maintainedStore) MarkBackupPackDeletedContext(_ context.Context, _, packID string) error {
	s.dropDeadBlocks(packID)
	delete(s.packs, packID)
	return nil
}
func (s *maintainedStore) FindBackupCompactionCandidateContext(context.Context, string) (*db.BackupPack, error) {
	for _, id := range slices.Sorted(maps.Keys(s.packs)) {
		if live, dead := s.packBlocks(id); live > 0 && dead > 0 {
			pack := s.packs[id]
			return &pack, nil
		}
	}
	return nil, nil
}
func (s *maintainedStore) ListBackupLiveBlocksContext(_ context.Context, _, packID string) ([]db.BackupLiveBlock, error) {
	var blocks []db.BackupLiveBlock
	for blockID := range s.liveBlocks() {
		if block := s.recorded[blockID]; s.blockPack[blockID] == packID {
			blocks = append(blocks, db.BackupLiveBlock{ID: blockID, Hash: block.Hash, Size: block.PlaintextSize, PackBlockID: block.PackBlockID})
		}
	}
	return blocks, nil
}
func (s *maintainedStore) ReplaceBackupPackLocatorsContext(_ context.Context, _, oldPackID, remotePath string, hash []byte, size int64, blocks []db.BackupPackBlock, blockIDs []string) (string, error) {
	s.nextSeq++
	packID := fmt.Sprintf("pack-%d", s.nextSeq)
	s.packs[packID] = db.BackupPack{ID: packID, RemotePath: remotePath, SHA256: slices.Clone(hash), SizeBytes: size, State: "READY"}
	for i, blockID := range blockIDs {
		// Like the SQL store, this moves the block and nothing else.
		block, found := s.recorded[blockID]
		if !found || s.blockPack[blockID] != oldPackID || !bytes.Equal(block.Hash, blocks[i].Hash) {
			return "", errors.New("backup block changed during compaction")
		}
		block.PayloadOffset, block.PayloadLength = blocks[i].PayloadOffset, blocks[i].PayloadLength
		s.recorded[blockID], s.blockPack[blockID] = block, packID
	}
	s.dropDeadBlocks(oldPackID)
	return packID, nil
}

func (s *maintainedStore) DeleteUnusedBackupDataKeysContext(context.Context, string) error {
	used := map[string]bool{}
	for _, block := range s.recorded {
		used[block.DataKeyID] = true
	}
	maps.DeleteFunc(s.dataKeys, func(id string, _ []byte) bool { return !used[id] })
	return nil
}

func (s *maintainedStore) SnapshotBackupVerifyTargetsContext(context.Context, db.Lease, string) error {
	for _, id := range slices.Sorted(maps.Keys(s.packs)) {
		pack := s.packs[id]
		s.targets = append(s.targets, db.BackupVerifyTarget{ID: "check-" + id, PackID: sql.NullString{String: id, Valid: true}, RemotePath: pack.RemotePath, SHA256: pack.SHA256, SizeBytes: pack.SizeBytes, ClaimEpoch: 1})
	}
	return nil
}
func (s *maintainedStore) ClaimNextBackupVerifyTargetContext(context.Context, string, string) (*db.BackupVerifyTarget, error) {
	if len(s.targets) == 0 {
		return nil, nil
	}
	target := s.targets[0]
	s.targets = s.targets[1:]
	return &target, nil
}
func (s *maintainedStore) ReleaseBackupVerifyTargetClaimContext(context.Context, db.Lease) error {
	return nil
}
func (s *maintainedStore) IsBackupMaintenanceCancellingContext(context.Context, string) (bool, error) {
	return false, nil
}
func (s *maintainedStore) CompleteBackupVerifyTargetContext(_ context.Context, _ db.Lease, exists bool, want, got int64) (string, error) {
	switch {
	case !exists:
		return "MISSING", nil
	case want != got:
		return "DAMAGED", nil
	}
	return "COMPLETED", nil
}
func (s *maintainedStore) MarkBackupVerifyTargetReadContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *maintainedStore) MarkBackupVerifyTargetDamagedContext(context.Context, db.Lease) error {
	return nil
}
func (s *maintainedStore) AdvanceBackupVerifyCursorContext(context.Context, db.Lease, string) error {
	return nil
}
func (s *maintainedStore) AddBackupVerifyProcessedBytesContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *maintainedStore) CompleteBackupVerifyContext(context.Context, db.Lease) (bool, error) {
	return true, nil
}

func (s *maintainedStore) ListBackupPacksForDeletionContext(context.Context, string, int) ([]db.BackupPack, error) {
	return slices.Collect(maps.Values(s.packs)), nil
}
func (s *maintainedStore) HasBackupPacksContext(context.Context, string) (bool, error) {
	return len(s.packs) > 0, nil
}
func (s *maintainedStore) DeleteBackupJobAfterRepositoryCleanupContext(context.Context, string) (bool, error) {
	s.jobDeleted = len(s.packs) == 0
	return s.jobDeleted, nil
}

// maintain queues one maintenance task and works until the queue is empty. No
// worker involved has ever seen the passphrase or a data key.
func (b *encryptedBackup) maintain(task db.BackupMaintenance) *maintainedStore {
	b.t.Helper()
	task.ID, task.BackupJobID = "maintenance", b.job.ID
	store := &maintainedStore{inMemoryBoxBackupStore: b.store, queue: []*db.BackupMaintenance{&task}}
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		b.t.Fatal(err)
	}
	coord := mustNewTestCoordinator(b.t, Config{Store: store, PackReaders: readers, ProviderFactory: targetOnly(b.target)})
	for len(store.queue) > 0 && store.retryCode == "" {
		if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
			b.t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
		}
	}
	return store
}

func (b *encryptedBackup) mustMaintain(task db.BackupMaintenance) *maintainedStore {
	b.t.Helper()
	store := b.maintain(task)
	if store.retryCode != "" {
		b.t.Fatalf("maintenance stopped with %q", store.retryCode)
	}
	return store
}

func (b *encryptedBackup) removeFile(path string) {
	b.job.SelectedPaths = slices.DeleteFunc(b.job.SelectedPaths, func(selected string) bool { return selected == path })
}

// mergePacks moves every block into one pack, whichever run wrote it.
func (b *encryptedBackup) mergePacks() {
	b.t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		b.t.Fatal(err)
	}
	ids := slices.Sorted(maps.Keys(b.store.recorded))
	var stored []backuprepo.StoredBlock
	for _, id := range ids {
		block := b.store.recorded[id]
		data := b.target.files[b.store.packs[b.store.blockPack[id]].RemotePath]
		stored = append(stored, backuprepo.StoredBlock{
			BlockRef: backuprepo.BlockRef{ID: backuprepo.BlockID(block.PackBlockID)},
			Payload:  data[block.PayloadOffset : block.PayloadOffset+int64(block.PayloadLength)],
		})
	}
	var encoded bytes.Buffer
	pack, err := format.EncodePack(&encoded, stored)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, old := range b.store.packs {
		delete(b.target.files, old.RemotePath)
	}
	clear(b.store.packs)
	b.store.packs["merged"] = storePack(&b.target.minimalBackupTarget, "merged", encoded.Bytes())
	next := 0
	if _, err := format.ValidatePack(&encoded, pack.ID, func(offset int64, _ backuprepo.StoredBlock) error {
		block := b.store.recorded[ids[next]]
		block.PayloadOffset = offset
		b.store.recorded[ids[next]], b.store.blockPack[ids[next]] = block, "merged"
		next++
		return nil
	}); err != nil {
		b.t.Fatal(err)
	}
}

func TestCompactionKeepsEncryptedBlocksReadable(t *testing.T) {
	b := newEncryptedBackup(t)
	b.job.RetentionCount = 1
	b.addFile("/keep.txt", []byte("still needed"))
	b.addFile("/drop.txt", []byte("no longer needed"))
	b.addFile("/large.bin", bytes.Repeat([]byte("large"), backuprepo.BlockSize/5+100))
	b.mustRun()
	before := b.packPaths()
	b.removeFile("/drop.txt")
	b.mustRun()

	b.mustMaintain(db.BackupMaintenance{Kind: "RETENTION"})

	after := b.packPaths()
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("packs = %v, want one replacement for %v", after, before)
	}
	if live := len(b.store.recorded); live != 3 {
		t.Errorf("catalog holds %d blocks, want the 3 live ones", live)
	}
	if shrunk := len(b.target.files[after[0]]); shrunk != 16+20+3*(16+4+28)+len("still needed")+len(b.source.contents["/large.bin"]) {
		t.Errorf("replacement pack has %d bytes, want only the live blocks", shrunk)
	}
	b.assertReadable()
}

func TestCompactionKeepsTheKeyOfEveryRunInAPack(t *testing.T) {
	b := newEncryptedBackup(t)
	b.job.RetentionCount = 1
	b.addFile("/first.txt", []byte("from the first run"))
	b.mustRun()
	b.addFile("/drop.txt", []byte("no longer needed"))
	b.addFile("/second.txt", []byte("from the second run"))
	b.mustRun()
	b.mergePacks()
	b.removeFile("/drop.txt")
	b.mustRun()

	b.mustMaintain(db.BackupMaintenance{Kind: "RETENTION"})

	if packs := b.packPaths(); len(packs) != 1 || len(b.store.recorded) != 2 {
		t.Fatalf("packs = %v with %d blocks, want one pack with the 2 live blocks", packs, len(b.store.recorded))
	}
	used := map[string]bool{}
	for _, block := range b.store.recorded {
		used[block.DataKeyID] = true
	}
	if len(used) != 2 {
		t.Errorf("live blocks use %d data keys, want one per run", len(used))
	}
	b.assertReadable()
}

func TestMaintenanceRemovesOnlyUnusedDataKeys(t *testing.T) {
	b := newEncryptedBackup(t)
	b.job.RetentionCount = 1
	keyOf := func(content string) string {
		t.Helper()
		hash := sha256.Sum256([]byte(content))
		for _, block := range b.store.recorded {
			if bytes.Equal(block.Hash, hash[:]) {
				return block.DataKeyID
			}
		}
		t.Fatalf("no block for %q", content)
		return ""
	}
	b.addFile("/keep.txt", []byte("still needed"))
	b.mustRun()
	b.addFile("/compacted.txt", []byte("shares a pack with a live block"))
	b.mustRun()
	b.mergePacks()
	b.addFile("/expired.txt", []byte("alone in its pack"))
	b.mustRun()
	kept := keyOf("still needed")
	// This run stores its key and then fails to upload, so no block uses the key.
	b.addFile("/interrupted.txt", []byte("never uploaded"))
	b.target.onUpload = func(string, []byte) ([]byte, error) { return nil, errors.New("connection lost") }
	if run := b.run(); run.State != "FAILED" {
		t.Fatalf("interrupted run = %q, want FAILED", run.State)
	}
	b.target.onUpload = nil
	for _, path := range []string{"/compacted.txt", "/expired.txt", "/interrupted.txt"} {
		b.removeFile(path)
	}
	b.mustRun()
	if len(b.store.dataKeys) != 4 {
		t.Fatalf("data keys before maintenance = %d, want 4", len(b.store.dataKeys))
	}

	b.mustMaintain(db.BackupMaintenance{Kind: "RETENTION"})

	if ids := slices.Collect(maps.Keys(b.store.dataKeys)); len(ids) != 1 || ids[0] != kept {
		t.Errorf("data keys after maintenance = %v, want only %s", ids, kept)
	}
	if visible := b.store.listVisibleSnapshots(); len(visible) != 1 || len(b.packPaths()) != 1 {
		t.Errorf("%d snapshots and packs %v remain, want one of each", len(visible), b.packPaths())
	}
	b.assertReadable()
}

func newRepositoryCheckTask(mode string, budget int64) db.BackupMaintenance {
	return db.BackupMaintenance{Kind: "VERIFY", VerifyMode: sql.NullString{String: mode, Valid: true}, ByteBudget: sql.NullInt64{Int64: budget, Valid: budget > 0}}
}

func TestEncryptedRepositoryCheckDetectsDamageWithoutThePassphrase(t *testing.T) {
	const lengthField = 16 + 16
	for _, test := range []struct {
		name   string
		damage func(files map[string][]byte, path string)
		// Only checks that read packs notice a change that keeps the size.
		sameSize bool
	}{
		{name: "missing pack", damage: func(files map[string][]byte, path string) { delete(files, path) }},
		{name: "truncated pack", damage: func(files map[string][]byte, path string) { files[path] = files[path][:50] }},
		{name: "changed ciphertext", sameSize: true, damage: func(files map[string][]byte, path string) { files[path][40] ^= 1 }},
		{name: "changed block ID", sameSize: true, damage: func(files map[string][]byte, path string) { files[path][16] ^= 1 }},
		{name: "block length past the end", sameSize: true, damage: func(files map[string][]byte, path string) { files[path][lengthField+2] ^= 1 }},
		{name: "changed footer", sameSize: true, damage: func(files map[string][]byte, path string) { files[path][len(files[path])-20] ^= 1 }},
		{name: "replaced by a v1 pack", damage: func(files map[string][]byte, path string) { files[path] = v1PackBytes("note") }},
	} {
		for mode, budget := range map[string]int64{db.BackupVerifyMetadata: 0, db.BackupVerifyBudgeted: 1 << 20, db.BackupVerifyFull: 0} {
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				b := newEncryptedBackup(t)
				b.addFile("/note.txt", []byte("note"))
				b.mustRun()
				damaged := b.packPaths()[0]
				b.addFile("/other.txt", []byte("other"))
				b.mustRun()
				b.store.checkedPack = nil

				b.mustMaintain(newRepositoryCheckTask(mode, budget))
				if len(b.store.damagedPacks) != 0 {
					t.Fatalf("damaged packs in an intact repository = %v", b.store.damagedPacks)
				}
				if want := map[bool]int{true: 0, false: 2}[mode == db.BackupVerifyMetadata]; len(b.store.checkedPack) != want {
					t.Errorf("packs read = %v, want %d", b.store.checkedPack, want)
				}

				test.damage(b.target.files, damaged)
				b.mustMaintain(newRepositoryCheckTask(mode, budget))

				if test.sameSize && mode == db.BackupVerifyMetadata {
					return
				}
				if len(b.store.damagedPacks) != 1 || b.store.packs[b.store.damagedPacks[0]].RemotePath != damaged {
					t.Errorf("damaged packs = %v, want only the one at %s", b.store.damagedPacks, damaged)
				}
			})
		}
	}
}

// An interrupted download says nothing about the stored pack.
func TestInterruptedRepositoryCheckMarksNoEncryptedPackAsDamaged(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.mustRun()
	path := b.packPaths()[0]
	b.target.onDownload = func(data []byte) []byte { return data[:len(data)-1] }

	store := b.maintain(newRepositoryCheckTask(db.BackupVerifyFull, 0))

	if store.retryCode == "" || len(b.store.damagedPacks) != 0 {
		t.Errorf("check of %s = (%q, damaged %v), want a retry without damage", path, store.retryCode, b.store.damagedPacks)
	}
}

func TestDeletingAnEncryptedRepositoryNeedsNoPassphrase(t *testing.T) {
	b := newEncryptedBackup(t)
	b.addFile("/note.txt", []byte("note"))
	b.mustRun()
	b.addFile("/other.txt", []byte("other"))
	b.mustRun()

	store := b.mustMaintain(db.BackupMaintenance{Kind: "DELETE_REPOSITORY"})

	if !store.jobDeleted || len(b.target.files) != 0 {
		t.Errorf("job deleted = %v, files left = %v; want everything removed", store.jobDeleted, slices.Collect(maps.Keys(b.target.files)))
	}
}
