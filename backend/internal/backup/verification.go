package backup

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/restore"
)

// errVerifyMoreWork reports that a repository check reached the limits of one
// claim. A later claim continues it.
var errVerifyMoreWork = errors.New("repository check has more bounded work")

// repositoryCheckStore is the persistence of a repository check.
type repositoryCheckStore interface {
	SnapshotBackupVerifyTargetsContext(ctx context.Context, lease db.Lease, backupJobID string) error
	ClaimNextBackupVerifyTargetContext(ctx context.Context, maintenanceID, workerID string) (*db.BackupVerifyTarget, error)
	ReleaseBackupVerifyTargetClaimContext(ctx context.Context, lease db.Lease) error
	CompleteBackupVerifyTargetContext(ctx context.Context, lease db.Lease, exists bool, expectedSize, actualSize int64) (string, error)
	MarkBackupVerifyTargetReadContext(ctx context.Context, lease db.Lease, bytes int64) error
	MarkBackupVerifyTargetDamagedContext(ctx context.Context, lease db.Lease) error
	AdvanceBackupVerifyCursorContext(ctx context.Context, lease db.Lease, targetID string) error
	AddBackupVerifyProcessedBytesContext(ctx context.Context, lease db.Lease, bytes int64) error
	CompleteBackupVerifyContext(ctx context.Context, lease db.Lease) (bool, error)
	IsBackupMaintenanceCancellingContext(ctx context.Context, maintenanceID string) (bool, error)
	MarkBackupPacksCheckedContext(ctx context.Context, jobID string, packIDs []string) error
	MarkBackupPackDamagedContext(ctx context.Context, jobID, packID string) error
}

// repositoryCheck compares the packs at the target with the catalog. The caller
// holds the maintenance claim and the repository lock, and ctx ends with the
// claim.
type repositoryCheck struct {
	store           repositoryCheckStore
	packReaderSlots *restore.PackReaderLimiter
	workerID        string
}

// run works through the check's targets. It returns nil when the check is
// finished or being cancelled, and errVerifyMoreWork when work remains.
func (c repositoryCheck) run(ctx context.Context, maintenance *db.BackupMaintenance, jobID string, format backuprepo.Format, target packVerifierTarget) error {
	if maintenance.VerifyMode.String != db.BackupVerifyMetadata && maintenance.VerifyMode.String != db.BackupVerifyFull && maintenance.VerifyMode.String != db.BackupVerifyBudgeted {
		return errors.New("invalid repository check mode")
	}
	if err := c.store.SnapshotBackupVerifyTargetsContext(ctx, maintenance.Lease(), jobID); err != nil {
		return err
	}
	const maxVerifyClaimBytes int64 = 512 << 20
	deadline := time.Now().Add(10 * time.Minute)
	claimRead := int64(0)
	totalRead := maintenance.ProcessedBytes
	for {
		verifyTarget, err := c.store.ClaimNextBackupVerifyTargetContext(ctx, maintenance.ID, c.workerID)
		if err != nil {
			return err
		}
		if verifyTarget == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
			return errVerifyMoreWork
		}
		cancelling, err := c.store.IsBackupMaintenanceCancellingContext(ctx, maintenance.ID)
		if err != nil {
			return err
		}
		if cancelling {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
			return nil
		}
		exists, size, err := target.FileExists(ctx, "files", verifyTarget.RemotePath)
		if err != nil {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
			return err
		}
		state := "COMPLETED"
		if !exists || size != verifyTarget.SizeBytes {
			state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), exists, verifyTarget.SizeBytes, size)
			if err != nil {
				return err
			}
		} else if maintenance.VerifyMode.String == db.BackupVerifyFull || (maintenance.VerifyMode.String == db.BackupVerifyBudgeted && totalRead < maintenance.ByteBudget.Int64) {
			if claimRead > 0 && claimRead+verifyTarget.SizeBytes > maxVerifyClaimBytes {
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
				return errVerifyMoreWork
			}
			if err := c.packReaderSlots.Acquire(ctx); err != nil {
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
				return err
			}
			reader, err := target.StreamDownload(ctx, "files", verifyTarget.RemotePath)
			if err != nil {
				c.packReaderSlots.Release()
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
				// A provider/network failure is retryable maintenance work, not
				// evidence that an immutable repository pack is damaged.
				return err
			}
			var expected [sha256.Size]byte
			if len(verifyTarget.SHA256) != sha256.Size {
				_ = reader.Close()
				c.packReaderSlots.Release()
				return errors.New("invalid backup verify pack hash")
			}
			copy(expected[:], verifyTarget.SHA256)
			download := &packDownload{source: reader, hash: sha256.New()}
			validationErr := func() error {
				defer reader.Close()
				_, err := format.ValidatePack(download, expected, nil)
				return err
			}()
			c.packReaderSlots.Release()
			if validationErr != nil {
				// A changed length inside an encrypted pack also ends in EOF. The
				// checksum of a complete download tells it from a lost connection.
				changed := format.Encrypted() && download.size == verifyTarget.SizeBytes && !bytes.Equal(download.hash.Sum(nil), expected[:])
				if !changed && isRetryableVerifyReadError(validationErr) {
					_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
					return validationErr
				}
				state = "DAMAGED"
				if err := c.store.MarkBackupVerifyTargetDamagedContext(ctx, verifyTarget.Lease()); err != nil {
					return err
				}
			} else {
				claimRead += verifyTarget.SizeBytes
				totalRead += verifyTarget.SizeBytes
				if err := c.store.AddBackupVerifyProcessedBytesContext(ctx, maintenance.Lease(), verifyTarget.SizeBytes); err != nil {
					return err
				}
				if err := c.store.MarkBackupVerifyTargetReadContext(ctx, verifyTarget.Lease(), verifyTarget.SizeBytes); err != nil {
					return err
				}
				if verifyTarget.PackID.Valid {
					if err := c.store.MarkBackupPacksCheckedContext(ctx, jobID, []string{verifyTarget.PackID.String}); err != nil {
						return err
					}
				}
				state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), true, verifyTarget.SizeBytes, size)
				if err != nil {
					return err
				}
			}
		} else {
			state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), true, verifyTarget.SizeBytes, size)
			if err != nil {
				return err
			}
		}
		if state != "COMPLETED" && verifyTarget.PackID.Valid {
			if err := c.store.MarkBackupPackDamagedContext(ctx, jobID, verifyTarget.PackID.String); err != nil {
				return err
			}
		}
		if err := c.store.AdvanceBackupVerifyCursorContext(ctx, maintenance.Lease(), verifyTarget.ID); err != nil {
			return err
		}
	}
	completed, err := c.store.CompleteBackupVerifyContext(ctx, maintenance.Lease())
	if err == nil && !completed {
		return errVerifyMoreWork
	}
	return err
}

// packDownload records the size and checksum of what was read from a pack.
type packDownload struct {
	source io.Reader
	hash   hash.Hash
	size   int64
}

func (d *packDownload) Read(p []byte) (int, error) {
	n, err := d.source.Read(p)
	_, _ = d.hash.Write(p[:n])
	d.size += int64(n)
	return n, err
}

func isRetryableVerifyReadError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr)
}

// snapshotSampleStore is the persistence of the check before a snapshot is
// published.
type snapshotSampleStore interface {
	ListBackupSnapshotPacksContext(ctx context.Context, jobID, snapshotID string) ([]db.BackupPack, error)
	MarkBackupPacksCheckedContext(ctx context.Context, jobID string, packIDs []string) error
	MarkBackupPackDamagedContext(ctx context.Context, jobID, packID string) error
}

// snapshotSampleCheck reads some packs of a new snapshot back from the target.
type snapshotSampleCheck struct {
	store snapshotSampleStore
	// onDamage is called after a pack was recorded as damaged.
	onDamage func()
}

// run checks a cryptographically selected subset of packs
// before publication. Each selected pack is fully parsed, which validates its
// framing, pack ID, and every block without requiring range-read support.
func (c snapshotSampleCheck) run(ctx context.Context, jobID, snapshotID string, format backuprepo.Format, target packVerifierTarget) error {
	packs, err := c.store.ListBackupSnapshotPacksContext(ctx, jobID, snapshotID)
	if err != nil {
		return err
	}
	const sampleBudget int64 = 64 * 1024 * 1024
	if len(packs) == 0 {
		return nil
	}
	start, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(len(packs))))
	if err != nil {
		return fmt.Errorf("choose backup verification sample: %w", err)
	}
	remaining := sampleBudget
	checked := make([]string, 0, len(packs))
	for step := 0; step < len(packs); step++ {
		pack := packs[(int(start.Int64())+step)%len(packs)]
		if pack.SizeBytes > remaining {
			continue
		}
		if len(pack.SHA256) != sha256.Size || pack.State != "READY" {
			c.markPackDamaged(jobID, pack.ID)
			return errors.New("backup pack catalog is invalid")
		}
		exists, size, err := target.FileExists(ctx, "files", pack.RemotePath)
		if err != nil || !exists || size != pack.SizeBytes {
			c.markPackDamaged(jobID, pack.ID)
			return errors.New("backup pack size verification failed")
		}
		reader, err := target.StreamDownload(ctx, "files", pack.RemotePath)
		if err != nil {
			c.markPackDamaged(jobID, pack.ID)
			return err
		}
		var expected [sha256.Size]byte
		copy(expected[:], pack.SHA256)
		_, validateErr := format.ValidatePack(reader, expected, nil)
		closeErr := reader.Close()
		if validateErr != nil || closeErr != nil {
			c.markPackDamaged(jobID, pack.ID)
			if validateErr != nil {
				return validateErr
			}
			return closeErr
		}
		checked = append(checked, pack.ID)
		remaining -= pack.SizeBytes
		if remaining == 0 {
			break
		}
	}
	return c.store.MarkBackupPacksCheckedContext(ctx, jobID, checked)
}

// markPackDamaged records the damage even if the run was cancelled meanwhile.
func (c snapshotSampleCheck) markPackDamaged(jobID, packID string) {
	if err := c.store.MarkBackupPackDamagedContext(context.Background(), jobID, packID); err == nil {
		c.onDamage()
	}
}
