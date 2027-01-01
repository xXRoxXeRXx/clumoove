package jobrules

import (
	"slices"

	"backend/internal/db"
	"backend/internal/storage"
)

const defaultSyncIntervalMinutes = 15

var syncIntervalsMinutes = []int{5, 15, 30, 60, 360, 1440}

// SyncScope holds the settings that decide what a sync job transfers and how.
type SyncScope struct {
	// SelectedPaths lists the synchronized source paths. An empty list means the
	// whole source root.
	SelectedPaths    []string
	TargetDir        string
	Direction        string
	ConflictStrategy string
}

// Sync holds the settings of a new sync job.
type Sync struct {
	Source, Target Endpoint
	SyncScope
	IntervalMinutes    int
	Threads            int
	BandwidthLimitMbps int
}

// NewSync validates a new sync job and returns it with defaults applied.
// Omitted paths select the whole source root.
func NewSync(s Sync) (Sync, error) {
	if err := checkSyncProviders(s.Source, s.Target); err != nil {
		return Sync{}, err
	}
	if err := checkRefreshTokens(s.Source, s.Target); err != nil {
		return Sync{}, err
	}

	if s.SelectedPaths == nil {
		s.SelectedPaths = []string{}
	}
	s.Direction = orDefault(s.Direction, "one_way")
	s.ConflictStrategy = orDefault(s.ConflictStrategy, "OVERWRITE")
	var err error
	if s.SyncScope, err = checkSyncScope(s.SyncScope); err != nil {
		return Sync{}, err
	}

	s.IntervalMinutes = orDefault(s.IntervalMinutes, defaultSyncIntervalMinutes)
	if !slices.Contains(syncIntervalsMinutes, s.IntervalMinutes) {
		return Sync{}, ErrSyncIntervalInvalid
	}
	if s.Threads, err = ThreadsOrDefault(s.Threads); err != nil {
		return Sync{}, err
	}
	if err := CheckBandwidth(s.BandwidthLimitMbps); err != nil {
		return Sync{}, err
	}
	return s, nil
}

// EditSyncScope validates a new scope for an existing sync job between the two
// providers. An empty direction or conflict strategy keeps the stored value.
// Missing (nil) paths are rejected, so that an incomplete request cannot widen
// the scope to the whole source root.
func EditSyncScope(sourceProvider, targetProvider string, scope SyncScope) (SyncScope, error) {
	if err := checkSyncProviders(Endpoint{Provider: sourceProvider}, Endpoint{Provider: targetProvider}); err != nil {
		return SyncScope{}, err
	}
	if scope.SelectedPaths == nil {
		return SyncScope{}, ErrNoSourcePaths
	}
	return checkSyncScope(scope)
}

// CheckSyncInterval validates a new interval for an existing sync job. The
// current interval is always accepted, because older jobs may have one that is
// no longer offered.
func CheckSyncInterval(minutes, current int) error {
	if minutes > 0 && minutes == current {
		return nil
	}
	if !slices.Contains(syncIntervalsMinutes, minutes) {
		return ErrSyncIntervalInvalid
	}
	return nil
}

func checkSyncProviders(source, target Endpoint) error {
	unsupported := ErrProviderUnsupported
	if source.Provider == "immich" || target.Provider == "immich" {
		unsupported = ErrImmichSyncUnsupported
	}
	return checkProviders(source, target, storage.JobKindSync, unsupported)
}

// checkSyncScope skips an empty direction or conflict strategy.
func checkSyncScope(scope SyncScope) (SyncScope, error) {
	switch scope.Direction {
	case "", "one_way", "two_way":
	default:
		return SyncScope{}, ErrSyncDirectionInvalid
	}
	if scope.ConflictStrategy != "" && !db.ValidConflictStrategy(scope.ConflictStrategy) {
		return SyncScope{}, ErrConflictStrategyInvalid
	}
	scope.TargetDir = orDefault(scope.TargetDir, defaultTargetDir)
	return scope, nil
}
