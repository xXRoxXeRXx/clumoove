package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"backend/internal/backup"
	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/storage"
)

type replaceBackupCredentialsRequest struct {
	// Role is "source" or "target".
	Role      string `json:"role"`
	ProfileID string `json:"profile_id"`
	// AccountConfirmed is the user's word that the connection leads to the same
	// account. It only counts where nothing but the display name can be compared.
	AccountConfirmed bool `json:"account_confirmed"`
}

// backupSide is the connection that a job has recorded for one role.
type backupSide struct {
	provider, url, username string
	accountID               sql.NullString
}

func sideOfBackup(job *db.BackupJob, role string) (backupSide, bool) {
	switch role {
	case "source":
		return backupSide{job.SourceProvider, job.SourceURL, job.SourceUsername, job.SourceAccountID}, true
	case "target":
		return backupSide{job.TargetProvider, job.TargetURL, job.TargetUsername, job.TargetAccountID}, true
	}
	return backupSide{}, false
}

// sameLocation compares what is known without connecting. For OAuth, that is
// only the provider, and the library for SharePoint.
func (s backupSide) sameLocation(profile *db.ConnectionProfile) bool {
	if oauth.IsProvider(s.provider) {
		return s.provider == profile.Provider &&
			(s.provider != "sharepoint" || storage.SameLocation(s.provider, s.url, "", profile.Provider, profile.URL, ""))
	}
	return storage.SameLocation(s.provider, s.url, s.username, profile.Provider, profile.URL, profile.Username)
}

// sameAccount compares an OAuth account with the recorded one. A job that never
// recorded an account ID only has the display name, which several accounts can
// share. There, the marker of the repository is the better proof. Without one, a
// matching name is not enough unless the user confirms the account.
func (s backupSide) sameAccount(account oauth.Account, repositoryFound, confirmed bool) error {
	if s.accountID.Valid {
		if account.ID != s.accountID.String {
			return errBackupAccountMismatch
		}
		return nil
	}
	if repositoryFound {
		return nil
	}
	name := strings.TrimSpace(s.username)
	if unknownOAuthName(name, s.provider) || name != strings.TrimSpace(account.Name) {
		return errBackupAccountMismatch
	}
	if !confirmed {
		return errBackupAccountUnconfirmed
	}
	return nil
}

// unknownOAuthName reports whether a stored name only stands for an unknown one.
func unknownOAuthName(name, provider string) bool {
	return name == "" || strings.EqualFold(name, provider) || name == "OAuth User" || name == "HiDrive User"
}

// handleReplaceBackupCredentials takes over the credentials of a saved
// connection for the source or the target of an existing job. It never reads the
// stored ones, so it also works after ENCRYPTION_SECRET_KEY was replaced.
func (api *backupAPI) handleReplaceBackupCredentials(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	var req replaceBackupCredentialsRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	job, err := api.backups.GetBackupJobForOwnerContext(r.Context(), id, userID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "load backup job for new credentials failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	side, validRole := sideOfBackup(job, req.Role)
	if !validRole || req.ProfileID == "" {
		writeValidationError(w, ErrMissingRequiredFields)
		return
	}
	if job.Imported && req.Role == "source" {
		api.writeReplaceCredentialsError(w, r, db.ErrBackupHasNoSource)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), backupImportTimeout)
	defer cancel()
	profile, err := api.profiles.LoadOwned(ctx, userID, req.ProfileID)
	if err != nil {
		api.writeReplaceCredentialsError(w, r, err)
		return
	}
	if !storage.IsValidProvider(profile.Provider) {
		writeValidationError(w, ErrProviderUnsupported)
		return
	}
	if err := storage.ValidateProviderURL(profile.Provider, profile.URL); err != nil {
		writeValidationError(w, providerURLErrorCode(err, ErrProfileURLRequired))
		return
	}
	// A different account gets no connection attempt.
	if !side.sameLocation(profile) {
		writeConflictError(w, ErrBackupAccountMismatch)
		return
	}
	connection, err := api.profiles.OpenOwned(ctx, userID, req.ProfileID)
	if err != nil {
		api.writeReplaceCredentialsError(w, r, err)
		return
	}
	defer connection.Close()
	// The connection reads the profile again, so it can have changed meanwhile.
	profile = connection.Profile()
	if !side.sameLocation(profile) {
		writeConflictError(w, ErrBackupAccountMismatch)
		return
	}
	accountID, repositoryFound, err := api.checkReplacementConnection(connection, side, job, req)
	if err != nil {
		api.writeReplaceCredentialsError(w, r, err)
		return
	}
	// Store exactly the credentials that were tested.
	persisted, err := connection.EncryptedCredentials()
	if err != nil {
		api.logf(r, "encrypt new backup credentials failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrEncryptionFailed)
		return
	}
	if oauth.IsProvider(profile.Provider) && !persisted.RefreshTokenEncrypted.Valid {
		writeValidationError(w, ErrRefreshTokenMissing)
		return
	}
	err = api.backups.ReplaceBackupCredentialsContext(r.Context(), db.ReplaceBackupCredentialsParams{
		JobID:  id,
		UserID: userID,
		Role:   req.Role,
		Connection: db.BackupConnectionSnapshot{
			ProfileID:              req.ProfileID,
			Provider:               profile.Provider,
			URL:                    profile.URL,
			Username:               profile.Username,
			PasswordEncrypted:      persisted.PasswordEncrypted,
			RefreshTokenEncrypted:  persisted.RefreshTokenEncrypted,
			TokenExpiresAt:         connection.TokenExpiresAt(),
			MegaSessionIDEncrypted: nullableEncrypted(persisted.MegaSessionIDEncrypted),
			MegaMasterKeyEncrypted: nullableEncrypted(persisted.MegaMasterKeyEncrypted),
		},
		AccountID:       accountID,
		RepositoryFound: repositoryFound,
	})
	if err != nil {
		api.writeReplaceCredentialsError(w, r, err)
		return
	}
	if err := connection.PersistSession(r.Context()); err != nil {
		api.logf(r, "store session of the new backup connection failed: %v", err)
	}
	api.writeAudit(r, db.AuditBackupCredentialsChanged, id, userID, map[string]interface{}{"role": req.Role, "provider": profile.Provider})
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

var (
	errBackupAccountMismatch    = errors.New("connection leads to a different account")
	errBackupAccountUnconfirmed = errors.New("only the display name of the account matches")
)

// checkReplacementConnection tests a connection and confirms that it leads to
// the account and, for the target, to the repository of the job.
func (api *backupAPI) checkReplacementConnection(connection *ownedProfileConnection, side backupSide, job *db.BackupJob, req replaceBackupCredentialsRequest) (accountID string, repositoryFound bool, err error) {
	ctx := connection.Context()
	if ok, err := connection.Provider().Connect(ctx); err != nil || !ok {
		if err == nil {
			err = errors.New("connection returned unsuccessful")
		}
		return "", false, err
	}
	if req.Role == "target" {
		target, supported := connection.Provider().(backup.RepositoryReader)
		if !supported {
			return "", false, errProfileInvalidProvider
		}
		if repositoryFound, err = backup.FindRepository(ctx, target, job); err != nil {
			return "", false, err
		}
	}
	if !oauth.IsProvider(side.provider) {
		return "", repositoryFound, nil
	}
	account, err := connection.OAuthAccount(ctx)
	if err != nil {
		return "", false, err
	}
	if err := side.sameAccount(account, repositoryFound, req.AccountConfirmed); err != nil {
		return "", false, err
	}
	return account.ID, repositoryFound, nil
}

func (api *backupAPI) writeReplaceCredentialsError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
	case errors.Is(err, errProfileNotFound), errors.Is(err, errProfileNotOwned):
		writeError(w, http.StatusNotFound, ErrProfileNotFound)
	case errors.Is(err, errProfileSecret):
		writeConflictError(w, ErrBackupProfileUnreadable)
	case errors.Is(err, errBackupAccountMismatch):
		writeConflictError(w, ErrBackupAccountMismatch)
	case errors.Is(err, errBackupAccountUnconfirmed):
		writeConflictError(w, ErrBackupAccountUnconfirmed)
	case errors.Is(err, backup.ErrOtherRepository), errors.Is(err, db.ErrBackupRepositoryMissing):
		writeConflictError(w, ErrBackupRepositoryMismatch)
	case errors.Is(err, backuprepo.ErrUnsupportedFormat):
		writeConflictError(w, ErrBackupFormatUnsupported)
	case errors.Is(err, db.ErrBackupCredentialsInUse):
		writeConflictError(w, ErrBackupCredentialsInUse)
	case errors.Is(err, db.ErrBackupHasNoSource):
		writeConflictError(w, ErrBackupImportRestoreOnly)
	case errors.Is(err, storage.ErrMegaMFARequired):
		writeValidationError(w, ErrMegaMFAUnsupported)
	case errors.Is(err, errProfileOwnership), errors.Is(err, db.ErrBackupCredentialsNotStored):
		api.logf(r, "replace backup credentials failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
	default:
		api.logf(r, "test of new backup credentials failed: %v", err)
		writeError(w, http.StatusBadGateway, ErrBackupConnectionFailed)
	}
}
