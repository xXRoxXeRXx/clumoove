package main

import (
	"context"
	"sync/atomic"

	"backend/internal/db"
	"backend/internal/providerconn"
)

func (v *checksumVerifier) verifyMigrationChecksums(ctx context.Context, migrationID string, guardAlreadyHeld bool) {
	generation, claimed, err := v.migrations.ClaimMigrationVerification(ctx, migrationID)
	if err != nil {
		workerLogf("verifier", "[VERIFIER] Cannot claim verification for migration %s: %v\n", migrationID, err)
		return
	}
	if !claimed {
		return
	}
	mig, err := v.migrations.GetMigration(migrationID)
	if err != nil {
		_ = v.migrations.ReleaseMigrationVerificationLease(context.Background(), migrationID, generation)
		return
	}
	var leaseOwned atomic.Bool
	leaseOwned.Store(true)

	targetSpec := &providerconn.Spec{
		Provider:           mig.TargetProvider,
		URL:                mig.TargetURL,
		Username:           mig.TargetUsername,
		PasswordEncrypted:  mig.TargetPasswordEncrypted,
		IgnoreDecryptError: true,
		RefreshOAuth: func(refreshCtx context.Context, currentAccess string) (string, error) {
			return v.tokenRefresher().EnsureFreshMigrationToken(refreshCtx, mig, "target", currentAccess)
		},
		MegaSessionIDEncrypted: mig.TargetMegaSessionIDEncrypted,
		MegaMasterKeyEncrypted: mig.TargetMegaMasterKeyEncrypted,
	}

	cfg := verificationPassConfig{
		GuardAlreadyHeld: guardAlreadyHeld,
		EntityType:       "Migration",
		EntityID:         migrationID,
		UserID:           mig.UserID.String,
		SourceProvider:   mig.SourceProvider,
		TargetProvider:   mig.TargetProvider,
		TargetURL:        mig.TargetURL,
		TargetUsername:   mig.TargetUsername,
		TargetSpec:       targetSpec,
		TargetDir:        mig.TargetDir,
		Threads:          mig.Threads,
		GetTasks: func(ctx context.Context) ([]*db.Task, error) {
			return v.tasks.GetUnverifiedCompletedTasks(ctx, migrationID)
		},
		MarkVerified: func(ctx context.Context, task *db.Task, targetHash string) (bool, error) {
			return v.migrations.MarkMigrationTaskChecksumVerifiedWhileVerifying(ctx, task.ID, targetHash, generation)
		},
		MarkMismatch: func(ctx context.Context, task *db.Task) (bool, error) {
			return v.migrations.MarkMigrationTaskChecksumMismatchWhileVerifying(ctx, task, generation)
		},
		ReconcileProgress: func() error {
			_, err := v.migrations.ReconcileMigrationProgressWhileVerifying(migrationID, generation)
			return err
		},
		RenewLease: func(ctx context.Context) (bool, error) {
			owned, err := v.migrations.RenewMigrationVerificationLease(ctx, migrationID, generation)
			leaseOwned.Store(owned && err == nil)
			return owned, err
		},
		CanWrite: leaseOwned.Load,
		Release: func(ctx context.Context) {
			if err := v.migrations.ReleaseMigrationVerificationLease(ctx, migrationID, generation); err != nil {
				workerLogf("verifier", "[VERIFIER] Cannot release verification lease for migration %s: %v\n", migrationID, err)
			}
		},
	}

	v.runPass(ctx, cfg)
}

func (v *checksumVerifier) verifySyncJobChecksums(ctx context.Context, syncJobID string, guardAlreadyHeld bool) {
	verificationGeneration, claimed, err := v.syncs.ClaimSyncJobVerification(ctx, syncJobID)
	if err != nil {
		workerLogf("verifier", "[VERIFIER] Cannot claim verification for sync job %s: %v", syncJobID, err)
		return
	}
	if !claimed {
		return
	}
	job, err := v.syncs.GetSyncJob(syncJobID)
	if err != nil || job.Status != "VERIFYING" {
		if releaseErr := v.syncs.ReleaseSyncJobVerificationLease(context.Background(), syncJobID, verificationGeneration); releaseErr != nil {
			workerLogf("verifier", "[VERIFIER] Cannot release verification lease for sync job %s: %v", syncJobID, releaseErr)
		}
		return
	}
	var leaseOwned atomic.Bool
	leaseOwned.Store(true)

	targetSpec := &providerconn.Spec{
		Provider:           job.TargetProvider,
		URL:                job.TargetURL,
		Username:           job.TargetUsername,
		PasswordEncrypted:  job.TargetPasswordEncrypted,
		IgnoreDecryptError: true,
		RefreshOAuth: func(refreshCtx context.Context, currentAccess string) (string, error) {
			return v.tokenRefresher().EnsureFreshSyncToken(refreshCtx, job, "target", currentAccess)
		},
		MegaSessionIDEncrypted: job.TargetMegaSessionIDEncrypted,
		MegaMasterKeyEncrypted: job.TargetMegaMasterKeyEncrypted,
	}

	cfg := verificationPassConfig{
		GuardAlreadyHeld: guardAlreadyHeld,
		EntityType:       "Sync job",
		EntityID:         syncJobID,
		UserID:           job.UserID,
		SourceProvider:   job.SourceProvider,
		TargetProvider:   job.TargetProvider,
		TargetURL:        job.TargetURL,
		TargetUsername:   job.TargetUsername,
		TargetSpec:       targetSpec,
		TargetDir:        job.TargetDir,
		GetTasks: func(ctx context.Context) ([]*db.Task, error) {
			return v.syncs.GetUnverifiedCompletedSyncTasks(ctx, syncJobID, job.RunGeneration)
		},
		MarkVerified: func(ctx context.Context, task *db.Task, targetHash string) (bool, error) {
			return v.tasks.MarkSyncTaskChecksumVerifiedWhileVerifying(ctx, task.ID, targetHash, job.RunGeneration, verificationGeneration)
		},
		MarkMismatch: func(ctx context.Context, task *db.Task) (bool, error) {
			return v.tasks.MarkSyncTaskChecksumMismatchWhileVerifying(ctx, task, job.RunGeneration, verificationGeneration)
		},
		ReconcileProgress: func() error {
			return nil
		},
		RenewLease: func(ctx context.Context) (bool, error) {
			owned, err := v.syncs.RenewSyncJobVerificationLease(ctx, syncJobID, job.RunGeneration, verificationGeneration)
			leaseOwned.Store(owned && err == nil)
			return owned, err
		},
		CanWrite: leaseOwned.Load,
		Release: func(ctx context.Context) {
			if err := v.syncs.ReleaseSyncJobVerificationLease(ctx, syncJobID, verificationGeneration); err != nil {
				workerLogf("verifier", "[VERIFIER] Cannot release verification lease for sync job %s: %v", syncJobID, err)
			}
		},
	}

	v.runPass(ctx, cfg)
}
