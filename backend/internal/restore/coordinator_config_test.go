package restore

import (
	"context"
	"testing"
	"time"

	"backend/internal/coordcfg"
)

type stubLocker struct{}

func (stubLocker) TryClaimOAuthLock(context.Context, string, string, string, time.Duration) (string, bool, error) {
	return "", true, nil
}
func (stubLocker) ReleaseOAuthLock(context.Context, string, string, string, string) error { return nil }

func validRestoreConfig() Config {
	return Config{
		Common: coordcfg.Common{EncryptionKey: "key", WorkerID: "worker-1", OAuthLocker: stubLocker{}},
		Store:  &stubStore{},
	}
}

func TestNewCoordinatorCarriesWorkerIdentityAndLocker(t *testing.T) {
	locker := stubLocker{}
	cfg := validRestoreConfig()
	cfg.OAuthLocker = locker
	coordinator, err := NewCoordinator(cfg)
	if err != nil {
		t.Fatalf("NewCoordinator() error = %v", err)
	}
	if coordinator.workerID != "worker-1" || coordinator.oauthLocker != locker {
		t.Fatalf("workerID = %q, locker = %v; want configured values", coordinator.workerID, coordinator.oauthLocker)
	}
}

func TestNewCoordinatorDefaultsBlankWorkerID(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		cfg := validRestoreConfig()
		cfg.WorkerID = blank
		coordinator, err := NewCoordinator(cfg)
		if err != nil {
			t.Fatalf("NewCoordinator(%q) error = %v", blank, err)
		}
		if coordinator.workerID != "restore-worker" {
			t.Errorf("workerID for %q = %q, want restore-worker", blank, coordinator.workerID)
		}
	}
}

func TestNewCoordinatorRejectsMissingDependencies(t *testing.T) {
	cfgNoStore := validRestoreConfig()
	cfgNoStore.Store = nil
	if _, err := NewCoordinator(cfgNoStore); err == nil {
		t.Error("NewCoordinator(nil store) succeeded")
	}
	cfg := validRestoreConfig()
	cfg.EncryptionKey = ""
	if _, err := NewCoordinator(cfg); err == nil {
		t.Error("NewCoordinator(empty encryption key) succeeded")
	}
	cfg = validRestoreConfig()
	cfg.OAuthLocker = nil
	if _, err := NewCoordinator(cfg); err == nil {
		t.Error("NewCoordinator(nil OAuth locker) succeeded")
	}
}
