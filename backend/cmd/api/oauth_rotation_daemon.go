package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/queue"
)

// backgroundDaemon is a long-running loop owned by a feature module. The
// gateway composes daemons and main.go starts them under the process context.
type backgroundDaemon interface {
	Name() string
	Run(ctx context.Context)
}

// oauthRotationDaemon owns proactive OAuth refresh-token rotation for active
// migrations, sync jobs, and restore runs.
type oauthRotationDaemon struct {
	db               *sql.DB
	migrations       db.MigrationStore
	syncs            db.SyncStore
	restores         db.RestoreStore
	queue            *queue.Queue
	encryptionKey    string
	cache            *oauth.RotationCache
	oauthCredentials *oauth.CredentialSource
}

func (d *oauthRotationDaemon) Name() string { return "oauth_rotation" }

// failMigrationAfterRefreshFailure marks a migration FAILED only if it is still
// in flight; a migration the user cancelled or that already finished keeps its
// status. Failing to record the outcome is logged, not retried, because the next
// rotation tick re-evaluates the job.
func (d *oauthRotationDaemon) failMigrationAfterRefreshFailure(ctx context.Context, migrationID, provider string) {
	errMsg := fmt.Sprintf("OAuth token refresh failed (%s)", provider)
	if _, err := d.migrations.TransitionMigration(ctx, migrationID, db.MigrationEventFail, &errMsg); err != nil {
		oauthRotationLogger(ctx).ErrorContext(ctx, "oauth_rotation_mark_failed_error", slog.String("job_type", "migration"), slog.String("job_id", migrationID), observability.Error(err))
	}
}

// failSyncJobAfterRefreshFailure is the sync-job counterpart of
// failMigrationAfterRefreshFailure.
func (d *oauthRotationDaemon) failSyncJobAfterRefreshFailure(ctx context.Context, syncJobID, provider string) {
	errMsg := fmt.Sprintf("OAuth token refresh failed (%s)", provider)
	if _, err := d.syncs.FailSyncJobIfActive(ctx, syncJobID, errMsg); err != nil {
		oauthRotationLogger(ctx).ErrorContext(ctx, "oauth_rotation_mark_failed_error", slog.String("job_type", "sync"), slog.String("job_id", syncJobID), observability.Error(err))
	}
}

func (d *oauthRotationDaemon) Run(ctx context.Context) {
	logger := oauthRotationLogger(ctx)
	logger.InfoContext(ctx, "oauth_rotation_daemon_started")
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.InfoContext(ctx, "oauth_rotation_daemon_stopped")
			return
		case <-ticker.C:
			d.rotateExpiringOAuthTokens(ctx)
		}
	}
}

func oauthRotationLogger(ctx context.Context) *slog.Logger {
	return observability.Logger(ctx).With(slog.String("component", "oauth_rotation"))
}

// isOAuthRotationAlreadyResolved detects whether a concurrent worker has already
// persisted a new refresh token in the database, meaning that an invalid_grant /
// rejected refresh token was caused by rotation race rather than real revocation.
func isOAuthRotationAlreadyResolved(currentRefreshEnc, freshRefreshEnc string) bool {
	return freshRefreshEnc != "" && freshRefreshEnc != currentRefreshEnc
}

func (d *oauthRotationDaemon) rotateExpiringOAuthTokens(ctx context.Context) {
	logger := oauthRotationLogger(ctx)
	expiringMig, err := d.migrations.GetExpiringOAuthMigrations()
	if err != nil {
		logger.ErrorContext(ctx, "oauth_rotation_scan_failed", slog.String("job_type", "migration"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
	}

	expiringSync, errSync := d.syncs.GetExpiringOAuthSyncJobs()
	if errSync != nil {
		logger.ErrorContext(ctx, "oauth_rotation_scan_failed", slog.String("job_type", "sync"), observability.Error(errSync), slog.String("error_kind", observability.ErrorKind(errSync)))
	}

	expiringRestore, errRestore := d.restores.GetExpiringOAuthRestoreRuns()
	if errRestore != nil {
		logger.ErrorContext(ctx, "oauth_rotation_scan_failed", slog.String("job_type", "restore"), observability.Error(errRestore), slog.String("error_kind", observability.ErrorKind(errRestore)))
	}

	if err == nil {
		for _, entry := range expiringMig {
			entry := entry
			d.rotateExpiringOAuthJob(ctx, logger, expiringOAuthJobSpec{
				jobType:  "migration",
				jobID:    entry.MigrationID,
				role:     entry.Role,
				provider: entry.Provider,
				load: func(loadCtx context.Context) (rotationSnapshot, error) {
					mig, err := d.migrations.GetMigrationContext(loadCtx, entry.MigrationID)
					if err != nil {
						return rotationSnapshot{}, err
					}
					return rotationSnapshot{
						userID: mig.UserID.String,
						token:  oauth.MigrationToken(mig, entry.Role),
						active: mig.Status == "RUNNING" || mig.Status == "INDEXING" || mig.Status == "WAITING_RATE_LIMIT",
						status: mig.Status,
					}, nil
				},
				sink: d.migrations.TokenSink(entry.MigrationID, entry.Role),
				markFailed: func() {
					d.failMigrationAfterRefreshFailure(ctx, entry.MigrationID, entry.Provider)
				},
			})
		}
	}

	if errSync == nil {
		for _, entry := range expiringSync {
			entry := entry
			d.rotateExpiringOAuthJob(ctx, logger, expiringOAuthJobSpec{
				jobType:  "sync",
				jobID:    entry.SyncJobID,
				role:     entry.Role,
				provider: entry.Provider,
				load: func(loadCtx context.Context) (rotationSnapshot, error) {
					job, err := d.syncs.GetSyncJobContext(loadCtx, entry.SyncJobID)
					if err != nil {
						return rotationSnapshot{}, err
					}
					return rotationSnapshot{
						userID: job.UserID,
						token:  oauth.SyncJobToken(job, entry.Role),
						active: job.Status == "RUNNING" || job.Status == "ACTIVE",
						status: job.Status,
					}, nil
				},
				sink: d.syncs.SyncJobTokenSink(entry.SyncJobID, entry.Role),
				markFailed: func() {
					d.failSyncJobAfterRefreshFailure(ctx, entry.SyncJobID, entry.Provider)
				},
			})
		}
	}

	if errRestore == nil {
		for _, entry := range expiringRestore {
			entry := entry
			d.rotateExpiringOAuthJob(ctx, logger, expiringOAuthJobSpec{
				jobType:  "restore",
				jobID:    entry.RestoreRunID,
				role:     "target",
				provider: entry.Provider,
				load: func(loadCtx context.Context) (rotationSnapshot, error) {
					access, refresh, expiresAt, err := d.restores.GetRestoreRunCredentialSnapshotContext(loadCtx, entry.RestoreRunID)
					return rotationSnapshot{
						userID: entry.UserID,
						token:  oauth.StoredToken{Access: access, Refresh: refresh, ExpiresAt: expiresAt},
						active: true,
					}, err
				},
				sink: d.restores.RestoreRunTokenSink(entry.RestoreRunID),
			})
		}
	}

	// Reconcile dormant Redis rotation backups after active token refreshes so
	// large backlogs or slow DB writes never delay active OAuth jobs.
	if d.queue != nil {
		repairCtx, cancelRepair := context.WithTimeout(ctx, 5*time.Second)
		repaired, repairErr := oauth.RepairRotationBackups(repairCtx, d.db, d.queue)
		cancelRepair()
		if repairErr != nil {
			logger.ErrorContext(ctx, "oauth_rotation_backup_repair_failed", observability.Error(repairErr), slog.String("error_kind", observability.ErrorKind(repairErr)))
		} else if repaired > 0 {
			logger.InfoContext(ctx, "oauth_rotation_backups_repaired", slog.Int("repaired_count", repaired))
		}
	}
}

// daemonRotationMargin is how long before expiry the daemon rotates a token.
// It exceeds the margin of the workers, so they rarely have to refresh inline,
// while a token a worker has just renewed is left alone.
const daemonRotationMargin = 5 * time.Minute

// errRotationJobInactive stops the rotation for a job that no longer runs.
var errRotationJobInactive = errors.New("job is not active")

type rotationSnapshot struct {
	userID string
	token  oauth.StoredToken
	active bool
	status string
}

type expiringOAuthJobSpec struct {
	jobType    string
	jobID      string
	role       string
	provider   string
	load       func(ctx context.Context) (rotationSnapshot, error)
	sink       db.OAuthTokenSink
	markFailed func()
}

// refresher binds the daemon's shared rotation infrastructure. The queue is the
// distributed token locker when present.
func (d *oauthRotationDaemon) refresher() *oauth.Refresher {
	return oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   d.oauthCredentials,
		DB:            d.db,
		Cache:         d.cache,
		Locker:        d.queue,
		EncryptionKey: d.encryptionKey,
	})
}

func (d *oauthRotationDaemon) rotateExpiringOAuthJob(ctx context.Context, logger *slog.Logger, spec expiringOAuthJobSpec) {
	logger = logger.With(slog.String("job_type", spec.jobType), slog.String("job_id", spec.jobID), slog.String("role", spec.role))
	snapshot, err := spec.load(ctx)
	if err != nil {
		logger.ErrorContext(ctx, "oauth_rotation_fetch_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		return
	}
	notActive := func() {
		logger.DebugContext(ctx, fmt.Sprintf("oauth_rotation_%s_not_active", spec.jobType), slog.String("status", snapshot.status))
	}
	if !snapshot.active {
		notActive()
		return
	}

	fresh, err := d.refresher().EnsureFresh(ctx, oauth.TokenOwner{
		UserID:   snapshot.userID,
		Provider: spec.provider,
		Label:    spec.jobType + " " + spec.jobID + " " + spec.role,
		Current:  snapshot.token,
		Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
			latest, err := spec.load(loadCtx)
			if err != nil {
				return oauth.StoredToken{}, err
			}
			snapshot = latest
			if !latest.active {
				return oauth.StoredToken{}, errRotationJobInactive
			}
			return latest.token, nil
		},
		Sink: func() db.OAuthTokenSink { return spec.sink },
	}, oauth.FreshOptions{Margin: daemonRotationMargin})
	switch {
	case errors.Is(err, errRotationJobInactive):
		notActive()
		return
	case errors.Is(err, oauth.ErrNoRefreshToken):
		return
	case errors.Is(err, db.ErrOAuthTokenConflict) && !errors.Is(err, oauth.ErrRotationPersistence):
		// The job ended or its credentials were replaced meanwhile.
		logger.InfoContext(ctx, "oauth_rotation_update_conflict")
		return
	case err != nil:
		// One event per failure, named for the stage that failed.
		event := "oauth_rotation_refresh_failed"
		switch {
		case errors.Is(err, oauth.ErrOwnerReload):
			event = "oauth_rotation_fetch_failed"
		case errors.Is(err, oauth.ErrStoredTokenDecrypt):
			event = "oauth_rotation_decrypt_failed"
		case errors.Is(err, oauth.ErrRotatedTokenEncrypt):
			event = "oauth_rotation_encrypt_failed"
		case errors.Is(err, oauth.ErrRotatedTokenPersist):
			event = "oauth_rotation_persist_failed"
		}
		logger.ErrorContext(ctx, event, slog.String("provider", spec.provider), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		if errors.Is(err, oauth.ErrRefreshTokenInvalid) && spec.markFailed != nil {
			if latest, lerr := spec.load(ctx); lerr == nil && isOAuthRotationAlreadyResolved(snapshot.token.Refresh.String, latest.token.Refresh.String) {
				logger.InfoContext(ctx, "oauth_rotation_already_resolved")
				return
			}
			spec.markFailed()
		}
		return
	}
	switch fresh.Outcome {
	case oauth.TokenUnchanged:
		logger.DebugContext(ctx, "oauth_rotation_already_fresh")
	case oauth.TokenRotated:
		logger.InfoContext(ctx, "oauth_rotation_completed", slog.String("provider", spec.provider), slog.Time("expires_at", fresh.ExpiresAt.Time))
	}
}
