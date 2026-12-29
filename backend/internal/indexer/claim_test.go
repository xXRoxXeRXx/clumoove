package indexer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/storage"
)

// claimStore panics on every write that a worker without a claim must not make.
type claimStore struct {
	MigrationStore
	renewals int
	renew    func() (bool, error)
}

func (*claimStore) GetMigration(string) (*db.Migration, error) {
	return &db.Migration{ID: "mig-1", Status: "INDEXING", DiscoveryGeneration: 1, SourceProvider: "nextcloud", TargetProvider: "nextcloud", SelectedPaths: db.StringArray{"/root", "/other"}}, nil
}
func (*claimStore) MigrationIndexedTaskKeys(string) (map[string]bool, error) {
	return map[string]bool{}, nil
}
func (*claimStore) CreateMigrationTaskWhileIndexingClaim(*db.Task, int64) (string, error) {
	return "task", nil
}
func (s *claimStore) RenewMigrationIndexingLease(context.Context, string, int64, time.Duration) (bool, error) {
	if s.renewals++; s.renewals == 1 {
		return true, nil // the claim before the traversal
	}
	return s.renew()
}

type stalledSource struct{ stopped time.Duration }

func (*stalledSource) Close() error                          { return nil }
func (*stalledSource) Connect(context.Context) (bool, error) { return true, nil }
func (*stalledSource) InspectResource(ctx context.Context, _, path string) (storage.CloudResource, error) {
	return storage.CloudResource{Path: path, IsDir: true}, ctx.Err()
}
func (s *stalledSource) GetDirectoryListing(ctx context.Context, _, _ string) ([]storage.CloudResource, error) {
	start := time.Now()
	<-ctx.Done()
	s.stopped = time.Since(start)
	return nil, ctx.Err()
}

func TestIndexingSurvivesASingleFailedRenewal(t *testing.T) {
	for _, timeout := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			lease, renewal := indexingLeaseSettings(timeout)
			failed := false
			c := claim.Hold(t.Context(), claim.Config{Lease: lease, Interval: renewal, Renew: func(context.Context) (bool, error) {
				if !failed {
					failed = true
					time.Sleep(time.Second)
					return false, errors.New("database hiccup")
				}
				return true, nil
			}})
			defer c.Release()
			time.Sleep(lease)
			if c.Context().Err() != nil {
				t.Errorf("timeout %v: %v", timeout, context.Cause(c.Context()))
			}
			// Real timers are late, so the limit must not be met exactly.
			if slack := lease*3/4 - 2*renewal; slack < 15*time.Second {
				t.Errorf("timeout %v: only %v left for a second renewal", timeout, slack)
			}
		})
	}
}

func TestIndexingWithoutAClaimLeavesTheMigrationToRecovery(t *testing.T) {
	const timeout = time.Hour
	lease, renewal := indexingLeaseSettings(timeout)
	for name, tc := range map[string]struct {
		renew func() (bool, error)
		limit time.Duration
	}{
		"taken over":        {func() (bool, error) { return false, nil }, renewal},
		"renewals all fail": {func() (bool, error) { return false, errors.New("database down") }, lease},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, source := &claimStore{renew: tc.renew}, &stalledSource{}
				idx, err := NewIndexer(Config{Migrations: store, Timeout: timeout, EncryptionKey: "test-key",
					SourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (IndexSource, error) {
						return source, nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				idx.Start(t.Context(), "mig-1")
				if source.stopped == 0 || source.stopped > tc.limit {
					t.Errorf("the traversal stopped after %v, want at most %v", source.stopped, tc.limit)
				}
			})
		})
	}
}
