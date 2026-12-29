package backup

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

// copyStore holds one record, which stands for the catalog of a job.
type copyStore struct {
	keys      backuprepo.KeyPair
	record    db.BackupCatalogRecord
	last      db.BackupCatalogCopy
	recordErr error
	confirmed int
}

func (s *copyStore) GetBackupCatalogCopyContext(context.Context, string) (db.BackupCatalogCopy, bool, error) {
	return s.last, true, nil
}
func (s *copyStore) GetBackupKeysContext(context.Context, string, string) (*db.BackupKeys, error) {
	return &db.BackupKeys{KeyPair: s.keys}, nil
}
func (s *copyStore) ExportBackupCatalogContext(_ context.Context, _ string, emit func(db.BackupCatalogRecord) error) (int, error) {
	return 0, emit(s.record)
}
func (s *copyStore) RecordBackupCatalogCopyContext(_ context.Context, _ string, stored db.BackupCatalogCopy) error {
	if s.recordErr == nil {
		s.last = stored
	}
	return s.recordErr
}
func (s *copyStore) ConfirmBackupCatalogCopiesContext(context.Context, string, []byte) error {
	s.confirmed++
	return nil
}

type copyFixture struct {
	t      *testing.T
	job    *db.BackupJob
	store  *copyStore
	target *uploadHookTarget
}

func newCopyFixture(t *testing.T) *copyFixture {
	t.Helper()
	keys, err := backuprepo.GenerateKeyPair(formatTestRepositoryID, []byte(encryptedTestPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	return &copyFixture{
		t: t, job: formatTestJob(2), store: &copyStore{keys: keys},
		target: &uploadHookTarget{minimalBackupTarget: minimalBackupTarget{files: map[string][]byte{}}},
	}
}

// copyCatalog stores a copy of a catalog with one more_blocks record.
func (f *copyFixture) copyCatalog(content int) error {
	f.t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		f.t.Fatal(err)
	}
	f.store.record = db.BackupCatalogRecord{MoreBlocks: []int{content}}
	return catalogCopier{store: f.store}.run(context.Background(), f.job, format, f.target)
}

func (f *copyFixture) mustCopyCatalog(content int) {
	f.t.Helper()
	if err := f.copyCatalog(content); err != nil {
		f.t.Fatalf("store catalog copy: %v", err)
	}
}

func (f *copyFixture) assertCopies(want ...int64) {
	f.t.Helper()
	copies, err := listCatalogCopies(context.Background(), f.target, f.job.RepositoryRoot)
	if err != nil && len(f.target.files) > 0 {
		f.t.Fatal(err)
	}
	var got []int64
	for _, found := range copies {
		got = append(got, found.sequence)
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("copies at the target = %v, want %v", got, want)
	}
}

func TestCatalogCopierKeepsTheLastTwoDifferentCopies(t *testing.T) {
	f := newCopyFixture(t)
	f.mustCopyCatalog(1)
	f.mustCopyCatalog(1)
	f.assertCopies(1)
	f.mustCopyCatalog(2)
	f.mustCopyCatalog(3)
	f.assertCopies(3, 2)
	if f.store.confirmed != 4 {
		t.Errorf("copies confirmed %d times, want after each of 4 runs", f.store.confirmed)
	}
}

func TestCatalogCopierRemovesACopyThatWasStoredWrong(t *testing.T) {
	f := newCopyFixture(t)
	f.mustCopyCatalog(1)
	f.target.onUpload = func(_ string, data []byte) ([]byte, error) { return data[:len(data)-1], nil }

	if err := f.copyCatalog(2); err == nil {
		t.Fatal("a cut-off copy was accepted")
	}
	f.assertCopies(1)
	if f.store.last.Sequence != 1 {
		t.Errorf("recorded copy = %d, want 1", f.store.last.Sequence)
	}
}

func TestCatalogCopierDeletesNothingBeforeTheNewCopyIsRecorded(t *testing.T) {
	f := newCopyFixture(t)
	f.mustCopyCatalog(1)
	f.mustCopyCatalog(2)
	f.store.recordErr = errors.New("database unavailable")

	if err := f.copyCatalog(3); !errors.Is(err, f.store.recordErr) {
		t.Fatalf("run() = %v, want the database error", err)
	}
	f.assertCopies(3, 2, 1)
}

// importStore records the outcome of an import.
type importStore struct {
	copies   db.BackupImportCopies
	imported []int
	failure  string
}

func (s *importStore) GetBackupImportCopiesContext(context.Context, string) (db.BackupImportCopies, error) {
	return s.copies, nil
}
func (s *importStore) ImportBackupCatalogContext(_ context.Context, _ db.Lease, _ string, next func(*db.BackupCatalogRecord) error) error {
	var imported []int
	for {
		var record db.BackupCatalogRecord
		if err := next(&record); errors.Is(err, io.EOF) {
			s.imported = imported
			return nil
		} else if err != nil {
			return err
		}
		imported = append(imported, record.MoreBlocks...)
	}
}
func (s *importStore) FailBackupImportContext(_ context.Context, _ db.Lease, _, code string) error {
	s.failure = code
	return nil
}

func TestCatalogImport(t *testing.T) {
	const key = "test-key"
	f := newCopyFixture(t)
	f.mustCopyCatalog(1)
	f.mustCopyCatalog(2)
	_, copies, err := PrepareImport(context.Background(), f.target, backuprepo.NewDerivationLimiter(1, 0), key, f.job.TargetDir, f.job.RepositoryID, []byte(encryptedTestPassphrase))
	if err != nil || len(copies) != 2 {
		t.Fatalf("PrepareImport() = (%d copies, %v), want 2", len(copies), err)
	}
	newest := backuprepo.CatalogName(2)
	unreachable := errors.New("connection refused")

	for _, test := range []struct {
		name       string
		attempt    int
		key        string
		connectErr error
		change     func(files map[string][]byte, name string)

		want        []int
		wantFailure string
		wantRetry   bool
	}{
		{name: "newest copy", want: []int{2}},
		{name: "newest copy gone", change: func(files map[string][]byte, name string) {
			if strings.HasSuffix(name, newest) {
				delete(files, name)
			}
		}, want: []int{1}},
		{name: "newest copy cut off", change: func(files map[string][]byte, name string) {
			if strings.HasSuffix(name, newest) {
				files[name] = files[name][:len(files[name])-1]
			}
		}, want: []int{1}},
		{name: "all copies cut off", change: func(files map[string][]byte, name string) {
			files[name] = files[name][:len(files[name])-1]
		}, wantFailure: codeImportDamaged},
		{name: "all copies gone", change: func(files map[string][]byte, name string) { delete(files, name) }, wantFailure: codeImportOutdated},
		{name: "another secret", key: "another key", wantFailure: codeImportFailed},
		{name: "unreachable", connectErr: unreachable, wantRetry: true},
		{name: "unreachable for the last time", attempt: maxImportAttempts, connectErr: unreachable, wantFailure: "BACKUP_CONNECTION_FAILED"},
		{name: "abandoned", attempt: maxImportAttempts + 1, wantFailure: codeImportFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := &minimalBackupTarget{files: map[string][]byte{}}
			for name, data := range f.target.files {
				target.files[name] = data
			}
			if test.change != nil {
				for name := range f.target.files {
					test.change(target.files, name)
				}
			}
			store, reports := &importStore{copies: copies}, 0
			workflow := catalogImport{
				store: store, encryptionKey: key,
				connect: func(context.Context, *db.BackupJob) (TargetProvider, error) {
					if test.connectErr != nil {
						return nil, test.connectErr
					}
					return target, nil
				},
				onImported: func() { reports++ },
			}
			if test.key != "" {
				workflow.encryptionKey = test.key
			}

			err := workflow.run(context.Background(), &db.BackupMaintenance{CoordinatorGeneration: max(test.attempt, 1)}, f.job)

			if (err != nil) != test.wantRetry {
				t.Errorf("run() = %v, want a retry %v", err, test.wantRetry)
			}
			if !slices.Equal(store.imported, test.want) || store.failure != test.wantFailure || (reports == 1) != (test.want != nil) {
				t.Errorf("imported=%v failure=%q reports=%d, want %v and %q", store.imported, store.failure, reports, test.want, test.wantFailure)
			}
		})
	}
}

// removalStore holds the packs of an import.
type removalStore struct {
	packs   []db.BackupPack
	inUse   bool
	retried bool
	deleted bool
}

func (s *removalStore) ListBackupPacksForDeletionContext(_ context.Context, _ string, limit int) ([]db.BackupPack, error) {
	return slices.Clone(s.packs[:min(limit, len(s.packs))]), nil
}
func (s *removalStore) MarkBackupPackDeletedContext(_ context.Context, _, id string) error {
	s.packs = slices.DeleteFunc(s.packs, func(pack db.BackupPack) bool { return pack.ID == id })
	return nil
}
func (s *removalStore) RetryBackupMaintenanceContext(context.Context, db.Lease, string) error {
	s.retried = true
	return nil
}
func (s *removalStore) DeleteBackupJobAfterRepositoryCleanupContext(context.Context, string) (bool, error) {
	s.deleted = !s.inUse
	return s.deleted, nil
}

func TestImportRemoval(t *testing.T) {
	for _, test := range []struct {
		name                             string
		packs                            int
		inUse                            bool
		wantDeleted, wantRetry, wantFail bool
		wantLeft                         int
	}{
		{name: "one batch", packs: 2, wantDeleted: true},
		{name: "more than one batch", packs: 1001, wantRetry: true, wantLeft: 1},
		{name: "still in use", packs: 1, inUse: true, wantFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &removalStore{inUse: test.inUse}
			for i := range test.packs {
				store.packs = append(store.packs, db.BackupPack{ID: string(rune(0x4e00 + i))})
			}
			err := importRemoval{store: store}.run(context.Background(), &db.BackupMaintenance{}, formatTestJob(2))
			if (err != nil) != test.wantFail || store.deleted != test.wantDeleted || store.retried != test.wantRetry || len(store.packs) != test.wantLeft {
				t.Errorf("run() = %v with deleted=%v retried=%v and %d packs left", err, store.deleted, store.retried, len(store.packs))
			}
		})
	}
}
