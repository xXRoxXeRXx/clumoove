package processor

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/queue"
)

const (
	// outcomeRetryPeriod is how long a worker thread tries to record the outcome of
	// one failed task. A transfer that cannot renew its claim stops within 90 seconds,
	// so this ends before orphan recovery takes the task, ten minutes after the last
	// renewal.
	outcomeRetryPeriod = 5 * time.Minute
	// outcomeRetryMaxDelay bounds how long a task stays claimed after the database
	// is back.
	outcomeRetryMaxDelay = 10 * time.Second
	// outcomeAttemptTimeout bounds one attempt, because a connection to an
	// unreachable database can hang.
	outcomeAttemptTimeout = 10 * time.Second
	// outcomeShutdownTimeout bounds the last attempt after a shutdown.
	outcomeShutdownTimeout = 3 * time.Second
)

// outcomeRecorder repeats the database calls that record the outcome of one failed
// task until the database is back or outcomeRetryPeriod is over. The period starts
// with the first failure and covers all calls of the task.
//
// The worker thread waits meanwhile. It could not claim another task without the
// database either, and errors that belong to the task alone are not repeated.
type outcomeRecorder struct {
	giveUp time.Time
}

func newOutcomeRecorder() *outcomeRecorder { return &outcomeRecorder{} }

// record calls write until it succeeds. After a shutdown it makes one last short
// attempt, which does not depend on the cancelled context. write must be fenced by
// the claim: an attempt can take effect although its answer is lost, and the next
// one then finds the task released.
func (o *outcomeRecorder) record(ctx context.Context, write func(context.Context) error) error {
	for delay := time.Second; ; delay = min(2*delay, outcomeRetryMaxDelay) {
		if ctx.Err() != nil {
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), outcomeShutdownTimeout)
			defer cancel()
			return write(last)
		}
		attempt, cancel := context.WithTimeout(ctx, outcomeAttemptTimeout)
		err := write(attempt)
		cancel()
		if !db.CanRetryWrite(err) {
			return err
		}
		if ctx.Err() != nil {
			continue
		}
		if o.giveUp.IsZero() {
			processorLogf("Recording a task outcome failed, trying again for up to %v: %v", outcomeRetryPeriod, err)
			o.giveUp = time.Now().Add(outcomeRetryPeriod)
		}
		if time.Now().Add(delay).After(o.giveUp) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

// recordForJob is record for a write to the job of the task, which the claim epoch
// does not fence. Before every retry, held has to confirm the claim. Otherwise the
// write could stop a job because of a task that another worker is processing.
func (o *outcomeRecorder) recordForJob(ctx context.Context, held func(context.Context) (bool, error), write func(ctx context.Context, retry bool) error) error {
	retry := false
	return o.record(ctx, func(ctx context.Context) error {
		if retry {
			ok, err := held(ctx)
			if err != nil {
				return err
			}
			if !ok {
				return sql.ErrNoRows
			}
		}
		err := write(ctx, retry)
		retry = true
		return err
	})
}

// loadFailedTask loads the task whose outcome has to be recorded. It returns false
// if there is nothing to record, because the task is no longer claimed by payload.
func (p *Processor) loadFailedTask(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload) (*db.Task, bool) {
	var task *db.Task
	err := outcome.record(ctx, func(ctx context.Context) (err error) {
		task, err = p.tasks.GetTask(ctx, payload.TaskID)
		return err
	})
	if err != nil {
		processorLogf("[Worker %s] Failed to load task %s to record its failure: %v", p.workerID, payload.TaskID, err)
		return nil, false
	}
	if task.Status != "RUNNING" || task.ClaimEpoch != payload.ClaimEpoch {
		processorLogf("[Worker %s] Task %s was released or taken over; its failure is not recorded", p.workerID, payload.TaskID)
		return nil, false
	}
	return task, true
}

// refreshFailedInDatabase reports whether an OAuth token could not be refreshed
// because of our own storage. That says nothing about the credentials, so the job
// must not fail for it.
func refreshFailedInDatabase(err error) bool {
	return errors.Is(err, oauth.ErrOwnerReload) ||
		errors.Is(err, oauth.ErrRotationPersistence) ||
		errors.Is(err, oauth.ErrRotatedTokenPersist)
}
