package processor

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"backend/internal/claim"
)

const (
	// taskLease is how soon recovery can take a task from a worker whose liveness
	// key has expired (recoverAbandonedTasks). For a live worker it takes longer.
	taskLease = 2 * time.Minute
	// taskClaimRenewal is short, so that a transfer survives a database outage of
	// about a minute, such as a restart.
	taskClaimRenewal = 10 * time.Second
)

// taskClaim is the claim on a task that transfers data. Its renewal pauses when
// no bytes move, which allows recovery to reclaim a hung transfer.
type taskClaim struct {
	*claim.Claim
	lastByte atomic.Int64 // UnixNano
}

func (p *Processor) holdTaskClaim(ctx context.Context, taskID string, renew func(context.Context) (bool, error)) *taskClaim {
	started := time.Now()
	c := &taskClaim{}
	c.bytesMoved()
	c.Claim = claim.Hold(ctx, claim.Config{
		Lease:    taskLease,
		Interval: taskClaimRenewal,
		Renew: func(ctx context.Context) (bool, error) {
			held, err := renew(ctx)
			return held, markDatabaseError(err)
		},
		Idle: func() bool {
			return time.Since(started) > taskHeartbeatGrace &&
				time.Now().UnixNano()-c.lastByte.Load() > int64(taskHeartbeatByteStale)
		},
		OnError: func(err error) {
			processorLogf("[Worker %s] heartbeat error for task %s: %v", p.workerID, taskID, err)
		},
	})
	return c
}

// interruptedWork is a lost claim together with the error of the work it ended.
// Only shouldInvalidateProviderPool looks at the work: if the whole network was
// down, the connections to the providers are gone as well.
type interruptedWork struct{ lost, work error }

func (e *interruptedWork) Error() string { return e.lost.Error() }
func (e *interruptedWork) Unwrap() error { return e.lost }

// Explain is claim.Claim.Explain, but keeps the error of the work unless that is
// only the cancellation caused by the lost claim.
func (c *taskClaim) Explain(err error) error {
	explained := c.Claim.Explain(err)
	if !errors.Is(explained, claim.ErrLost) || errors.Is(err, claim.ErrLost) || errors.Is(err, context.Canceled) {
		return explained
	}
	return &interruptedWork{lost: explained, work: err}
}

func (c *taskClaim) bytesMoved() { c.lastByte.Store(time.Now().UnixNano()) }
