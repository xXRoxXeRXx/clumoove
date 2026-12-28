package backup

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
)

const credentialsTestKey = "01234567890123456789012345678901"

// Checks and the deletion must not depend on the source: its credentials may be
// unreadable while those of the target were entered again.
func TestMaintenanceOpensTheTargetWithoutReadingTheSource(t *testing.T) {
	password, err := crypto.EncryptWithDomain("secret", credentialsTestKey, crypto.DomainProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	job := &db.BackupJob{
		SourceProvider: "webdav", SourceURL: "https://source.example.test", SourcePasswordEncrypted: "unreadable",
		TargetProvider: "webdav", TargetURL: "https://8.8.8.8", TargetPasswordEncrypted: password,
	}
	c := &Coordinator{encryptionKey: credentialsTestKey}
	target, err := c.openTarget(context.Background(), job)
	if err != nil {
		t.Fatalf("open the target: %v", err)
	}
	_ = target.Close()
	if _, _, err := c.providers(context.Background(), job); err == nil {
		t.Error("a run started without readable source credentials")
	}
}

type accountStore struct {
	stubStore
	recorded map[string]string
}

func (s accountStore) RecordBackupAccountContext(_ context.Context, _, role, accountID string) error {
	s.recorded[role] = accountID
	return nil
}

func TestRunRecordsOAuthAccountsOnce(t *testing.T) {
	token, err := crypto.EncryptWithDomain("access", credentialsTestKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatal(err)
	}
	var failure error
	requests := 0
	store := accountStore{recorded: map[string]string{}}
	c := &Coordinator{store: store, encryptionKey: credentialsTestKey, fetchAccount: func(_ context.Context, provider, token string) (oauth.Account, error) {
		requests++
		if provider != "google" || token != "access" {
			t.Errorf("asked %s about token %q", provider, token)
		}
		return oauth.Account{ID: "42", Name: "Ada"}, failure
	}}
	job := &db.BackupJob{SourceProvider: "google", SourcePasswordEncrypted: token, TargetProvider: "webdav"}

	failure = errors.New("unavailable")
	c.recordAccounts(context.Background(), job)
	if len(store.recorded) != 0 {
		t.Fatalf("recorded %v after a failed request", store.recorded)
	}
	failure = nil
	c.recordAccounts(context.Background(), job)
	if len(store.recorded) != 1 || store.recorded["source"] != "42" {
		t.Fatalf("recorded %v, want the source account 42", store.recorded)
	}
	job.SourceAccountID.Valid = true
	c.recordAccounts(context.Background(), job)
	if requests != 2 {
		t.Errorf("%d requests, want none for a recorded account", requests)
	}
}

func TestS3SourceAndTargetShareABucketDespiteDifferentKeys(t *testing.T) {
	c := &Coordinator{}
	job := &db.BackupJob{SourceProvider: "s3", SourceURL: "s3://bucket?region=eu", SourceUsername: "KEY1", TargetProvider: "s3", TargetURL: "s3://bucket?region=eu", TargetUsername: "KEY2"}
	if same, err := c.jobSharesAccount(context.Background(), job); err != nil || !same {
		t.Errorf("same bucket = %v, %v", same, err)
	}
	job.TargetURL = "s3://other?region=eu"
	if same, err := c.jobSharesAccount(context.Background(), job); err != nil || same {
		t.Errorf("different buckets = %v, %v", same, err)
	}
}

type unmatchedProfilesStore struct{ stubStore }

func (unmatchedProfilesStore) BackupProfilesSameOAuthAccountContext(context.Context, sql.NullString, sql.NullString) (bool, error) {
	return false, nil
}

// Without account IDs or a known name, the run must still leave its own
// repository out of the scan.
func TestLegacyOAuthJobWithPlaceholderNamesSharesAccount(t *testing.T) {
	valid := func(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }
	for _, tc := range []struct {
		name string
		edit func(*db.BackupJob)
		want bool
	}{
		{"no profiles", func(*db.BackupJob) {}, true},
		{"one deleted profile", func(j *db.BackupJob) { j.SourceProfileID = valid("p-1") }, true},
		{"profiles without a match", func(j *db.BackupJob) { j.SourceProfileID, j.TargetProfileID = valid("p-1"), valid("p-2") }, true},
		{"one recorded account ID", func(j *db.BackupJob) { j.SourceAccountID = valid("1") }, true},
		{"different account IDs", func(j *db.BackupJob) { j.SourceAccountID, j.TargetAccountID = valid("1"), valid("2") }, false},
		{"different names", func(j *db.BackupJob) { j.TargetUsername = "Ada" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &db.BackupJob{
				SourceProvider: "google", SourceURL: "oauth://google", SourceUsername: "google",
				TargetProvider: "google", TargetURL: "oauth://google", TargetUsername: "google",
			}
			tc.edit(job)
			c := &Coordinator{store: unmatchedProfilesStore{}}
			if same, err := c.jobSharesAccount(context.Background(), job); err != nil || same != tc.want {
				t.Errorf("same account = %v, %v, want %v", same, err, tc.want)
			}
		})
	}
}
