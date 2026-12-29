package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

// The workflows in this file delete from a repository. The caller holds the
// maintenance claim and the repository lock, and ctx ends with the claim.

// dataKeyStore is the persistence of removing data keys.
type dataKeyStore interface {
	DeleteUnusedBackupDataKeysContext(ctx context.Context, jobID string) error
}

// deleteUnusedDataKeys removes wrapped data keys that no block and no active
// restore needs. The caller must hold the repository lock: a running backup
// stores its key before the first block that uses it.
func deleteUnusedDataKeys(ctx context.Context, store dataKeyStore, job *db.BackupJob, format backuprepo.Format) error {
	if !format.Encrypted() {
		return nil
	}
	return store.DeleteUnusedBackupDataKeysContext(ctx, job.ID)
}

// packReclaimStore is the persistence of deleting packs that nothing needs.
type packReclaimStore interface {
	ListBackupReclaimablePacksContext(ctx context.Context, jobID string, limit int) ([]db.BackupPack, error)
	MarkBackupPackDeletePendingContext(ctx context.Context, lease db.Lease, jobID, packID string) (bool, error)
	MarkBackupPackDeletedContext(ctx context.Context, jobID, packID string) error
}

type packReclaimer struct{ store packReclaimStore }

// run deletes packs that no visible snapshot, active restore or active
// check needs. It reports whether there may be more of them. Each pack is
// reserved in the catalog first: backups no longer reuse its blocks then, and a
// later task finishes a deletion that was interrupted.
func (c packReclaimer) run(ctx context.Context, lease db.Lease, job *db.BackupJob, target packDeleterTarget) (bool, error) {
	const limit = 1000
	packs, err := c.store.ListBackupReclaimablePacksContext(ctx, job.ID, limit)
	if err != nil {
		return false, err
	}
	for _, pack := range packs {
		reserved, err := c.store.MarkBackupPackDeletePendingContext(ctx, lease, job.ID, pack.ID)
		if err != nil {
			return false, err
		}
		if !reserved {
			continue
		}
		if err := deleteRemotePack(ctx, target, pack); err != nil {
			return false, err
		}
		if err := c.store.MarkBackupPackDeletedContext(ctx, job.ID, pack.ID); err != nil {
			return false, err
		}
	}
	return len(packs) == limit, nil
}

func deleteRemotePack(ctx context.Context, target packDeleterTarget, pack db.BackupPack) error {
	exists, _, err := target.FileExists(ctx, "files", pack.RemotePath)
	if err != nil {
		return err
	}
	if exists {
		return target.DeleteFile(ctx, "files", pack.RemotePath)
	}
	return nil
}

// retentionStore is the persistence of applying the retention of a job.
type retentionStore interface {
	catalogCopyStore
	packReclaimStore
	dataKeyStore
	ExpireBackupSnapshotsContext(ctx context.Context, jobID string, keep int) error
	FindBackupCompactionCandidateContext(ctx context.Context, jobID string) (*db.BackupPack, error)
	EnqueueBackupMaintenanceContext(ctx context.Context, jobID, kind string) error
}

// retention expires old snapshots and deletes what only they needed.
type retention struct{ store retentionStore }

func (c retention) run(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	if err := c.apply(ctx, lease, job, format, target); err != nil {
		return err
	}
	return deleteUnusedDataKeys(ctx, c.store, job, format)
}

func (c retention) apply(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	if err := c.store.ExpireBackupSnapshotsContext(ctx, job.ID, job.RetentionCount); err != nil {
		return err
	}
	if err := (catalogCopier{store: c.store}).run(ctx, job, format, target); err != nil {
		return err
	}
	more, err := packReclaimer{store: c.store}.run(ctx, lease, job, target)
	if err != nil {
		return err
	}
	if more {
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "RETENTION")
	}
	candidate, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
	if err != nil {
		return err
	}
	if candidate != nil {
		// This maintenance claim holds the job advisory lock. The queued claim
		// runs only after this lock is released, so it cannot overlap retention.
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
	}
	return nil
}

// compactionStore is the persistence of compacting packs.
type compactionStore interface {
	catalogCopyStore
	packReclaimStore
	dataKeyStore
	FindBackupCompactionCandidateContext(ctx context.Context, jobID string) (*db.BackupPack, error)
	ListBackupLiveBlocksContext(ctx context.Context, jobID, packID string) ([]db.BackupLiveBlock, error)
	ReplaceBackupPackLocatorsContext(ctx context.Context, jobID, oldPackID, remotePath string, packHash []byte, packSize int64, blocks []db.BackupPackBlock, blockIDs []string) (string, error)
	EnqueueBackupMaintenanceContext(ctx context.Context, jobID, kind string) error
}

// compaction rewrites packs that also hold blocks that nothing needs.
type compaction struct {
	store compactionStore
	// packWriterSlots is shared with backup runs: both hold a pack in memory.
	packWriterSlots chan struct{}
}

func (c compaction) run(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	if err := c.compactOnePack(ctx, lease, job, format, target); err != nil {
		return err
	}
	return deleteUnusedDataKeys(ctx, c.store, job, format)
}

// packBlockRef returns the identity a pack of this format reports for a
// catalogued block: the random ID if encrypted, otherwise the content hash.
func packBlockRef(format backuprepo.Format, block db.BackupLiveBlock) (backuprepo.BlockRef, error) {
	var ref backuprepo.BlockRef
	identity, stored := ref.Hash[:], block.Hash
	if format.Encrypted() {
		identity, stored = ref.ID[:], block.PackBlockID
	}
	if copy(identity, stored) != len(identity) || len(stored) != len(identity) {
		return backuprepo.BlockRef{}, errors.New("backup live block identity is invalid")
	}
	return ref, nil
}

// compactOnePack rewrites a pack without its dead blocks. Encrypted blocks are
// copied as they are, so no key is needed, and the catalog keeps their ID and
// data key reference.
func (c compaction) compactOnePack(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	pack, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
	if err != nil || pack == nil {
		return err
	}
	liveBlocks, err := c.store.ListBackupLiveBlocksContext(ctx, job.ID, pack.ID)
	if err != nil {
		return err
	}
	live := make(map[backuprepo.BlockRef]db.BackupLiveBlock, len(liveBlocks))
	for _, block := range liveBlocks {
		ref, err := packBlockRef(format, block)
		if err != nil {
			return err
		}
		live[ref] = block
	}
	select {
	case c.packWriterSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.packWriterSlots }()
	reader, err := target.StreamDownload(ctx, "files", pack.RemotePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	var expected [sha256.Size]byte
	if len(pack.SHA256) != sha256.Size {
		return errors.New("invalid compacted pack hash")
	}
	copy(expected[:], pack.SHA256)
	entries := make([]backuprepo.StoredBlock, 0, len(liveBlocks))
	blockIDs := make([]string, 0, len(liveBlocks))
	_, err = format.ValidatePack(reader, expected, func(_ int64, entry backuprepo.StoredBlock) error {
		if block, ok := live[entry.BlockRef]; ok {
			if format.PayloadLength(block.Size) != len(entry.Payload) {
				return errors.New("backup live block size mismatch")
			}
			entries = append(entries, entry)
			blockIDs = append(blockIDs, block.ID)
		}
		return nil
	})
	if err != nil || len(entries) != len(liveBlocks) {
		return errors.New("backup compaction source pack validation failed")
	}
	var encoded bytes.Buffer
	replacement, err := format.EncodePack(&encoded, entries)
	if err != nil {
		return err
	}
	remotePath, err := repositoryPath(job.RepositoryRoot, "packs", hex.EncodeToString(replacement.ID[:])+".pack")
	if err != nil {
		return err
	}
	if err := target.CreateParentDirectories(ctx, "files", remotePath); err != nil {
		return err
	}
	if err := target.StreamUpload(ctx, "files", remotePath, bytes.NewReader(encoded.Bytes()), replacement.Size); err != nil {
		return err
	}
	exists, size, err := target.FileExists(ctx, "files", remotePath)
	if err != nil || !exists || size != replacement.Size {
		return errors.New("replacement backup pack size confirmation failed")
	}
	verified, err := target.StreamDownload(ctx, "files", remotePath)
	if err != nil {
		return err
	}
	_, validationErr := format.ValidatePack(verified, replacement.ID, nil)
	closeErr := verified.Close()
	if validationErr != nil {
		return validationErr
	}
	if closeErr != nil {
		return closeErr
	}
	locators := make([]db.BackupPackBlock, 0, len(entries))
	entryIndex := 0
	_, err = format.ValidatePack(bytes.NewReader(encoded.Bytes()), replacement.ID, func(offset int64, entry backuprepo.StoredBlock) error {
		if entryIndex >= len(entries) || entry.BlockRef != entries[entryIndex].BlockRef || !bytes.Equal(entry.Payload, entries[entryIndex].Payload) {
			return errors.New("replacement backup pack catalog mismatch")
		}
		block := live[entry.BlockRef]
		locators = append(locators, db.BackupPackBlock{Hash: block.Hash, PlaintextSize: block.Size, PayloadOffset: offset, PayloadLength: len(entry.Payload)})
		entryIndex++
		return nil
	})
	if err != nil || entryIndex != len(entries) {
		return errors.New("replacement backup pack validation failed")
	}
	if _, err := c.store.ReplaceBackupPackLocatorsContext(ctx, job.ID, pack.ID, remotePath, replacement.ID[:], replacement.Size, locators, blockIDs); err != nil {
		return err
	}
	if format.Encrypted() {
		// The old packs are deleted only after a catalog copy that no longer needs
		// them. One copy for all of them is enough, so they wait for the last.
		next, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
		if err != nil {
			return err
		}
		if next != nil {
			return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
		}
		if err := (catalogCopier{store: c.store}).run(ctx, job, format, target); err != nil {
			return err
		}
	}
	// An active restore or check may still read the old pack. It then stays
	// DELETE_PENDING, and the store queues RETENTION once nothing protects it.
	if _, err := (packReclaimer{store: c.store}).run(ctx, lease, job, target); err != nil {
		return err
	}
	if next, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID); err != nil {
		return err
	} else if next != nil {
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
	}
	return nil
}

// repositoryRemovalStore is the persistence of deleting a repository.
type repositoryRemovalStore interface {
	importRemovalStore
	HasBackupPacksContext(ctx context.Context, jobID string) (bool, error)
}

type repositoryRemoval struct{ store repositoryRemovalStore }

// run deletes a repository from its target, and then its job.
func (c repositoryRemoval) run(ctx context.Context, maintenance *db.BackupMaintenance, job *db.BackupJob, target catalogDeleterTarget) error {
	packs, err := c.store.ListBackupPacksForDeletionContext(ctx, job.ID, 1000)
	if err != nil {
		return err
	}
	for _, pack := range packs {
		if err := deleteRemotePack(ctx, target, pack); err != nil {
			return err
		}
		if err := c.store.MarkBackupPackDeletedContext(ctx, job.ID, pack.ID); err != nil {
			return err
		}
	}
	if len(packs) == 1000 {
		// The claim's object budget is complete. A subsequent request resumes
		// from catalog state instead of relying on a remote directory listing.
		return c.store.RetryBackupMaintenanceContext(ctx, maintenance.Lease(), "")
	}
	// Packs that a restore from an import still reads are left. The rest of the
	// repository stays until they can go as well.
	if left, err := c.store.HasBackupPacksContext(ctx, job.ID); err != nil {
		return err
	} else if left {
		return c.store.RetryBackupMaintenanceContext(ctx, maintenance.Lease(), "")
	}
	formatPath, err := repositoryPath(job.RepositoryRoot, backuprepo.MarkerName)
	if err != nil {
		return err
	}
	exists, _, err := target.FileExists(ctx, "files", formatPath)
	if err != nil {
		return err
	}
	if exists {
		// The marker goes last, so that a repeated attempt still finds the copies.
		if err := deleteCatalogCopies(ctx, target, job.RepositoryRoot); err != nil {
			return err
		}
		if err := target.DeleteFile(ctx, "files", formatPath); err != nil {
			return err
		}
	}
	deleted, err := c.store.DeleteBackupJobAfterRepositoryCleanupContext(ctx, job.ID)
	if err != nil {
		return err
	}
	if !deleted {
		return errors.New("backup repository cleanup did not finalize")
	}
	return nil
}
