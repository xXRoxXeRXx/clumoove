package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/storage"

	"github.com/google/uuid"
)

func (i *restoreTestInstallation) repositoryID() (id string) {
	i.t.Helper()
	i.scan(`SELECT repository_id FROM backup_jobs WHERE id = $1`, []any{i.jobID}, &id)
	return id
}

// catalogs returns the paths of the catalog copies, newest first.
func (i *restoreTestInstallation) catalogs() []string {
	var copies []string
	for name := range i.repository.files {
		if strings.HasSuffix(name, ".catalog") {
			copies = append(copies, name)
		}
	}
	slices.Sort(copies)
	slices.Reverse(copies)
	return copies
}

func (i *restoreTestInstallation) packs() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(i.repository.files)), func(name string) bool { return !strings.HasSuffix(name, ".pack") })
}

// newInstallationFor returns another installation, with its own database and
// secret, that can reach the target of i and knows nothing else about it.
func (i *restoreTestInstallation) newInstallationFor(t *testing.T) *restoreTestInstallation {
	other := newRestoreTestInstallation(t, 1)
	other.exec(`DELETE FROM backup_jobs`)
	other.secret = "the secret of another installation, 32+"
	other.jobID, other.repository, other.source = "", i.repository, i.source
	return other
}

func (i *restoreTestInstallation) requestImport(repositoryID, passphrase string) error {
	i.t.Helper()
	ctx := context.Background()
	keys, copies, err := PrepareImport(ctx, i.repository, backuprepo.NewDerivationLimiter(1, 0), i.secret, "/backup", repositoryID, []byte(passphrase))
	if err != nil {
		return err
	}
	target := db.BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://target.example.test", PasswordEncrypted: i.password()}
	i.scan(`SELECT id FROM connection_profiles WHERE name = 'target'`, nil, &target.ProfileID)
	id, err := db.NewBackupAPIStore(i.DB).CreateBackupImportContext(ctx, db.CreateBackupImportParams{
		UserID: i.userID, Target: target, TargetDir: "/backup", RepositoryID: repositoryID, KeyPair: keys, Copies: copies,
	})
	if err == nil {
		i.jobID = id
	}
	return err
}

func (i *restoreTestInstallation) mustImport(repositoryID, passphrase string) {
	i.t.Helper()
	if err := i.requestImport(repositoryID, passphrase); err != nil {
		i.t.Fatalf("import: %v", err)
	}
	i.maintain()
	i.assertImport("IMPORTED", "")
}

func (i *restoreTestInstallation) assertImport(wantStatus, wantCode string) {
	i.t.Helper()
	var status, code string
	var keysLeft bool
	i.scan(`SELECT status, COALESCE(error_code, ''), import_copies IS NOT NULL FROM backup_jobs WHERE id = $1`, []any{i.jobID}, &status, &code, &keysLeft)
	if status != wantStatus || code != wantCode || keysLeft {
		i.t.Fatalf("import = (%s, %q, catalog keys left %v), want (%s, %q)", status, code, keysLeft, wantStatus, wantCode)
	}
}

func (i *restoreTestInstallation) restoreAndCompare(passphrase string, names ...string) {
	i.t.Helper()
	runID, err := i.start(i.preview(names...), passphrase)
	if err != nil {
		i.t.Fatalf("start restore: %v", err)
	}
	i.pollAll()
	i.assertEnded(runID, "COMPLETED", "")
	for _, name := range names {
		i.assertRestored(name)
	}
}

func TestAnotherInstallationRestoresWithOnlyTheTargetAndThePassphrase(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("quarterly-merger.bin", append(bytes.Repeat([]byte("a"), backuprepo.BlockSize), "a second block"...))
	i.backUp("empty.txt", nil)
	i.maintain()
	repositoryID := i.repositoryID()
	if len(i.catalogs()) == 0 {
		t.Fatal("no catalog copy at the target")
	}
	for name, content := range i.repository.files {
		if bytes.Contains(content, []byte("merger")) || bytes.Contains(content, []byte("a second block")) {
			t.Errorf("%s is readable", name)
		}
	}
	stored := maps.Clone(i.repository.files)
	_ = i.Close()

	other := i.newInstallationFor(t)
	found, err := FindRepositories(context.Background(), other.repository, "/backup")
	if err != nil || len(found) != 1 || found[0].ID != repositoryID || !found[0].Importable || found[0].CopiedAt == nil {
		t.Fatalf("FindRepositories() = (%+v, %v), want %s", found, err, repositoryID)
	}
	if err := other.requestImport(repositoryID, "incorrect horse battery staple"); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("import with a wrong passphrase = %v, want ErrWrongPassphrase", err)
	}
	other.mustImport(repositoryID, encryptedTestPassphrase)
	if err := other.requestImport(repositoryID, encryptedTestPassphrase); !errors.Is(err, db.ErrBackupRepositoryExists) {
		t.Errorf("second import = %v, want ErrBackupRepositoryExists", err)
	}
	var snapshots int
	other.scan(`SELECT COUNT(*) FROM backup_snapshots WHERE backup_job_id = $1`, []any{other.jobID}, &snapshots)
	if snapshots != 2 {
		t.Errorf("%d snapshots, want 2", snapshots)
	}
	other.restoreAndCompare(encryptedTestPassphrase, "quarterly-merger.bin", "empty.txt")

	// Whatever is asked of the import, it leaves the repository alone.
	ctx := context.Background()
	if err := ChangePassphrase(ctx, db.NewBackupAPIStore(other.DB), backuprepo.NewDerivationLimiter(1, 0), other.jobID, other.userID, []byte(encryptedTestPassphrase), []byte("another long passphrase")); !errors.Is(err, ErrImported) {
		t.Errorf("change of the passphrase = %v, want ErrImported", err)
	}
	if claim, err := db.NewBackupStore(other.DB).ClaimBackupJobPassContext(ctx, other.jobID, "manual", nil); err != nil || claim.Outcome != db.BackupClaimBlocked {
		t.Errorf("run of an import = (%+v, %v), want it blocked", claim, err)
	}
	for _, kind := range []string{"RETENTION", "COMPACTION"} {
		other.exec(`INSERT INTO backup_maintenance (backup_job_id, kind) VALUES ($1, $2)`, other.jobID, kind)
		other.maintain()
	}
	other.exec(`DELETE FROM restore_runs`)
	other.exec(`DELETE FROM restore_previews`)
	other.requestDeletion()
	other.maintain()
	var left int
	other.scan(`SELECT (SELECT COUNT(*) FROM backup_jobs) + (SELECT COUNT(*) FROM backup_packs) + (SELECT COUNT(*) FROM backup_data_keys)`, nil, &left)
	if left != 0 {
		t.Errorf("%d catalog rows left after deleting the import", left)
	}
	if !maps.EqualFunc(stored, other.repository.files, bytes.Equal) {
		t.Error("the import changed the target")
	}
}

func TestImportFallsBackToThePreviousCatalogCopy(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		i.backUp(name, []byte("content of "+name))
		i.maintain()
	}
	repositoryID, copies := i.repositoryID(), i.catalogs()
	if len(copies) != 2 {
		t.Fatalf("catalog copies = %v, want the last two", copies)
	}
	newest := i.repository.files[copies[0]]
	newest[len(newest)-20] ^= 1

	other := i.newInstallationFor(t)
	other.mustImport(repositoryID, encryptedTestPassphrase)
	other.restoreAndCompare(encryptedTestPassphrase, "b.txt")

	previous := i.repository.files[copies[1]]
	previous[len(previous)-20] ^= 1
	third := i.newInstallationFor(t)
	if err := third.requestImport(repositoryID, encryptedTestPassphrase); err != nil {
		t.Fatal(err)
	}
	third.maintain()
	third.assertImport("IMPORT_FAILED", codeImportDamaged)
	var rows int
	third.scan(`SELECT (SELECT COUNT(*) FROM backup_packs) + (SELECT COUNT(*) FROM backup_snapshots) + (SELECT COUNT(*) FROM backup_data_keys)`, nil, &rows)
	if rows != 0 {
		t.Errorf("a failed import left %d catalog rows", rows)
	}
}

func TestChangedPassphraseReplacesTheCatalogCopies(t *testing.T) {
	const replacement = "a different passphrase"
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("first"))
	i.maintain()
	i.backUp("b.txt", []byte("second"))
	i.maintain()
	if err := i.changePassphrase(i.userID, encryptedTestPassphrase, replacement); err != nil {
		t.Fatal(err)
	}
	i.maintain()
	if copies := i.catalogs(); len(copies) != 1 {
		t.Errorf("catalog copies = %v, want only one, for the new passphrase", copies)
	}
	other := i.newInstallationFor(t)
	if err := other.requestImport(i.repositoryID(), encryptedTestPassphrase); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("import with the old passphrase = %v, want ErrWrongPassphrase", err)
	}
	other.mustImport(i.repositoryID(), replacement)
	other.restoreAndCompare(replacement, "a.txt", "b.txt")
}

// Until a new copy is stored, the last one must stay usable.
func TestPacksAreOnlyDeletedOnceANewCatalogCopyIsStored(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
	i.backUp("old.txt", []byte("only in the first snapshot"))
	i.maintain()
	oldPack, oldCopy := i.packOf([]byte("only in the first snapshot")), i.catalogs()[0]
	i.exec(`UPDATE backup_jobs SET selected_paths = '[]' WHERE id = $1`, i.jobID)
	i.backUp("new.txt", []byte("only in the second snapshot"))

	target := &uploadHookTarget{minimalBackupTarget: *i.repository}
	for name, damage := range map[string]func([]byte) ([]byte, error){
		"failed upload":   func([]byte) ([]byte, error) { return nil, errors.New("connection lost") },
		"cut-off upload":  func(data []byte) ([]byte, error) { return data[:len(data)/2], nil },
		"modified upload": func(data []byte) ([]byte, error) { data[len(data)-1] ^= 1; return data, nil },
	} {
		target.onUpload = func(_ string, data []byte) ([]byte, error) { return damage(data) }
		i.exec(`UPDATE backup_maintenance SET next_retry_at = NULL WHERE state = 'RETRY_WAIT'`)
		i.wait(name, i.startPoll(i.catalogWorker(target)))
		if copies := i.catalogs(); len(copies) != 1 || copies[0] != oldCopy || i.repository.files[oldPack] == nil {
			t.Fatalf("%s: copies = %v, packs = %v; want the old ones", name, copies, i.packs())
		}
	}

	target.onUpload = nil
	deleted := false
	target.onDelete = func(name string) {
		if name == oldPack {
			deleted = true
			if i.catalogs()[0] == oldCopy {
				t.Error("the pack was deleted before the new copy was stored")
			}
		}
	}
	i.exec(`UPDATE backup_maintenance SET next_retry_at = NULL WHERE state = 'RETRY_WAIT'`)
	i.wait("retention", i.startPoll(i.catalogWorker(target)))
	if !deleted {
		t.Fatal("the pack of the expired snapshot was not deleted")
	}
	other := i.newInstallationFor(t)
	other.mustImport(i.repositoryID(), encryptedTestPassphrase)
	other.restoreAndCompare(encryptedTestPassphrase, "new.txt")
}

func TestExistingEncryptedBackupsGetACatalogCopy(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	for _, name := range i.catalogs() {
		delete(i.repository.files, name)
	}
	i.exec(`UPDATE backup_jobs SET catalog_copy_sequence = 0, catalog_copied_at = NULL`)
	i.exec(`DELETE FROM backup_maintenance`)

	i.maintain()

	var copied sql.NullTime
	i.scan(`SELECT catalog_copied_at FROM backup_jobs`, nil, &copied)
	if len(i.catalogs()) != 1 || !copied.Valid {
		t.Errorf("catalog copies = %v, copied at %v", i.catalogs(), copied)
	}
	// It is queued once, not on every poll.
	i.maintain()
	if copies := i.catalogs(); len(copies) != 1 {
		t.Errorf("catalog copies = %v, want no further ones", copies)
	}
}

// A database restored from an older backup counts from where it was.
func TestCatalogCopiesContinueAfterTheNewestAtTheTarget(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	ahead := path.Join(path.Dir(i.catalogs()[0]), backuprepo.CatalogName(41))
	i.repository.files[ahead] = i.repository.files[i.catalogs()[0]]
	i.backUp("b.txt", []byte("more"))
	i.maintain()
	if got := path.Base(i.catalogs()[0]); got != backuprepo.CatalogName(42) {
		t.Errorf("newest copy = %s, want %s", got, backuprepo.CatalogName(42))
	}
}

func TestUnencryptedBackupsHaveNothingToImport(t *testing.T) {
	i := newRestoreTestInstallation(t, 1)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	found, err := FindRepositories(context.Background(), i.repository, "/backup")
	if err != nil || len(found) != 1 || found[0].Importable || len(i.catalogs()) != 0 {
		t.Errorf("FindRepositories() = (%+v, %v) with copies %v", found, err, i.catalogs())
	}
	other := i.newInstallationFor(t)
	if err := other.requestImport(i.repositoryID(), encryptedTestPassphrase); !errors.Is(err, ErrNoCatalogCopy) {
		t.Errorf("import = %v, want ErrNoCatalogCopy", err)
	}
	if found, err := FindRepositories(context.Background(), &minimalBackupTarget{files: map[string][]byte{"/backup/notes.txt": nil}}, "/backup"); err != nil || len(found) != 0 {
		t.Errorf("FindRepositories() in another directory = (%+v, %v)", found, err)
	}
	if err := other.requestImport(uuid.NewString(), encryptedTestPassphrase); err == nil {
		t.Error("import of a repository that does not exist succeeded")
	}
}

// catalogWorker renews its claim at the normal pace. That of worker is so fast that
// a slow computer can lose the claim before a catalog copy is stored.
func (i *restoreTestInstallation) catalogWorker(target TargetProvider) *Coordinator {
	c := i.worker(target)
	c.maintenanceRenewal = maintenanceClaimRenewal
	return c
}

// refusingTarget refuses to delete what refuse selects.
type refusingTarget struct {
	*minimalBackupTarget
	refuse func(name string) bool
}

func (t *refusingTarget) DeleteFile(ctx context.Context, resourceType, name string) error {
	if t.refuse(name) {
		return errors.New("deletion refused")
	}
	return t.minimalBackupTarget.DeleteFile(ctx, resourceType, name)
}

func (i *restoreTestInstallation) retain(name string, target TargetProvider) {
	i.t.Helper()
	i.exec(`DELETE FROM backup_maintenance`)
	i.exec(`INSERT INTO backup_maintenance (backup_job_id, kind) VALUES ($1, 'RETENTION')`, i.jobID)
	i.wait(name, i.startPoll(i.catalogWorker(target)))
}

func TestTargetThatRefusesDeletionsDoesNotFillUp(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	for _, name := range []string{"a.txt", "b.txt"} {
		i.backUp(name, []byte("content of "+name))
		i.maintain()
	}
	i.backUp("c.txt", []byte("content of c.txt"))
	target := &refusingTarget{i.repository, func(name string) bool { return strings.HasSuffix(name, ".catalog") }}
	for range 3 {
		i.retain("refused deletion", target)
		if copies := i.catalogs(); len(copies) != 3 {
			t.Fatalf("catalog copies = %v, want one more than before", copies)
		}
	}
	var state string
	i.scan(`SELECT state FROM backup_maintenance`, nil, &state)
	if state != "COMPLETED" {
		t.Errorf("task = %s, want COMPLETED", state)
	}
	newest := i.catalogs()[0]
	i.retain("deletion", i.repository)
	if copies := i.catalogs(); len(copies) != 2 || copies[0] != newest {
		t.Errorf("catalog copies = %v, want the newest two up to %s", copies, newest)
	}
}

func TestOldPassphraseIsRemovedFromTheTargetEvenIfTheTaskIsLost(t *testing.T) {
	const replacement = "a different passphrase"
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	old := i.catalogs()[0]
	if err := i.changePassphrase(i.userID, encryptedTestPassphrase, replacement); err != nil {
		t.Fatal(err)
	}
	i.exec(`DELETE FROM backup_maintenance`)

	outdated := func() (outdated bool) {
		t.Helper()
		i.scan(`SELECT catalog_copy_outdated_at IS NOT NULL FROM backup_jobs`, nil, &outdated)
		return outdated
	}
	target := &refusingTarget{i.repository, func(name string) bool { return name == old }}
	i.wait("refused deletion", i.startPoll(i.catalogWorker(target)))
	if copies := i.catalogs(); len(copies) != 2 || !outdated() {
		t.Fatalf("catalog copies = %v, outdated = %v; want a new one and the job still marked", copies, outdated())
	}
	i.maintain()
	if len(i.catalogs()) != 2 {
		t.Error("the deletion was tried again at once")
	}
	i.exec(`UPDATE backup_maintenance SET finished_at = finished_at - INTERVAL '2 days'`)
	i.maintain()
	if copies := i.catalogs(); len(copies) != 1 || copies[0] == old || outdated() {
		t.Errorf("catalog copies = %v, outdated = %v; want only the new one", copies, outdated())
	}
}

func TestDamagedCatalogHeaderIsNotAWrongPassphrase(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	for _, name := range []string{"a.txt", "b.txt"} {
		i.backUp(name, []byte("content of "+name))
		i.maintain()
	}
	header := i.repository.files[i.catalogs()[0]]
	at := bytes.Index(header, []byte(`"encrypted_private_key":"`))
	if at < 0 {
		t.Fatalf("no private key in the header %q", header[:200])
	}
	if at += len(`"encrypted_private_key":"`); header[at] == 'A' {
		header[at] = 'B'
	} else {
		header[at] = 'A'
	}
	other := i.newInstallationFor(t)
	other.mustImport(i.repositoryID(), encryptedTestPassphrase)
	other.restoreAndCompare(encryptedTestPassphrase, "a.txt")
}

// unreachableTarget has no directory that could be listed.
type unreachableTarget struct{ *minimalBackupTarget }

func (unreachableTarget) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, errors.New("directory not found")
}

func TestFailedFirstRunNeedsNoCatalogCopy(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.exec(`UPDATE backup_jobs SET last_run_at = CURRENT_TIMESTAMP, last_run_status = 'FAILED'`)
	i.retain("retention", unreachableTarget{i.repository})
	var state string
	i.scan(`SELECT state FROM backup_maintenance`, nil, &state)
	if state != "COMPLETED" {
		t.Errorf("task = %s, want COMPLETED", state)
	}
}

// relativeTarget lists paths without the leading slash, as local storage does.
type relativeTarget struct{ *minimalBackupTarget }

func (t relativeTarget) GetDirectoryListing(ctx context.Context, resourceType, dir string) ([]storage.CloudResource, error) {
	entries, err := t.minimalBackupTarget.GetDirectoryListing(ctx, resourceType, dir)
	for i := range entries {
		entries[i].Path = strings.TrimPrefix(entries[i].Path, "/")
	}
	return entries, err
}

func TestRepositoriesAreFoundInListingsWithRelativePaths(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	found, err := FindRepositories(context.Background(), relativeTarget{i.repository}, "/backup")
	if err != nil || len(found) != 1 || !found[0].Importable || found[0].CopiedAt == nil {
		t.Errorf("FindRepositories() = (%+v, %v), want an importable one", found, err)
	}
	i.retain("retention", relativeTarget{i.repository})
	if copies := i.catalogs(); len(copies) != 1 {
		t.Errorf("catalog copies = %v, want the existing one to be recognized", copies)
	}
}

func TestImportNamesTheReasonOfItsFailure(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	repositoryID := i.repositoryID()

	t.Run("copies replaced meanwhile", func(t *testing.T) {
		other := i.newInstallationFor(t)
		if err := other.requestImport(repositoryID, encryptedTestPassphrase); err != nil {
			t.Fatal(err)
		}
		other.repository = &minimalBackupTarget{files: map[string][]byte{}}
		other.maintain()
		other.assertImport("IMPORT_FAILED", codeImportOutdated)
	})
	t.Run("worker crashes", func(t *testing.T) {
		other := i.newInstallationFor(t)
		if err := other.requestImport(repositoryID, encryptedTestPassphrase); err != nil {
			t.Fatal(err)
		}
		other.exec(`UPDATE backup_maintenance SET coordinator_generation = $1`, maxImportAttempts)
		other.maintain()
		other.assertImport("IMPORT_FAILED", codeImportFailed)
	})
	t.Run("too large", func(t *testing.T) {
		other := i.newInstallationFor(t)
		other.mustImport(repositoryID, encryptedTestPassphrase)
		other.exec(`UPDATE backup_jobs SET import_size = $1, repository_id = gen_random_uuid(), repository_root = repository_root || '-other'`, int64(db.BackupCatalogSizeLimit))
		if err := other.requestImport(repositoryID, encryptedTestPassphrase); err != nil {
			t.Fatal(err)
		}
		other.maintain()
		other.assertImport("IMPORT_FAILED", codeImportTooLarge)
	})
}
