package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

// slowVerifierProvider needs a minute to report the size of a file.
type slowVerifierProvider struct{ verifierProvider }

func (p *slowVerifierProvider) FileExists(ctx context.Context, _, _ string) (bool, int64, error) {
	select {
	case <-ctx.Done():
		return false, 0, ctx.Err()
	case <-time.After(time.Minute):
		return true, 10, nil
	}
}

func TestVerificationToleratesFailedRenewalsOnlyWhileTheLeaseLasts(t *testing.T) {
	const files = 10
	for name, tc := range map[string]struct {
		renew        func(renewal int) (bool, error)
		wantVerified int
	}{
		"every other renewal fails": {func(n int) (bool, error) {
			if n%2 == 0 {
				return false, errors.New("database hiccup")
			}
			return true, nil
		}, files},
		"all renewals fail": {func(int) (bool, error) { return false, errors.New("database down") }, 1},
		"no longer owned":   {func(int) (bool, error) { return false, nil }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renewals, verified, reconciled := 0, 0, false
				(&checksumVerifier{}).runPass(t.Context(), verificationPassConfig{
					EntityType: "Migration", EntityID: name, Threads: 1,
					TargetClient: &slowVerifierProvider{verifierProvider{verificationMode: storage.VerificationSizeOnly}},
					GetTasks: func(context.Context) ([]*db.Task, error) {
						tasks := make([]*db.Task, files)
						for i := range tasks {
							tasks[i] = &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 10}
						}
						return tasks, nil
					},
					RenewLease: func(context.Context) (bool, error) {
						if renewals++; renewals == 1 {
							return true, nil // the check before the pass
						}
						return tc.renew(renewals)
					},
					MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified++; return true, nil },
					ReconcileProgress: func() error { reconciled = true; return nil },
				})
				if verified != tc.wantVerified || reconciled != (tc.wantVerified == files) {
					t.Errorf("verified = %d, reconciled = %v, want %d files", verified, reconciled, tc.wantVerified)
				}
			})
		})
	}
}
