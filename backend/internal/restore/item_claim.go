package restore

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/observability"
)

const (
	// restoreLease matches the lease that the store grants for items and previews.
	restoreLease        = 2 * time.Minute
	previewClaimRenewal = 15 * time.Second
	// itemClaimRenewal also bounds how long a cancelled run keeps uploading.
	itemClaimRenewal = 10 * time.Second
)

var errRestoreCancelled = errors.New("restore cancelled")

// itemClaim is the claim on one restore item. Its context also ends when the run
// is cancelled, which the renewal reports.
type itemClaim struct{ *claim.Claim }

func (c *Coordinator) holdItemClaim(ctx context.Context, item *db.RestoreItem) itemClaim {
	work, stopWork := context.WithCancelCause(ctx)
	held := claim.Hold(work, claim.Config{
		Lease:    c.itemLease,
		Interval: c.itemClaimRenewal,
		Renew: func(ctx context.Context) (bool, error) {
			state, err := c.store.HeartbeatRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, c.workerID)
			if err == nil && state == db.RestoreClaimCancelling {
				stopWork(errRestoreCancelled)
			}
			return state != db.RestoreClaimLost, err
		},
		OnError: func(err error) {
			slog.Default().Warn("restore_item_renewal_failed", slog.String("restore_item_id", item.ID), observability.Error(err))
		},
	})
	context.AfterFunc(held.Held(), func() { stopWork(nil) })
	return itemClaim{held}
}

// failure turns an error of the work into the reason why the work was stopped,
// if there is one. It asks once more, because the error can be older than the
// next renewal.
func (l itemClaim) failure(err error) error {
	if cause := l.Renew(); errors.Is(cause, errRestoreCancelled) {
		err = cause
	}
	return l.Explain(err)
}
