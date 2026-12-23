package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"backend/internal/backup"
	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/restore"
)

const (
	// Attempts are counted per user and shared by every operation that checks an
	// existing passphrase (test, change, restore, import), so that switching the operation
	// or the address gives no more. Creating a job is not counted: it sets a
	// passphrase, so there is nothing to guess.
	passphraseRateLimit  = 10
	passphraseRateWindow = 5 * time.Minute

	// Each derivation takes 64 MiB.
	maxKeyDerivations  = 2
	keyDerivationsWait = 10 * time.Second
)

// sharedKeyDerivations bounds the key derivations of the whole API process.
var sharedKeyDerivations = backuprepo.NewDerivationLimiter(maxKeyDerivations, keyDerivationsWait)

// passphraseInput is a backup passphrase in a request body. The handler clears
// it when it is done. It never shows up in formatted output.
type passphraseInput []byte

func (p *passphraseInput) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return errors.New("passphrase must be a string")
	}
	*p = []byte(value)
	return nil
}

func (passphraseInput) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[REDACTED]") }

// allowPassphraseAttempt counts one attempt of the user to enter an existing
// passphrase and answers the request
// if there were too many.
func (api *backupAPI) allowPassphraseAttempt(w http.ResponseWriter, r *http.Request, userID string) bool {
	if api.rateLimiter == nil || !api.rateLimiter.Allow(r.Context(), "backup-passphrase", userID, passphraseRateLimit, passphraseRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return false
	}
	return true
}

// writePassphraseError answers the request if err is about a passphrase or the
// keys it protects.
func (api *backupAPI) writePassphraseError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, restore.ErrPassphraseRequired):
		writeValidationError(w, ErrBackupPassphraseRequired)
	case errors.Is(err, backuprepo.ErrWrongPassphrase):
		writeValidationError(w, ErrBackupPassphraseWrong)
	case errors.Is(err, backuprepo.ErrDerivationsBusy):
		writeError(w, http.StatusServiceUnavailable, ErrBackupPassphraseBusy)
	case errors.Is(err, backuprepo.ErrInvalidKeyMaterial):
		api.logf(r, "stored backup keys are unusable: %v", err)
		writeConflictError(w, ErrBackupKeyInvalid)
	case errors.Is(err, backuprepo.ErrUnsupportedFormat):
		writeConflictError(w, ErrBackupFormatUnsupported)
	default:
		return false
	}
	return true
}

// backupEncryptionChoice is what a new backup states about its encryption:
// either a passphrase and the acknowledgement that it cannot be reset, or an
// explicit opt-out. Naming neither is an error, so that a client that does not
// know about encryption cannot create unencrypted jobs.
type backupEncryptionChoice struct {
	Passphrase                 passphraseInput `json:"passphrase"`
	PassphraseLossAcknowledged bool            `json:"passphrase_loss_acknowledged"`
	Unencrypted                bool            `json:"unencrypted"`
}

// validate answers the request and returns false unless the choice is clear.
func (c backupEncryptionChoice) validate(w http.ResponseWriter) bool {
	switch {
	case c.Unencrypted && (len(c.Passphrase) > 0 || c.PassphraseLossAcknowledged):
		writeValidationError(w, ErrBackupEncryptionChoiceInvalid)
	case c.Unencrypted:
		return true
	case len(c.Passphrase) == 0:
		writeValidationError(w, ErrBackupPassphraseRequired)
	case !backuprepo.PassphraseLongEnough(c.Passphrase):
		writeValidationError(w, ErrBackupPassphraseTooShort)
	case backuprepo.PassphraseTooSimple(c.Passphrase):
		writeValidationError(w, ErrBackupPassphraseTooSimple)
	case !c.PassphraseLossAcknowledged:
		writeValidationError(w, ErrBackupPassphraseLossNotAcknowledged)
	default:
		return true
	}
	return false
}

// newRepositoryKeys creates the keys that a new repository needs for a
// validated choice: none for an unencrypted one.
func (api *backupAPI) newRepositoryKeys(ctx context.Context, repositoryID string, choice backupEncryptionChoice) (*backuprepo.KeyPair, error) {
	if choice.Unencrypted {
		return nil, nil
	}
	release, err := api.keyDerivations.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	keys, err := backuprepo.GenerateKeyPair(repositoryID, choice.Passphrase)
	if err != nil {
		return nil, err
	}
	return &keys, nil
}

type testBackupPassphraseRequest struct {
	Passphrase passphraseInput `json:"passphrase"`
}

type changeBackupPassphraseRequest struct {
	CurrentPassphrase passphraseInput `json:"current_passphrase"`
	NewPassphrase     passphraseInput `json:"new_passphrase"`
}

// handleTestBackupPassphrase confirms that a passphrase opens every data key of
// an encrypted backup. It downloads no packs.
func (api *backupAPI) handleTestBackupPassphrase(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	var req testBackupPassphraseRequest
	defer func() { clear(req.Passphrase) }()
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if len(req.Passphrase) == 0 {
		writeValidationError(w, ErrBackupPassphraseRequired)
		return
	}
	if !api.allowPassphraseAttempt(w, r, userID) {
		return
	}
	err := backup.TestPassphrase(r.Context(), api.backups, api.keyDerivations, id, userID, req.Passphrase)
	api.finishPassphraseOperation(w, r, id, userID, "test", db.AuditBackupPassphraseTested, err)
}

// handleChangeBackupPassphrase protects the private key of an encrypted backup
// with a new passphrase. Nothing else changes.
func (api *backupAPI) handleChangeBackupPassphrase(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	var req changeBackupPassphraseRequest
	defer func() { clear(req.CurrentPassphrase); clear(req.NewPassphrase) }()
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if len(req.CurrentPassphrase) == 0 {
		writeValidationError(w, ErrBackupPassphraseRequired)
		return
	}
	if !backuprepo.PassphraseLongEnough(req.NewPassphrase) {
		writeValidationError(w, ErrBackupPassphraseTooShort)
		return
	}
	if backuprepo.PassphraseTooSimple(req.NewPassphrase) {
		writeValidationError(w, ErrBackupPassphraseTooSimple)
		return
	}
	if !api.allowPassphraseAttempt(w, r, userID) {
		return
	}
	err := backup.ChangePassphrase(r.Context(), api.backups, api.keyDerivations, id, userID, req.CurrentPassphrase, req.NewPassphrase)
	api.finishPassphraseOperation(w, r, id, userID, "change", db.AuditBackupPassphraseChanged, err)
}

// auditRejectedPassphrase records a wrong passphrase for a backup.
func (api *backupAPI) auditRejectedPassphrase(r *http.Request, target, userID, operation string) {
	api.writeAudit(r, db.AuditBackupPassphraseRejected, target, userID, map[string]interface{}{"operation": operation})
}

// auditRejectedRestorePassphrase records a wrong passphrase at the start of a
// restore. The entry names the backup, as for the other operations, or the
// preview if the backup cannot be looked up: the attempt must not go unrecorded.
func (api *backupAPI) auditRejectedRestorePassphrase(r *http.Request, previewID, userID string) {
	target := previewID
	if preview, err := api.restores.GetRestorePreviewForOwnerContext(r.Context(), previewID, userID); err != nil {
		api.logf(r, "look up backup of a rejected restore passphrase failed: %v", err)
	} else {
		target = preview.BackupJobID
	}
	api.auditRejectedPassphrase(r, target, userID, "restore")
}

// finishPassphraseOperation answers a passphrase test or change on an owned
// job. It audits success and wrong passphrases.
func (api *backupAPI) finishPassphraseOperation(w http.ResponseWriter, r *http.Request, jobID, userID, operation string, success db.AuditAction, err error) {
	if errors.Is(err, backuprepo.ErrWrongPassphrase) {
		api.auditRejectedPassphrase(r, jobID, userID, operation)
	}
	switch {
	case err == nil:
		api.writeAudit(r, success, jobID, userID, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"success": true})
	case api.writePassphraseError(w, r, err):
	case errors.Is(err, backup.ErrNotEncrypted):
		writeConflictError(w, ErrBackupNotEncrypted)
	case errors.Is(err, backup.ErrImported):
		writeConflictError(w, ErrBackupImportRestoreOnly)
	case errors.Is(err, backup.ErrPassphraseConflict):
		writeConflictError(w, ErrBackupPassphraseConflict)
	case errors.Is(err, sql.ErrNoRows):
		// The caller owns the job, so it is being deleted.
		writeConflictError(w, ErrBackupInvalidState)
	default:
		api.logf(r, "backup passphrase %s failed: %v", operation, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
	}
}
