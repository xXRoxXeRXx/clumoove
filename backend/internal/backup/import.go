package backup

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"

	"github.com/google/uuid"
)

var (
	// ErrNoCatalogCopy reports a repository without a copy that can be imported.
	ErrNoCatalogCopy = errors.New("backup repository has no usable catalog copy")
	// ErrImported reports an operation that needs the installation that writes
	// the backup.
	ErrImported = errors.New("backup is imported")
)

const repositoryContainer = ".clumoove-backup"

// CatalogSource is the target of a backup, as far as an import reads it.
type CatalogSource = catalogReadTarget

// FoundRepository is a repository in a target directory.
type FoundRepository struct {
	ID string `json:"repository_id"`
	// Importable is false without a catalog copy, as for unencrypted backups.
	Importable bool       `json:"importable"`
	CopiedAt   *time.Time `json:"copied_at,omitempty"`
}

// FindRepositories lists the repositories in a target directory. It decrypts
// nothing and trusts nothing it finds.
func FindRepositories(ctx context.Context, target CatalogSource, targetDir string) ([]FoundRepository, error) {
	entries, err := target.GetDirectoryListing(ctx, "files", targetDir)
	if err != nil {
		return nil, err
	}
	container, err := repositoryPath(targetDir, repositoryContainer)
	if err != nil {
		return nil, err
	}
	repositories := []FoundRepository{}
	exists := false
	for _, entry := range entries {
		exists = exists || (entry.IsDir && path.Base(entry.Path) == repositoryContainer)
	}
	if !exists {
		return repositories, nil
	}
	if entries, err = target.GetDirectoryListing(ctx, "files", container); err != nil {
		return nil, err
	}
	const limit = 20
	for _, entry := range entries {
		id := path.Base(entry.Path)
		if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id || !entry.IsDir || len(repositories) == limit {
			continue
		}
		root := path.Join(container, id)
		copies, err := listCatalogCopies(ctx, target, root)
		if err != nil {
			return nil, err
		}
		found := FoundRepository{ID: id, Importable: len(copies) > 0}
		if found.Importable {
			files, err := target.GetDirectoryListing(ctx, "files", path.Join(root, backuprepo.CatalogDirectory))
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				if path.Base(file.Path) == path.Base(copies[0].path) && !file.LastModified.IsZero() {
					copiedAt := file.LastModified
					found.CopiedAt = &copiedAt
				}
			}
		}
		repositories = append(repositories, found)
	}
	return repositories, nil
}

// PrepareImport opens the private key of a repository with the passphrase and
// returns what an import needs to run without it: the key pair, still protected
// by the passphrase, and the keys of the catalog copies, encrypted with
// encryptionKey. The caller clears the passphrase.
func PrepareImport(ctx context.Context, target CatalogSource, derivations *backuprepo.DerivationLimiter, encryptionKey, targetDir, repositoryID string, passphrase []byte) (backuprepo.KeyPair, db.BackupImportCopies, error) {
	none := backuprepo.KeyPair{}
	root, err := repositoryPath(targetDir, repositoryContainer, repositoryID)
	if err != nil {
		return none, nil, err
	}
	copies, err := listCatalogCopies(ctx, target, root)
	if err != nil {
		return none, nil, err
	}
	var private *backuprepo.PrivateKey
	defer func() { private.Destroy() }()
	var keys backuprepo.KeyPair
	var usable db.BackupImportCopies
	unsupported := false
	// A failed upload can leave a cut-off copy on top of the usable ones.
	for _, candidate := range copies[:min(len(copies), 2*maxImportCopies)] {
		header, err := readCatalogCopyHeader(ctx, target, candidate.path)
		if errors.Is(err, backuprepo.ErrCatalogDamaged) || errors.Is(err, backuprepo.ErrUnsupportedFormat) {
			unsupported = unsupported || errors.Is(err, backuprepo.ErrUnsupportedFormat)
			continue
		}
		if err != nil {
			return none, nil, err
		}
		if header.RepositoryID != repositoryID || header.Sequence != candidate.sequence {
			continue
		}
		// Only the newest copy decides about the passphrase: an older one could
		// still accept one that was replaced.
		if private == nil {
			release, err := derivations.Acquire(ctx)
			if err != nil {
				return none, nil, err
			}
			private, err = header.Private.Unlock(repositoryID, passphrase)
			release()
			if err != nil {
				return none, nil, err
			}
			keys = backuprepo.KeyPair{PublicKey: private.PublicKey(), Private: header.Private}
		}
		key, err := private.UnwrapCatalogKey(header)
		if err != nil {
			continue
		}
		encrypted, err := crypto.EncryptWithDomain(string(key), encryptionKey, crypto.DomainBackupCatalogKey)
		clear(key)
		if err != nil {
			return none, nil, fmt.Errorf("encrypt catalog key: %w", err)
		}
		if usable = append(usable, db.BackupImportCopy{Sequence: candidate.sequence, KeyEncrypted: encrypted}); len(usable) == maxImportCopies {
			break
		}
	}
	if len(usable) == 0 {
		if unsupported {
			return none, nil, backuprepo.ErrUnsupportedFormat
		}
		return none, nil, ErrNoCatalogCopy
	}
	return keys, usable, nil
}
