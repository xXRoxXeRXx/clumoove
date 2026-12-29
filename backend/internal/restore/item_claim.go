package restore

import (
	"context"
	"errors"
	"sync"
	"time"

	"backend/internal/db"
)

const (
	// itemHeartbeatInterval also bounds how long a cancelled run keeps uploading.
	itemHeartbeatInterval = 10 * time.Second
	itemHeartbeatTimeout  = 5 * time.Second
	// itemClaimGrace is how long a worker trusts its claim without a successful
	// renewal. Together with one interval and one timeout it must stay below the
	// two minutes after which another worker may take the item over.
	itemClaimGrace = 90 * time.Second
)

var (
	errItemClaimLost    = errors.New("restore item claim lost")
	errRestoreCancelled = errors.New("restore cancelled")
)

// itemClaim keeps the claim on one restore item alive and ends the work on it
// when the claim is lost or the run is cancelled.
type itemClaim struct {
	coordinator *Coordinator
	item        *db.RestoreItem

	// work ends on a lost claim, a cancelled run, or a worker shutdown.
	work     context.Context
	stopWork context.CancelCauseFunc
	// held ends only with the claim. Steps that must not be interrupted halfway,
	// such as swapping files on the target, and the cleanup after them use it.
	held context.Context
	lose context.CancelCauseFunc

	mu        sync.Mutex
	confirmed time.Time // start of the last successful renewal

	stopHeartbeat context.CancelFunc
	heartbeatDone chan struct{}
}

func (c *Coordinator) holdItemClaim(ctx context.Context, item *db.RestoreItem) *itemClaim {
	claim := &itemClaim{coordinator: c, item: item, confirmed: time.Now(), heartbeatDone: make(chan struct{})}
	claim.work, claim.stopWork = context.WithCancelCause(ctx)
	claim.held, claim.lose = context.WithCancelCause(context.WithoutCancel(ctx))
	heartbeatCtx, stop := context.WithCancel(claim.held)
	claim.stopHeartbeat = stop
	go claim.heartbeat(heartbeatCtx)
	return claim
}

func (l *itemClaim) heartbeat(ctx context.Context) {
	defer close(l.heartbeatDone)
	ticker := time.NewTicker(l.coordinator.itemHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = l.renew()
		}
	}
}

// renew extends the claim and reports why the work has to stop, if it has to. A
// failed renewal is tolerated for as long as the claim cannot have expired.
func (l *itemClaim) renew() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held.Err() != nil {
		return context.Cause(l.held)
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(l.held, itemHeartbeatTimeout)
	defer cancel()
	state, err := l.coordinator.store.HeartbeatRestoreItemContext(ctx, l.item.Lease(), l.item.RestoreRunID, l.coordinator.workerID)
	switch {
	case err != nil:
		if time.Since(l.confirmed) >= l.coordinator.itemClaimGrace {
			l.abandon()
		}
	case state == db.RestoreClaimLost:
		l.abandon()
	case state == db.RestoreClaimCancelling:
		l.confirmed = started
		l.stopWork(errRestoreCancelled)
	default:
		l.confirmed = started
	}
	return context.Cause(l.work)
}

func (l *itemClaim) abandon() {
	l.lose(errItemClaimLost)
	l.stopWork(errItemClaimLost)
}

// settle stops the heartbeat before the item gets its final status. A renewal
// after that would look like a lost claim.
func (l *itemClaim) settle() error {
	l.stopHeartbeat()
	<-l.heartbeatDone
	return context.Cause(l.held)
}

// failure turns an error of the work into the reason why the work was stopped,
// if there is one. It asks once more, because the error can be older than the
// next heartbeat.
func (l *itemClaim) failure(err error) error {
	select {
	case <-l.heartbeatDone:
	default:
		_ = l.renew()
	}
	if l.held.Err() != nil {
		return errItemClaimLost
	}
	if cause := context.Cause(l.work); errors.Is(cause, errRestoreCancelled) {
		return cause
	}
	return err
}

func (l *itemClaim) release() {
	_ = l.settle()
	l.stopWork(nil)
	l.lose(nil)
}
