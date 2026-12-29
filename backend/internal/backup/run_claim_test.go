package backup

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

// runClaimStore answers the renewal of a run and records discarded drafts.
type runClaimStore struct {
	*inMemoryBoxBackupStore
	touch     func() (bool, error)
	discarded []string
	cancelled bool
}

func (s *runClaimStore) TouchBackupRunContext(context.Context, string, int, string) (bool, error) {
	return s.touch()
}

func (s *runClaimStore) DiscardBackupSnapshotDraftContext(_ context.Context, snapshotID, _, _ string) error {
	s.discarded = append(s.discarded, snapshotID)
	return nil
}

func (s *runClaimStore) FinalizeBackupRunContext(context.Context, string, int, string, string, string, int, int64, int, int64, int64, int, *string) (bool, error) {
	s.cancelled = true
	return true, nil
}

// slowPackTarget needs a while for every pack, unless its context ends.
type slowPackTarget struct {
	minimalBackupTarget
	duration time.Duration
	stopped  time.Duration
}

func (t *slowPackTarget) StreamUpload(ctx context.Context, kind, path string, stream io.Reader, size int64) error {
	if strings.Contains(path, "/packs/") {
		start := time.Now()
		select {
		case <-ctx.Done():
			t.stopped = time.Since(start)
			return ctx.Err()
		case <-time.After(t.duration):
		}
	}
	return t.minimalBackupTarget.StreamUpload(ctx, kind, path, stream, size)
}

func backUpWithClaim(t *testing.T, ctx context.Context, touch func() (bool, error)) (*runClaimStore, *slowPackTarget) {
	t.Helper()
	job := formatTestJob(1)
	job.SelectedPaths = db.StringArray{"/a.txt"}
	store := &runClaimStore{touch: touch, inMemoryBoxBackupStore: newInMemoryBoxBackupStore(job, &db.BackupRun{ID: "run-1", Generation: 1, State: "SCANNING"})}
	source := &minimalBackupSource{
		resources: map[string]storage.CloudResource{"/a.txt": {Path: "/a.txt", Size: 7, LastModified: time.Unix(1, 0)}},
		contents:  map[string][]byte{"/a.txt": []byte("content")},
	}
	target := &slowPackTarget{minimalBackupTarget: minimalBackupTarget{files: map[string][]byte{}}, duration: time.Hour}
	worker := mustNewTestCoordinator(t, Config{Store: store, ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
		return source, target, nil
	}})
	if worked, err := worker.PollOnce(ctx); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	return store, target
}

func TestBackupRunStopsUploadingWhenItsClaimIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		touch func() (bool, error)
		limit time.Duration
	}{
		"ended or taken over": {func() (bool, error) { return false, nil }, claimRenewal},
		"renewals all fail":   {func() (bool, error) { return false, errors.New("database down") }, runLease},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, target := backUpWithClaim(t, t.Context(), tc.touch)

				if target.stopped == 0 || target.stopped > tc.limit {
					t.Errorf("the upload stopped after %v, want at most %v", target.stopped, tc.limit)
				}
				if store.run.State != "RUNNING" || store.cancelled {
					t.Errorf("a worker without a claim wrote an outcome: state = %s, cancelled = %v", store.run.State, store.cancelled)
				}
				if len(store.discarded) != 1 {
					t.Errorf("discarded drafts = %v, want the one of this run", store.discarded)
				}
			})
		})
	}
}

func TestBackupRunSurvivesFailedRenewals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renewals := 0
		store, _ := backUpWithClaim(t, t.Context(), func() (bool, error) {
			if renewals++; renewals%10 != 0 {
				return false, errors.New("database hiccup")
			}
			return true, nil
		})
		if store.run.State != "COMPLETED" || len(store.discarded) != 0 {
			t.Errorf("state = %s, discarded = %v, want a completed run", store.run.State, store.discarded)
		}
	})
}

func TestBackupRunInterruptedByAShutdownIsRecordedAsCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		store, _ := backUpWithClaim(t, ctx, func() (bool, error) { return true, nil })
		if !store.cancelled || len(store.discarded) != 0 {
			t.Errorf("cancelled = %v, discarded = %v, want the outcome of a shutdown", store.cancelled, store.discarded)
		}
	})
}
