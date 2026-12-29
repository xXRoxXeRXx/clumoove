package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/restore"
)

// checkStore records what a repository check does with its targets.
type checkStore struct {
	targets    []db.BackupVerifyTarget
	cancelling bool
	unfinished bool

	released, checked, damaged, advanced []string
	processed                            int64
	finished                             bool
}

func (s *checkStore) SnapshotBackupVerifyTargetsContext(context.Context, db.Lease, string) error {
	return nil
}
func (s *checkStore) ClaimNextBackupVerifyTargetContext(context.Context, string, string) (*db.BackupVerifyTarget, error) {
	if len(s.targets) == 0 {
		return nil, nil
	}
	target := s.targets[0]
	s.targets = s.targets[1:]
	return &target, nil
}
func (s *checkStore) ReleaseBackupVerifyTargetClaimContext(_ context.Context, lease db.Lease) error {
	s.released = append(s.released, lease.ID)
	return nil
}
func (s *checkStore) CompleteBackupVerifyTargetContext(_ context.Context, _ db.Lease, exists bool, want, got int64) (string, error) {
	if !exists {
		return "MISSING", nil
	}
	if want != got {
		return "DAMAGED", nil
	}
	return "COMPLETED", nil
}
func (s *checkStore) MarkBackupVerifyTargetReadContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *checkStore) MarkBackupVerifyTargetDamagedContext(context.Context, db.Lease) error {
	return nil
}
func (s *checkStore) AdvanceBackupVerifyCursorContext(_ context.Context, _ db.Lease, id string) error {
	s.advanced = append(s.advanced, id)
	return nil
}
func (s *checkStore) AddBackupVerifyProcessedBytesContext(_ context.Context, _ db.Lease, bytes int64) error {
	s.processed += bytes
	return nil
}
func (s *checkStore) CompleteBackupVerifyContext(context.Context, db.Lease) (bool, error) {
	s.finished = !s.unfinished
	return s.finished, nil
}
func (s *checkStore) IsBackupMaintenanceCancellingContext(context.Context, string) (bool, error) {
	return s.cancelling, nil
}
func (s *checkStore) MarkBackupPacksCheckedContext(_ context.Context, _ string, ids []string) error {
	s.checked = append(s.checked, ids...)
	return nil
}
func (s *checkStore) MarkBackupPackDamagedContext(_ context.Context, _, id string) error {
	s.damaged = append(s.damaged, id)
	return nil
}

func checkTarget(pack db.BackupPack) db.BackupVerifyTarget {
	return db.BackupVerifyTarget{ID: "check-" + pack.ID, PackID: sql.NullString{String: pack.ID, Valid: true}, RemotePath: pack.RemotePath, SHA256: pack.SHA256, SizeBytes: pack.SizeBytes, ClaimEpoch: 1}
}

// runCheck runs a check with one reader slot and expects the slot back.
func runCheck(t *testing.T, store *checkStore, target packVerifierTarget, task db.BackupMaintenance) error {
	t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		t.Fatal(err)
	}
	format, err := backuprepo.FormatForVersion(1)
	if err != nil {
		t.Fatal(err)
	}
	result := repositoryCheck{store: store, packReaderSlots: readers, workerID: "worker-1"}.run(context.Background(), &task, "job-1", format, target)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	// With a free slot and an ended context, Acquire picks either at random.
	for attempt := 0; readers.Acquire(ended) != nil; attempt++ {
		if attempt == 100 {
			t.Fatal("the check kept its pack reader slot")
		}
	}
	return result
}

func TestCancelledRepositoryCheckReleasesItsTarget(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{}}
	store := &checkStore{cancelling: true, targets: []db.BackupVerifyTarget{checkTarget(storePack(target, "a", v1PackBytes("a")))}}

	if err := runCheck(t, store, target, newRepositoryCheckTask(db.BackupVerifyFull, 0)); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}
	if !slices.Equal(store.released, []string{"check-a"}) || len(store.advanced) != 0 || store.finished {
		t.Errorf("released=%v advanced=%v finished=%v, want only a release", store.released, store.advanced, store.finished)
	}
}

func TestBudgetedRepositoryCheckStopsReadingAtItsBudget(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{}}
	first, second := storePack(target, "a", v1PackBytes("a")), storePack(target, "b", v1PackBytes("b"))
	store := &checkStore{targets: []db.BackupVerifyTarget{checkTarget(first), checkTarget(second)}}

	if err := runCheck(t, store, target, newRepositoryCheckTask(db.BackupVerifyBudgeted, first.SizeBytes)); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}
	if !slices.Equal(store.checked, []string{"a"}) || store.processed != first.SizeBytes {
		t.Errorf("read %v with %d bytes, want only the first pack", store.checked, store.processed)
	}
	if len(store.advanced) != 2 || len(store.damaged) != 0 || !store.finished {
		t.Errorf("advanced=%v damaged=%v finished=%v, want both targets done", store.advanced, store.damaged, store.finished)
	}
}

func TestRepositoryCheckWithOpenTargetsAsksForAnotherClaim(t *testing.T) {
	store := &checkStore{unfinished: true}
	if err := runCheck(t, store, &minimalBackupTarget{}, newRepositoryCheckTask(db.BackupVerifyMetadata, 0)); !errors.Is(err, errVerifyMoreWork) {
		t.Errorf("run() = %v, want errVerifyMoreWork", err)
	}
}

// failingDownload knows its files but cannot read them.
type failingDownload struct{ *minimalBackupTarget }

func (failingDownload) StreamDownload(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("connection refused")
}

func TestFailedDownloadReleasesTheTargetWithoutDamage(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{}}
	store := &checkStore{targets: []db.BackupVerifyTarget{checkTarget(storePack(target, "a", v1PackBytes("a")))}}

	if err := runCheck(t, store, failingDownload{target}, newRepositoryCheckTask(db.BackupVerifyFull, 0)); err == nil {
		t.Fatal("run() succeeded, want the download error")
	}
	if !slices.Equal(store.released, []string{"check-a"}) || len(store.damaged) != 0 {
		t.Errorf("released=%v damaged=%v, want a release without damage", store.released, store.damaged)
	}
}

// sampleStore holds the packs of one snapshot.
type sampleStore struct {
	packs            []db.BackupPack
	markErr          error
	checked, damaged []string
}

func (s *sampleStore) ListBackupSnapshotPacksContext(context.Context, string, string) ([]db.BackupPack, error) {
	return s.packs, nil
}
func (s *sampleStore) MarkBackupPacksCheckedContext(_ context.Context, _ string, ids []string) error {
	s.checked = append(s.checked, ids...)
	return nil
}
func (s *sampleStore) MarkBackupPackDamagedContext(_ context.Context, _, id string) error {
	if s.markErr == nil {
		s.damaged = append(s.damaged, id)
	}
	return s.markErr
}

func TestSnapshotSampleCheckReportsRecordedDamage(t *testing.T) {
	for _, test := range []struct {
		name          string
		change        bool
		markErr       error
		wantChecked   string
		wantDamaged   string
		wantReports   int
		wantCheckFail bool
	}{
		{name: "intact", wantChecked: "[a]", wantDamaged: "[]"},
		{name: "changed", change: true, wantChecked: "[]", wantDamaged: "[a]", wantReports: 1, wantCheckFail: true},
		{name: "changed but not recorded", change: true, markErr: errors.New("database unavailable"), wantChecked: "[]", wantDamaged: "[]", wantCheckFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := &minimalBackupTarget{files: map[string][]byte{}}
			pack := storePack(target, "a", v1PackBytes("a"))
			if test.change {
				target.files[pack.RemotePath] = v1PackBytes("b")
			}
			format, err := backuprepo.FormatForVersion(1)
			if err != nil {
				t.Fatal(err)
			}
			store, reports := &sampleStore{packs: []db.BackupPack{pack}, markErr: test.markErr}, 0

			err = snapshotSampleCheck{store: store, onDamage: func() { reports++ }}.run(context.Background(), "job-1", "snapshot-1", format, target)

			if (err != nil) != test.wantCheckFail {
				t.Errorf("run() = %v, want failure %v", err, test.wantCheckFail)
			}
			if fmt.Sprint(store.checked) != test.wantChecked || fmt.Sprint(store.damaged) != test.wantDamaged || reports != test.wantReports {
				t.Errorf("checked=%v damaged=%v reports=%d, want %s, %s and %d", store.checked, store.damaged, reports, test.wantChecked, test.wantDamaged, test.wantReports)
			}
		})
	}
}

func TestIsRetryableVerifyReadError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "EOF is retryable", err: io.EOF, want: true},
		{name: "UnexpectedEOF is retryable", err: io.ErrUnexpectedEOF, want: true},
		{name: "Corrupt data error is permanent", err: errors.New("invalid pack checksum"), want: false},
		{name: "Nil error is not retryable", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryableVerifyReadError(tt.err); got != tt.want {
				t.Fatalf("isRetryableVerifyReadError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
