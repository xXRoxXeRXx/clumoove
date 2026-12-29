package processor

import (
	"context"
	"time"

	"backend/internal/db"
)

// startMigrationProgressReporter keeps the non-cumulative live-byte display
// and claim heartbeat active for one transfer. Completion bytes are persisted
// separately by the terminal-outcome stage, preventing retries from counting
// the same file twice.
//
// The transfer must run under the context of the returned claim. The returned
// function ends the reporter and releases the claim.
func (p *Processor) startMigrationProgressReporter(ctx context.Context, migrationID string, lease db.Lease) (*taskClaim, chan<- int64, func()) {
	progressChan := make(chan int64, 10)
	progressDone := make(chan struct{})
	held := p.holdTaskClaim(ctx, lease.ID, func(ctx context.Context) (bool, error) {
		return p.tasks.HeartbeatTaskClaim(ctx, lease)
	})
	ctx = held.Context()

	go func() {
		defer close(progressDone)
		var bufferedBytes int64
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case bytes, ok := <-progressChan:
				if !ok {
					if bufferedBytes > 0 {
						_ = p.migrations.AddLiveBytes(ctx, migrationID, bufferedBytes)
					}
					return
				}
				bufferedBytes += bytes
				held.bytesMoved()
			case <-ticker.C:
				if bufferedBytes > 0 {
					_ = p.migrations.AddLiveBytes(ctx, migrationID, bufferedBytes)
					bufferedBytes = 0
				}
			}
		}
	}()

	return held, progressChan, func() {
		close(progressChan)
		<-progressDone
		held.Release()
	}
}
