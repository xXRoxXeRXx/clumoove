package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/restore"
)

const (
	// Attempts are counted per user and shared by every operation that takes a
	// passphrase, so that switching the operation or the address gives no more.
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

// allowPassphraseAttempt counts one attempt of the user and answers the request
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
