package backup

import (
	"context"
	"errors"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

var (
	// ErrNotEncrypted reports a passphrase operation on an unencrypted backup.
	ErrNotEncrypted = errors.New("backup is not encrypted")
	// ErrPassphraseConflict reports that the private key was replaced, or the
	// backup's deletion started, while a passphrase was being changed.
	ErrPassphraseConflict = errors.New("backup changed during the passphrase change")
)

// PassphraseStore is the persistence of the passphrase operations.
// db.BackupAPIStore provides it.
type PassphraseStore interface {
	GetBackupKeysContext(ctx context.Context, jobID, userID string) (*db.BackupKeys, error)
	ReplaceBackupPrivateKeyContext(ctx context.Context, jobID, userID string, current, replacement backuprepo.ProtectedKey) (bool, error)
}

// TestPassphrase checks that passphrase opens the private key and every data
// key that the repository still has. It downloads no packs.
//
// TestPassphrase and ChangePassphrase return sql.ErrNoRows for an absent,
// foreign or deleting job. The caller clears the passphrases.
func TestPassphrase(ctx context.Context, store PassphraseStore, derivations *backuprepo.DerivationLimiter, jobID, userID string, passphrase []byte) error {
	keys, release, err := beginPassphraseOperation(ctx, store, derivations, jobID, userID)
	if err != nil {
		return err
	}
	private, err := keys.KeyPair.Unlock(keys.RepositoryID, passphrase)
	release()
	if err != nil {
		return err
	}
	defer private.Destroy()
	for id, wrapped := range keys.WrappedDataKeys {
		key, err := private.UnwrapDataKey(id, wrapped)
		if err != nil {
			return err
		}
		key.Destroy()
	}
	return nil
}

// ChangePassphrase protects the private key with replacement instead of
// current. The key pair stays the same, so packs, data keys, scheduled backups
// and running restores are not affected. Maintenance then replaces the catalog
// copies at the target. On every error the stored key is unchanged by this call.
func ChangePassphrase(ctx context.Context, store PassphraseStore, derivations *backuprepo.DerivationLimiter, jobID, userID string, current, replacement []byte) error {
	keys, release, err := beginPassphraseOperation(ctx, store, derivations, jobID, userID)
	if err != nil {
		return err
	}
	if keys.Imported {
		// The catalog copies at the target would keep the old passphrase.
		release()
		return ErrImported
	}
	changed, err := keys.KeyPair.ChangePassphrase(keys.RepositoryID, current, replacement)
	release()
	if err != nil {
		return err
	}
	replaced, err := store.ReplaceBackupPrivateKeyContext(ctx, jobID, userID, keys.KeyPair.Private, changed.Private)
	if err != nil {
		return err
	}
	if !replaced {
		return ErrPassphraseConflict
	}
	return nil
}

// beginPassphraseOperation loads the keys of an encrypted job and takes a slot
// for a key derivation.
func beginPassphraseOperation(ctx context.Context, store PassphraseStore, derivations *backuprepo.DerivationLimiter, jobID, userID string) (*db.BackupKeys, func(), error) {
	keys, err := store.GetBackupKeysContext(ctx, jobID, userID)
	if err != nil {
		return nil, nil, err
	}
	format, err := backuprepo.FormatForVersion(keys.FormatVersion)
	if err != nil {
		return nil, nil, err
	}
	if !format.Encrypted() {
		return nil, nil, ErrNotEncrypted
	}
	release, err := derivations.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	return keys, release, nil
}
