package restore

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

type previewClaimStore struct {
	fakeRestoreStore
	renew func() (bool, error)
}

func (s *previewClaimStore) RenewRestorePreviewLeaseContext(context.Context, string, int, string) (bool, error) {
	return s.renew()
}
func (*previewClaimStore) ListRestorePreviewItemsContext(context.Context, *db.RestorePreview) ([]db.RestorePreviewItem, error) {
	return nil, nil
}
func (s *previewClaimStore) CompleteRestorePreviewWithStatsFencedContext(context.Context, string, int, string, db.RestorePreviewStats) (bool, error) {
	s.note("complete-preview")
	return true, nil
}
func (s *previewClaimStore) FailRestorePreviewFencedContext(context.Context, string, int, string, string) error {
	s.note("fail-preview")
	return nil
}

// slowPreviewTarget needs ten minutes to list a directory.
type slowPreviewTarget struct{ minimalWorkflowPreviewTarget }

func (*slowPreviewTarget) GetDirectoryListing(ctx context.Context, _, _ string) ([]storage.CloudResource, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Minute):
		return nil, nil
	}
}

func TestPreviewOutcomeDependsOnItsClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		renew   func(renewal int) (bool, error)
		outcome string
	}{
		"a single renewal fails": {func(n int) (bool, error) {
			if n == 1 {
				return false, errors.New("database hiccup")
			}
			return true, nil
		}, "complete-preview"},
		"renewals all fail": {func(int) (bool, error) { return false, errors.New("database down") }, ""},
		"taken over":        {func(int) (bool, error) { return false, nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renewals := 0
				store := &previewClaimStore{renew: func() (bool, error) { renewals++; return tc.renew(renewals) }}
				store.preview = &db.RestorePreview{ID: "preview-1", TargetProvider: "local", TargetRoot: "/"}
				coord := mustNewTestCoordinator(t, Config{Store: store, PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
					return &slowPreviewTarget{}, nil
				}})
				if worked, err := coord.PollOnce(t.Context()); err != nil || !worked {
					t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
				}
				last := store.calls[len(store.calls)-1]
				if want := tc.outcome; (want == "" && last != "claim-preview") || (want != "" && last != want) {
					t.Errorf("store calls = %v, want outcome %q", store.calls, want)
				}
			})
		})
	}
}
