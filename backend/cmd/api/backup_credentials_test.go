package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/oauth"
)

const replacedSecret = "another-encryption-secret-of-32-bytes!"

// saveProfile saves a connection as the owner would do in the settings.
func (l *lifecycle) saveProfile(userID, name, provider, url, username, password string) (id string) {
	l.t.Helper()
	isOAuth := oauth.IsProvider(provider)
	encrypted, err := crypto.EncryptWithDomain(password, l.secret, crypto.ConnectionCredentialDomain(isOAuth))
	if err != nil {
		l.t.Fatal(err)
	}
	refresh, expires := "", any(nil)
	if isOAuth {
		if refresh, err = crypto.EncryptWithDomain("refresh-"+password, l.secret, crypto.DomainOAuthRefreshToken); err != nil {
			l.t.Fatal(err)
		}
		expires = time.Now().Add(time.Hour)
	}
	l.scan(`INSERT INTO connection_profiles (user_id, name, provider, url, username, password_encrypted, refresh_token_encrypted, token_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`, &id, userID, name, provider, url, username, encrypted, refresh, expires)
	return id
}

func (l *lifecycle) credentials(jobID string) (stored string) {
	l.t.Helper()
	l.scan(`SELECT concat_ws('|', source_profile_id, source_url, source_username, source_password_encrypted, source_refresh_token_encrypted, source_account_id,
		target_profile_id, target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_account_id) FROM backup_jobs WHERE id = $1`, &stored, jobID)
	return stored
}

func (l *lifecycle) replaceCredentials(jobID, role, profileID string) {
	l.t.Helper()
	var answer struct{ Success bool }
	l.request(http.MethodPut, "/api/backup/"+jobID+"/credentials", map[string]any{"role": role, "profile_id": profileID}, http.StatusOK, &answer)
	if !answer.Success {
		l.t.Error("the answer does not report success")
	}
}

// refusesCredentials also checks that the refusal changed nothing.
func (l *lifecycle) refusesCredentials(what, jobID, role, profileID string, status int, want APIErrorCode) {
	l.t.Helper()
	before := l.credentials(jobID)
	var refusal struct {
		Code APIErrorCode `json:"error_code"`
	}
	l.request(http.MethodPut, "/api/backup/"+jobID+"/credentials", map[string]any{"role": role, "profile_id": profileID}, status, &refusal)
	if refusal.Code != want {
		l.t.Errorf("%s = %s, want %s", what, refusal.Code, want)
	}
	if l.credentials(jobID) != before {
		l.t.Errorf("%s changed the stored credentials", what)
	}
}

func (l *lifecycle) audited(action string) (entries int) {
	l.t.Helper()
	l.scan(`SELECT COUNT(*) FROM audit_log WHERE action = $1`, &entries, action)
	return entries
}

// The operator replaces ENCRYPTION_SECRET_KEY, so nothing that was encrypted
// with it can be read. The owner enters the credentials again.
func TestBackupWorksAgainAfterTheSecretWasReplaced(t *testing.T) {
	const content = "The merger is announced on Friday."
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	l := newLifecycle(t)
	l.source.dirs["/Docs"] = true
	l.source.files["/Docs/memo.txt"] = []byte(content)
	jobID := l.createBackup(map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true})
	l.runOnSchedule(jobID)
	l.job(jobID, "the catalog copy", func(job lifecycleJob) bool { return job.CatalogCopiedAt != "" })

	l.serve(replacedSecret)
	l.refusesCredentials("a connection with old credentials", jobID, "source", l.sourceID, http.StatusConflict, ErrBackupProfileUnreadable)
	l.sourceID = l.saveProfile(l.userID, "source again", "nextcloud", "https://source.example.test/", "alice", "new-hunter2")
	l.targetID = l.saveProfile(l.userID, "target again", "nextcloud", "https://target.example.test", "alice", "new-hunter2")
	l.replaceCredentials(jobID, "source", l.sourceID)
	// Audit entries are written in the background.
	l.until("the audit entry", func() bool { return l.audited("BACKUP_CREDENTIALS_CHANGED") == 1 })
	l.replaceCredentials(jobID, "target", l.targetID)

	// A check, a scheduled run, a restore with the passphrase and the deletion.
	var check struct{ ID, State string }
	l.request(http.MethodPost, "/api/backup/"+jobID+"/verify", map[string]any{"mode": "FULL", "confirm_full": true}, http.StatusAccepted, &check)
	l.job(jobID, "the check", func(lifecycleJob) bool {
		l.request(http.MethodGet, "/api/backup/"+jobID+"/verify/"+check.ID, nil, http.StatusOK, &check)
		return check.State == "COMPLETED"
	})
	l.restore(l.previewRestore(jobID), map[string]any{"passphrase": testPassphrase})
	if got := string(l.source.files["/Restored/Docs/memo.txt"]); got != content {
		t.Errorf("restored file = %q, want the original", got)
	}
	l.runOnSchedule(jobID)
	var snapshots int
	l.scan(`SELECT COUNT(*) FROM backup_snapshots WHERE backup_job_id = $1`, &snapshots, jobID)
	if snapshots != 2 {
		t.Errorf("%d snapshots after another run, want 2", snapshots)
	}
	l.request(http.MethodDelete, "/api/backup/"+jobID, nil, http.StatusAccepted, new(struct{}))
	l.finishDeletion(jobID)

	var audit string
	l.scan(`SELECT string_agg(a::text, ' ') FROM audit_log a`, &audit)
	if strings.Contains(audit, "hunter2") || strings.Contains(logs.String(), "hunter2") {
		t.Error("a credential was logged or audited")
	}
}

// finishDeletion lets the worker delete the repository.
func (l *lifecycle) finishDeletion(jobID string) {
	l.t.Helper()
	worker := l.backupWorker()
	l.until("the deletion", func() bool {
		if _, err := l.db.Exec(`UPDATE backup_maintenance SET next_retry_at = NULL`); err != nil {
			l.t.Fatal(err)
		}
		if _, err := worker.PollOnce(context.Background()); err != nil {
			l.t.Fatal(err)
		}
		var jobs int
		l.scan(`SELECT COUNT(*) FROM backup_jobs WHERE id = $1`, &jobs, jobID)
		return jobs == 0
	})
	for name := range l.target.files {
		if strings.Contains(name, ".clumoove-backup") {
			l.t.Errorf("%s is left at the target", name)
		}
	}
}

func TestDeletionThatCannotReadItsCredentialsContinuesWithNewOnes(t *testing.T) {
	l := newLifecycle(t)
	l.source.dirs["/Docs"] = true
	l.source.files["/Docs/memo.txt"] = []byte("memo")
	jobID := l.createBackup(map[string]any{"unencrypted": true})
	l.runOnSchedule(jobID)

	l.serve(replacedSecret)
	l.request(http.MethodDelete, "/api/backup/"+jobID, nil, http.StatusAccepted, new(struct{}))
	worker := l.backupWorker()
	l.until("a failed attempt", func() bool {
		if _, err := worker.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		l.scan(`SELECT EXISTS (SELECT 1 FROM backup_maintenance WHERE kind = 'DELETE_REPOSITORY' AND state = 'RETRY_WAIT')`, &waiting)
		return waiting
	})
	for _, role := range []string{"source", "target"} {
		l.replaceCredentials(jobID, role, l.saveProfile(l.userID, role+" again", "nextcloud", "https://"+role+".example.test", "alice", "new"))
	}
	l.finishDeletion(jobID)
}

func TestReplaceBackupCredentialsRefusesWhatDoesNotFit(t *testing.T) {
	l := newLifecycle(t)
	l.source.dirs["/Docs"] = true
	l.source.files["/Docs/memo.txt"] = []byte("memo")
	jobID := l.createBackup(map[string]any{"unencrypted": true})
	l.runOnSchedule(jobID)
	var otherUser string
	l.scan(`INSERT INTO users (email, password_hash, display_name) VALUES ('other@example.test', 'hash', 'Other') RETURNING id`, &otherUser)
	foreign := l.saveProfile(otherUser, "foreign", "nextcloud", "https://target.example.test", "alice", "new")

	l.connected = 0
	l.refusesCredentials("an unknown role", jobID, "both", l.targetID, http.StatusBadRequest, ErrMissingRequiredFields)
	l.refusesCredentials("no connection", jobID, "target", "", http.StatusBadRequest, ErrMissingRequiredFields)
	l.refusesCredentials("a foreign connection", jobID, "target", foreign, http.StatusNotFound, ErrProfileNotFound)
	for name, other := range map[string][3]string{
		"another server":   {"nextcloud", "https://target.example.org", "alice"},
		"another user":     {"nextcloud", "https://target.example.test", "bob"},
		"another provider": {"webdav", "https://target.example.test", "alice"},
	} {
		l.refusesCredentials(name, jobID, "target", l.saveProfile(l.userID, name, other[0], other[1], other[2], "new"), http.StatusConflict, ErrBackupAccountMismatch)
	}
	l.refusesCredentials("an internal address", jobID, "target", l.saveProfile(l.userID, "internal", "nextcloud", "http://127.0.0.1", "alice", "new"), http.StatusBadRequest, ErrProfileURLRequired)
	if l.connected != 0 {
		t.Errorf("%d connections were opened for connections that cannot fit", l.connected)
	}
	l.refusesCredentials("a wrong password", jobID, "target", l.saveProfile(l.userID, "outdated", "nextcloud", "https://target.example.test", "alice", "outdated"), http.StatusBadGateway, ErrBackupConnectionFailed)

	// The address and the user fit, but the storage behind them does not.
	var root string
	l.scan(`SELECT repository_root FROM backup_jobs WHERE id = $1`, &root, jobID)
	marker := path.Join(root, "format-v1.json")
	original := l.target.files[marker]
	l.target.files[marker] = bytes.Replace(original, []byte(path.Base(root)), []byte("11111111-2222-3333-4444-555555555555"), 1)
	l.refusesCredentials("another repository", jobID, "target", l.targetID, http.StatusConflict, ErrBackupRepositoryMismatch)
	delete(l.target.files, marker)
	l.refusesCredentials("an empty storage", jobID, "target", l.targetID, http.StatusConflict, ErrBackupRepositoryMismatch)
	l.target.files[marker] = original

	if entries := l.audited("BACKUP_CREDENTIALS_CHANGED"); entries != 0 {
		t.Errorf("%d refusals were audited as a change", entries)
	}
	l.replaceCredentials(jobID, "target", l.targetID)

	// To its non-owner, the job does not exist.
	rec := performBackupModuleRequest(l.mux, http.MethodPut, "/api/backup/"+jobID+"/credentials", otherUser, `{"role":"target","profile_id":"`+foreign+`"}`)
	assertAPIError(t, rec, http.StatusNotFound, ErrBackupNotFound)
}

func TestReplaceCredentialsOfABackupThatNeverRan(t *testing.T) {
	l := newLifecycle(t)
	jobID := l.createBackup(map[string]any{"unencrypted": true})
	l.replaceCredentials(jobID, "target", l.targetID)
}

func TestReplaceOAuthBackupCredentials(t *testing.T) {
	l := newLifecycle(t)
	// The access token names the account. Both accounts have the same display name.
	l.account = func(token string) (oauth.Account, error) { return oauth.Account{ID: token, Name: "Ada"}, nil }
	l.sourceID = l.saveProfile(l.userID, "oauth source", "dropbox", "oauth://dropbox", "Ada", "account-1")
	l.targetID = l.saveProfile(l.userID, "oauth target", "google", "oauth://google-target", "Ada", "account-1")
	l.source.dirs["/Docs"] = true
	l.source.files["/Docs/memo.txt"] = []byte("memo")
	jobID := l.createBackup(map[string]any{"unencrypted": true})
	l.runOnSchedule(jobID)
	otherSource := l.saveProfile(l.userID, "other source", "dropbox", "https://api.dropbox.com", "Ada", "account-2")
	otherTarget := l.saveProfile(l.userID, "other target", "google", "oauth://google-target", "Ada", "account-2")

	// Without a recorded account, only the name can be compared for the source.
	l.account = func(token string) (oauth.Account, error) { return oauth.Account{ID: token, Name: "Grace"}, nil }
	l.refusesCredentials("another account name", jobID, "source", l.sourceID, http.StatusConflict, ErrBackupAccountMismatch)
	l.account = func(token string) (oauth.Account, error) { return oauth.Account{ID: token, Name: "Ada"}, nil }

	// Several accounts can share a name, so the user has to confirm the account.
	l.refusesCredentials("an unconfirmed account", jobID, "source", l.sourceID, http.StatusConflict, ErrBackupAccountUnconfirmed)
	l.request(http.MethodPut, "/api/backup/"+jobID+"/credentials", map[string]any{"role": "source", "profile_id": l.sourceID, "account_confirmed": true}, http.StatusOK, new(struct{}))

	for role, profiles := range map[string][2]string{"source": {l.sourceID, otherSource}, "target": {l.targetID, otherTarget}} {
		l.replaceCredentials(jobID, role, profiles[0])
		var account, refresh string
		l.scan(`SELECT `+role+`_account_id FROM backup_jobs WHERE id = $1`, &account, jobID)
		l.scan(`SELECT `+role+`_refresh_token_encrypted FROM backup_jobs WHERE id = $1`, &refresh, jobID)
		if plain, err := crypto.DecryptWithDomain(refresh, l.secret, crypto.DomainOAuthRefreshToken); err != nil || plain != "refresh-account-1" || account != "account-1" {
			t.Errorf("%s: account %q, refresh token %q, %v", role, account, plain, err)
		}
		// The recorded account now tells accounts with the same name apart, even
		// if the other one holds a copy of the repository.
		l.refusesCredentials("another "+role+" account", jobID, role, profiles[1], http.StatusConflict, ErrBackupAccountMismatch)
		// A confirmation does not outweigh the recorded account.
		l.request(http.MethodPut, "/api/backup/"+jobID+"/credentials", map[string]any{"role": role, "profile_id": profiles[1], "account_confirmed": true}, http.StatusConflict, new(struct{}))
	}
	l.account = func(string) (oauth.Account, error) { return oauth.Account{}, context.DeadlineExceeded }
	l.refusesCredentials("an unknown account", jobID, "source", l.sourceID, http.StatusBadGateway, ErrBackupConnectionFailed)
}
