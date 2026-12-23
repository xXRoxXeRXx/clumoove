package restore

import (
	"context"
	"errors"
	"fmt"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
)

// ErrPassphraseRequired reports the start of an encrypted restore without a
// passphrase.
var ErrPassphraseRequired = errors.New("backup passphrase is required")

// StartStore is the persistence StartRun needs. db.RestoreAPIStore provides it.
type StartStore interface {
	GetRestorePreviewKeysContext(ctx context.Context, previewID, userID string) (*db.RestorePreviewKeys, error)
	ConsumeRestorePreviewContext(ctx context.Context, previewID, userID string, dataKeys db.RestoreDataKeys) (*db.RestoreJob, *db.RestoreRun, error)
}

// StartRun turns a ready preview into a queued restore run. For an encrypted
// backup it opens the data keys that the selection needs and stores them with
// the run, encrypted with encryptionKey, so that workers can continue it
// without the passphrase. Unencrypted backups ignore the passphrase.
//
// On every error the preview stays as it was, so the caller can try again:
// ErrPassphraseRequired, backuprepo.ErrWrongPassphrase and
// backuprepo.ErrInvalidKeyMaterial are about keys, all others come from the
// store. The caller clears passphrase. backuprepo.ErrDerivationsBusy means that
// derivations had no free slot.
func StartRun(ctx context.Context, store StartStore, derivations *backuprepo.DerivationLimiter, encryptionKey, previewID, userID string, passphrase []byte) (*db.RestoreJob, *db.RestoreRun, error) {
	keys, err := store.GetRestorePreviewKeysContext(ctx, previewID, userID)
	if err != nil {
		return nil, nil, err
	}
	format, err := backuprepo.FormatForVersion(keys.FormatVersion)
	if err != nil {
		return nil, nil, err
	}
	var dataKeys db.RestoreDataKeys
	if format.Encrypted() {
		if dataKeys, err = unwrapDataKeys(ctx, keys, derivations, encryptionKey, passphrase); err != nil {
			return nil, nil, err
		}
	}
	return store.ConsumeRestorePreviewContext(ctx, previewID, userID, dataKeys)
}

func unwrapDataKeys(ctx context.Context, keys *db.RestorePreviewKeys, derivations *backuprepo.DerivationLimiter, encryptionKey string, passphrase []byte) (db.RestoreDataKeys, error) {
	if len(passphrase) == 0 {
		return nil, ErrPassphraseRequired
	}
	release, err := derivations.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	private, err := keys.KeyPair.Unlock(keys.RepositoryID, passphrase)
	release()
	if err != nil {
		return nil, err
	}
	defer private.Destroy()
	dataKeys := make(db.RestoreDataKeys, len(keys.WrappedDataKeys))
	for id, wrapped := range keys.WrappedDataKeys {
		key, err := private.UnwrapDataKey(id, wrapped)
		if err != nil {
			return nil, err
		}
		raw := key.Bytes()
		key.Destroy()
		dataKeys[id], err = crypto.EncryptWithDomain(string(raw), encryptionKey, crypto.DomainRestoreDataKey)
		clear(raw)
		if err != nil {
			return nil, fmt.Errorf("encrypt restore data key: %w", err)
		}
	}
	return dataKeys, nil
}

// openDataKeys loads the temporary data keys of a run. The caller destroys them.
func (c *Coordinator) openDataKeys(ctx context.Context, runID, repositoryID string) (map[string]*backuprepo.DataKey, error) {
	stored, err := c.store.GetRestoreRunDataKeysContext(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load restore data keys: %w", err)
	}
	keys := make(map[string]*backuprepo.DataKey, len(stored))
	for id, encrypted := range stored {
		raw, err := crypto.DecryptBytesWithDomain(encrypted, c.encryptionKey, crypto.DomainRestoreDataKey)
		if err == nil {
			keys[id], err = backuprepo.LoadDataKey(repositoryID, id, raw)
			clear(raw)
		}
		if err != nil {
			destroyDataKeys(keys)
			return nil, fmt.Errorf("%w: open restore data key: %v", backuprepo.ErrDataKeyUnavailable, err)
		}
	}
	return keys, nil
}

func destroyDataKeys(keys map[string]*backuprepo.DataKey) {
	for _, key := range keys {
		key.Destroy()
	}
}
