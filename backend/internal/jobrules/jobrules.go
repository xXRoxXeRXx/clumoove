// Package jobrules decides what a valid migration, sync, or backup job is. It
// holds the rules and defaults for creating and editing jobs and makes no HTTP
// or database calls: callers decode requests, check ownership, and store the
// result.
//
// Creating a job replaces an omitted (zero) setting with its default. Every
// other value outside the allowed range is rejected, never adjusted.
package jobrules

import (
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/storage"
)

// Error is a violated rule. Its value is the machine-readable code that API
// clients receive.
type Error string

func (e Error) Error() string { return string(e) }

const (
	ErrProviderUnsupported     Error = "PROVIDER_UNSUPPORTED"
	ErrRefreshTokenMissing     Error = "REFRESH_TOKEN_MISSING"
	ErrInvalidResourceType     Error = "INVALID_RESOURCE_TYPE"
	ErrNoSourcePaths           Error = "NO_SOURCE_PATHS"
	ErrFolderPathInvalid       Error = "FOLDER_PATH_INVALID"
	ErrConflictStrategyInvalid Error = "CONFLICT_STRATEGY_INVALID"
	ErrThreadsOutOfRange       Error = "THREADS_OUT_OF_RANGE"
	ErrBandwidthOutOfRange     Error = "BANDWIDTH_OUT_OF_RANGE"

	ErrImmichConflictStrategy   Error = "IMMICH_CONFLICT_STRATEGY_INVALID"
	ErrMailConflictStrategy     Error = "MAIL_CONFLICT_STRATEGY_INVALID"
	ErrMailFolderMappingInvalid Error = "MAIL_FOLDER_MAPPING_INVALID"
	ErrInvalidScheduledTime     Error = "INVALID_SCHEDULED_TIME"
	ErrScheduledTimePast      Error = "SCHEDULED_TIME_PAST"

	ErrImmichSyncUnsupported Error = "IMMICH_SYNC_UNSUPPORTED"
	ErrSyncDirectionInvalid  Error = "SYNC_DIRECTION_INVALID"
	ErrSyncIntervalInvalid   Error = "SYNC_INTERVAL_INVALID"

	ErrImmichBackupUnsupported   Error = "IMMICH_BACKUP_UNSUPPORTED"
	ErrBackupPathsInvalid        Error = "BACKUP_PATHS_INVALID"
	ErrBackupSourceTargetOverlap Error = "BACKUP_SOURCE_TARGET_OVERLAP"
	ErrBackupCronInvalid         Error = "BACKUP_CRON_INVALID"
	ErrBackupTimezoneInvalid     Error = "BACKUP_TIMEZONE_INVALID"
	ErrBackupRetentionInvalid    Error = "BACKUP_RETENTION_INVALID"
)

const (
	defaultThreads     = 8
	defaultMailThreads = 4
	maxThreads         = 16
	maxBandwidthMbps   = 1000
	defaultTargetDir   = "/"
)

// Endpoint is what the rules need to know about one side of a job.
type Endpoint struct {
	Provider        string
	URL             string
	HasRefreshToken bool
}

// CheckThreads validates an explicitly given thread count.
func CheckThreads(threads int) error {
	if threads < 1 || threads > maxThreads {
		return ErrThreadsOutOfRange
	}
	return nil
}

// ThreadsOrDefault returns the default for an omitted (zero) thread count and
// validates any other value.
func ThreadsOrDefault(threads int) (int, error) {
	threads = orDefault(threads, defaultThreads)
	return threads, CheckThreads(threads)
}

// CheckBandwidth validates a bandwidth limit in Mbps. Zero means unlimited.
func CheckBandwidth(limitMbps int) error {
	if limitMbps < 0 || limitMbps > maxBandwidthMbps {
		return ErrBandwidthOutOfRange
	}
	return nil
}

// ConflictStrategyOrDefault returns fallback for an omitted strategy and
// validates any other value.
func ConflictStrategyOrDefault(strategy, fallback string) (string, error) {
	strategy = orDefault(strategy, fallback)
	if !db.ValidConflictStrategy(strategy) {
		return "", ErrConflictStrategyInvalid
	}
	return strategy, nil
}

func checkProviders(source, target Endpoint, kind storage.JobKind, unsupported Error) error {
	if !storage.IsValidProvider(source.Provider) || !storage.IsValidProvider(target.Provider) {
		return ErrProviderUnsupported
	}
	if !storage.ProviderSupportsJob(source.Provider, kind) || !storage.ProviderSupportsJob(target.Provider, kind) {
		return unsupported
	}
	return nil
}

// checkRefreshTokens rejects OAuth endpoints without a refresh token, because
// their access token expires long before most jobs are done.
func checkRefreshTokens(endpoints ...Endpoint) error {
	for _, endpoint := range endpoints {
		if oauth.UsesOAuth(endpoint.Provider, endpoint.URL) && !endpoint.HasRefreshToken {
			return ErrRefreshTokenMissing
		}
	}
	return nil
}

func orDefault[T comparable](value, fallback T) T {
	var zero T
	if value == zero {
		return fallback
	}
	return value
}
