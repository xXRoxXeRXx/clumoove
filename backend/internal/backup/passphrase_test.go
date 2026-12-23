package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

func (i *restoreTestInstallation) testPassphrase(userID, passphrase string) error {
	return TestPassphrase(context.Background(), db.NewBackupAPIStore(i.DB), backuprepo.NewDerivationLimiter(1, 0), i.jobID, userID, []byte(passphrase))
}

func (i *restoreTestInstallation) changePassphrase(userID, current, replacement string) error {
	return ChangePassphrase(context.Background(), db.NewBackupAPIStore(i.DB), backuprepo.NewDerivationLimiter(1, 0), i.jobID, userID, []byte(current), []byte(replacement))
}

func TestChangedPassphraseRestoresOldAndNewSnapshots(t *testing.T) {
	const newPassphrase = "a different passphrase"
	i := newRestoreTestInstallation(t, 2)
	i.backUp("old.txt", []byte("written before the change"))
	i.backUp("other.txt", []byte("written with a second data key"))
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); err != nil {
		t.Fatalf("test the first passphrase: %v", err)
	}
	running := i.mustStart("old.txt")
	unstarted := i.preview("old.txt")
	stored := maps.Clone(i.repository.files)

	if err := i.changePassphrase(i.userID, "incorrect horse battery staple", newPassphrase); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("change with a wrong passphrase = %v, want ErrWrongPassphrase", err)
	}
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); err != nil {
		t.Errorf("a refused change broke the old passphrase: %v", err)
	}
	if err := i.changePassphrase(i.userID, encryptedTestPassphrase, newPassphrase); err != nil {
		t.Fatalf("change: %v", err)
	}
	if !maps.EqualFunc(stored, i.repository.files, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Error("the change touched the target")
	}

	// A restore that already runs, and backups without a passphrase, go on.
	i.pollAll()
	i.assertEnded(running, "COMPLETED", "")
	i.assertRestored("old.txt")
	i.backUp("new.txt", []byte("written after the change"))

	if err := i.testPassphrase(i.userID, newPassphrase); err != nil {
		t.Errorf("test the new passphrase: %v", err)
	}
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("test the old passphrase = %v, want ErrWrongPassphrase", err)
	}
	for _, previewID := range []string{unstarted, i.preview("old.txt", "new.txt")} {
		if _, err := i.start(previewID, encryptedTestPassphrase); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
			t.Errorf("restore with the old passphrase = %v, want ErrWrongPassphrase", err)
		}
		runID, err := i.start(previewID, newPassphrase)
		if err != nil {
			t.Fatalf("restore with the new passphrase: %v", err)
		}
		i.pollAll()
		i.assertEnded(runID, "COMPLETED", "")
	}
	i.assertRestored("new.txt")
}

func TestPassphraseTestCoversEveryDataKey(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); err != nil {
		t.Errorf("test before the first backup: %v", err)
	}
	i.backUp("a.txt", []byte("first"))
	i.backUp("b.txt", []byte("second"))
	i.exec(`UPDATE backup_data_keys SET wrapped_key = 'damaged' WHERE id = (SELECT id FROM backup_data_keys ORDER BY created_at LIMIT 1)`)
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); !errors.Is(err, backuprepo.ErrInvalidKeyMaterial) {
		t.Errorf("test with one damaged data key = %v, want ErrInvalidKeyMaterial", err)
	}
}

func TestSimultaneousPassphraseChangesLeaveExactlyOneWorking(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	const attempts = 4
	passphrase := func(n int) string { return fmt.Sprintf("simultaneous passphrase %d", n) }
	results := make([]error, attempts)
	var group sync.WaitGroup
	for n := range attempts {
		group.Go(func() { results[n] = i.changePassphrase(i.userID, encryptedTestPassphrase, passphrase(n)) })
	}
	group.Wait()
	winners := 0
	for n, result := range results {
		tested := i.testPassphrase(i.userID, passphrase(n))
		switch {
		case result == nil && tested == nil:
			winners++
		case (errors.Is(result, ErrPassphraseConflict) || errors.Is(result, backuprepo.ErrWrongPassphrase)) && errors.Is(tested, backuprepo.ErrWrongPassphrase):
		default:
			t.Errorf("change %d = %v, but its passphrase tests as %v", n, result, tested)
		}
	}
	if winners != 1 {
		t.Errorf("%d changes succeeded, want 1", winners)
	}
}

func TestReplacingThePrivateKeyComparesTheStoredOne(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	ctx, store := context.Background(), db.NewBackupAPIStore(i.DB)
	keys, err := store.GetBackupKeysContext(ctx, i.jobID, i.userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := i.changePassphrase(i.userID, encryptedTestPassphrase, "the winning passphrase"); err != nil {
		t.Fatal(err)
	}
	stale, err := keys.KeyPair.ChangePassphrase(keys.RepositoryID, []byte(encryptedTestPassphrase), []byte("the losing passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	if replaced, err := store.ReplaceBackupPrivateKeyContext(ctx, i.jobID, i.userID, keys.KeyPair.Private, stale.Private); err != nil || replaced {
		t.Errorf("replace a stale key = (%v, %v), want (false, nil)", replaced, err)
	}
	if err := i.testPassphrase(i.userID, "the winning passphrase"); err != nil {
		t.Error(err)
	}

	const stranger = "00000000-0000-0000-0000-000000000009"
	if err := i.changePassphrase(stranger, "the winning passphrase", "a stranger's passphrase"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("change by another user = %v, want sql.ErrNoRows", err)
	}
	current, err := store.GetBackupKeysContext(ctx, i.jobID, i.userID)
	if err != nil {
		t.Fatal(err)
	}
	assertRefused := func(when, userID string) {
		t.Helper()
		if replaced, err := store.ReplaceBackupPrivateKeyContext(ctx, i.jobID, userID, current.KeyPair.Private, stale.Private); err != nil || replaced {
			t.Errorf("replace %s = (%v, %v), want (false, nil)", when, replaced, err)
		}
	}
	assertRefused("by another user", stranger)
	if started, err := store.RequestBackupRepositoryDeletionContext(ctx, i.jobID, i.userID); err != nil || !started {
		t.Fatalf("request deletion = (%v, %v)", started, err)
	}
	assertRefused("during deletion", i.userID)
	if err := i.testPassphrase(i.userID, "the winning passphrase"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("test during deletion = %v, want sql.ErrNoRows", err)
	}
}

func TestPassphraseOperationsNeedAnEncryptedBackup(t *testing.T) {
	i := newRestoreTestInstallation(t, 1)
	if err := i.testPassphrase(i.userID, encryptedTestPassphrase); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("test = %v, want ErrNotEncrypted", err)
	}
	if err := i.changePassphrase(i.userID, encryptedTestPassphrase, "a different passphrase"); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("change = %v, want ErrNotEncrypted", err)
	}
}
