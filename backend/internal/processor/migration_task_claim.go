package processor

import (
	"context"
	"fmt"

	"backend/internal/db"
	"backend/internal/queue"
	"backend/internal/storage"
	"backend/internal/throttle"
)

type claimedMigrationTask struct {
	migration *db.Migration
	task      *db.Task
	throttler *throttle.MigrationThrottler
}

// claimMigrationTask rechecks the migration lifecycle after SQL dequeue and
// applies the matching fenced task transition before any provider is opened.
// handled reports that the task was deliberately requeued, skipped, or
// cancelled and therefore must not enter the transfer stage.
func (p *Processor) claimMigrationTask(ctx context.Context, payload *queue.Payload) (context.Context, *claimedMigrationTask, bool, error) {
	mig, err := p.migrations.GetMigration(payload.MigrationID)
	if err != nil {
		return ctx, nil, false, fmt.Errorf("failed to fetch migration: %w", markDatabaseError(err))
	}
	throttler, _ := p.throttlers.LoadOrStore(payload.MigrationID, throttle.NewMigrationThrottler(mig.BandwidthLimitMbps))
	migrationThrottler := throttler.(*throttle.MigrationThrottler)

	if mig.Status == "PAUSED_CONNECTION_LOSS" || mig.Status == "PAUSED" {
		if err := p.tasks.TransitionClaimedTask(ctx, payload.Lease(), "PENDING"); err != nil {
			processorLogf("[Worker %s] Failed to requeue paused task %s: %v", p.workerID, payload.TaskID, err)
		}
		return ctx, nil, true, nil
	}

	ctx = storage.WithLocalUserScope(ctx, mig.UserID.String)
	if mig.Status == "COMPLETED" || mig.Status == "COMPLETED_WITH_ERRORS" || mig.Status == "FAILED" {
		if err := p.tasks.TransitionClaimedTask(ctx, payload.Lease(), "SKIPPED"); err != nil {
			processorLogf("[Worker %s] Failed to skip terminal migration task %s: %v", p.workerID, payload.TaskID, err)
		}
		return ctx, nil, true, nil
	}
	if mig.Status == "CANCELLED" {
		if err := p.tasks.TransitionClaimedTask(ctx, payload.Lease(), "CANCELLED"); err != nil {
			processorLogf("[Worker %s] Failed to cancel task %s: %v", p.workerID, payload.TaskID, err)
		}
		return ctx, nil, true, nil
	}
	if mig.Status != "RUNNING" && mig.Status != "INDEXING" {
		if err := p.tasks.TransitionClaimedTask(ctx, payload.Lease(), "PENDING"); err != nil {
			processorLogf("[Worker %s] Failed to requeue task %s in migration state %s: %v", p.workerID, payload.TaskID, mig.Status, err)
		}
		return ctx, nil, false, fmt.Errorf("migration is in state %s, task skipped for now", mig.Status)
	}

	task, err := p.tasks.GetTask(ctx, payload.TaskID)
	if err != nil {
		return ctx, nil, false, fmt.Errorf("failed to fetch task: %w", markDatabaseError(err))
	}
	task.ClaimEpoch = payload.ClaimEpoch
	return ctx, &claimedMigrationTask{migration: mig, task: task, throttler: migrationThrottler}, false, nil
}
