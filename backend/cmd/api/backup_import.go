package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"backend/internal/backup"
	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/jobrules"
	"backend/internal/oauth"
	"backend/internal/storage"

	"github.com/google/uuid"
)

// backupImportTimeout ends requests to the target before the server's write
// timeout would cut off the answer.
const backupImportTimeout = 45 * time.Second

type findBackupRepositoriesRequest struct {
	TargetProfileID string `json:"target_profile_id"`
	TargetDir       string `json:"target_dir"`
}

type importBackupRequest struct {
	findBackupRepositoriesRequest
	RepositoryID string          `json:"repository_id"`
	Passphrase   passphraseInput `json:"passphrase"`
}

// backupImportSource is an opened connection to the target of a backup.
type backupImportSource struct {
	connection *ownedProfileConnection
	backup.CatalogSource
	ctx       context.Context
	targetDir string
}

func (s *backupImportSource) Close() { s.connection.Close() }

// openBackupImportSource validates the location of a repository and connects to
// it, or answers the request. The caller closes the result.
func (api *backupAPI) openBackupImportSource(ctx context.Context, w http.ResponseWriter, r *http.Request, userID string, req findBackupRepositoriesRequest) (*backupImportSource, bool) {
	if req.TargetProfileID == "" {
		writeValidationError(w, ErrMissingRequiredFields)
		return nil, false
	}
	targetDir, valid := jobrules.NormalizePath(req.TargetDir)
	if !valid {
		writeValidationError(w, ErrFolderPathInvalid)
		return nil, false
	}
	profile, err := api.profiles.LoadOwned(ctx, userID, req.TargetProfileID)
	if err != nil {
		api.writeBackupProfileResolutionError(w, err)
		return nil, false
	}
	if !storage.IsValidProvider(profile.Provider) || !storage.ProviderSupportsResourceType(profile.Provider, "files") || !storage.ProviderSupportsJob(profile.Provider, storage.JobKindBackup) {
		writeValidationError(w, ErrProviderUnsupported)
		return nil, false
	}
	if err := storage.ValidateProviderURL(profile.Provider, profile.URL); err != nil {
		writeValidationError(w, providerURLErrorCode(err, ErrProfileURLRequired))
		return nil, false
	}
	connection, err := api.profiles.OpenOwned(ctx, userID, req.TargetProfileID)
	if err != nil {
		api.logf(r, "open backup import target failed: %v", err)
		api.writeBackupProfileResolutionError(w, err)
		return nil, false
	}
	target, supported := connection.Provider().(backup.CatalogSource)
	if !supported {
		connection.Close()
		writeValidationError(w, ErrProviderUnsupported)
		return nil, false
	}
	if ok, err := connection.Provider().Connect(connection.Context()); err != nil || !ok {
		api.logf(r, "connect to backup import target failed: %v", err)
		connection.Close()
		writeError(w, http.StatusBadGateway, ErrBackupConnectionFailed)
		return nil, false
	}
	if err := connection.PersistSession(ctx); err != nil {
		api.logf(r, "store session of backup import target failed: %v", err)
	}
	return &backupImportSource{connection: connection, CatalogSource: target, ctx: connection.Context(), targetDir: targetDir}, true
}

// handleFindBackupRepositories lists the repositories in a directory of a saved
// connection, so that one of them can be imported.
func (api *backupAPI) handleFindBackupRepositories(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "backup-import", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	var req findBackupRepositoriesRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), backupImportTimeout)
	defer cancel()
	source, ok := api.openBackupImportSource(ctx, w, r, userID, req)
	if !ok {
		return
	}
	defer source.Close()
	repositories, err := backup.FindRepositories(source.ctx, source, source.targetDir)
	if err != nil {
		api.logf(r, "find backup repositories failed: %v", err)
		writeError(w, http.StatusBadGateway, ErrBackupImportReadFailed)
		return
	}
	writeJSON(w, http.StatusOK, repositories)
}

// handleImportBackup creates a restore-only job for a repository. It does not
// matter whether the job that writes to it is on this installation. It opens the keys with the passphrase; a worker
// then reads the catalog.
func (api *backupAPI) handleImportBackup(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	var req importBackupRequest
	defer func() { clear(req.Passphrase) }()
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if id, err := uuid.Parse(req.RepositoryID); err != nil || id.String() != req.RepositoryID {
		writeValidationError(w, ErrBackupImportNoCopy)
		return
	}
	if len(req.Passphrase) == 0 {
		writeValidationError(w, ErrBackupPassphraseRequired)
		return
	}
	if !api.allowPassphraseAttempt(w, r, userID) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), backupImportTimeout)
	defer cancel()
	source, ok := api.openBackupImportSource(ctx, w, r, userID, req.findBackupRepositoriesRequest)
	if !ok {
		return
	}
	defer source.Close()
	keys, copies, err := backup.PrepareImport(source.ctx, source, api.keyDerivations, api.encryptionKey, source.targetDir, req.RepositoryID, req.Passphrase)
	if err != nil {
		if errors.Is(err, backuprepo.ErrWrongPassphrase) {
			api.auditRejectedPassphrase(r, req.RepositoryID, userID, "import")
		}
		switch {
		case api.writePassphraseError(w, r, err):
		case errors.Is(err, backup.ErrNoCatalogCopy):
			writeConflictError(w, ErrBackupImportNoCopy)
		default:
			api.logf(r, "read backup repository for import failed: %v", err)
			writeError(w, http.StatusBadGateway, ErrBackupImportReadFailed)
		}
		return
	}
	// The connection may have refreshed its tokens, so take them only now.
	snapshot, err := api.profiles.SnapshotOwned(ctx, userID, req.TargetProfileID)
	if err != nil {
		api.writeBackupProfileResolutionError(w, err)
		return
	}
	target, persisted := snapshot.Profile, snapshot.Creds
	if oauth.UsesOAuth(target.Provider, target.URL) && !persisted.RefreshTokenEncrypted.Valid {
		writeValidationError(w, ErrRefreshTokenMissing)
		return
	}
	id, err := api.backups.CreateBackupImportContext(r.Context(), db.CreateBackupImportParams{
		UserID: userID,
		Target: db.BackupConnectionSnapshot{
			ProfileID:              req.TargetProfileID,
			Provider:               target.Provider,
			URL:                    target.URL,
			Username:               target.Username,
			PasswordEncrypted:      persisted.PasswordEncrypted,
			RefreshTokenEncrypted:  persisted.RefreshTokenEncrypted,
			TokenExpiresAt:         target.TokenExpiresAt,
			MegaSessionIDEncrypted: nullableEncrypted(persisted.MegaSessionIDEncrypted),
			MegaMasterKeyEncrypted: nullableEncrypted(persisted.MegaMasterKeyEncrypted),
		},
		TargetDir:    source.targetDir,
		RepositoryID: req.RepositoryID,
		KeyPair:      keys,
		Copies:       copies,
	})
	if errors.Is(err, db.ErrBackupRepositoryExists) {
		writeConflictError(w, ErrBackupImportExists)
		return
	}
	if err != nil {
		api.logf(r, "create backup import failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	api.writeAudit(r, db.AuditBackupImportStarted, id, userID, map[string]interface{}{"target_provider": target.Provider})
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}
