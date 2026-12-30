package transfer

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Clock is the timeout of a transfer whose source has to wait for a turn, for
// example for a free pack reader. Waiting does not count, because it says nothing
// about the transfer. The zero value is ready to use, for one transfer.
type Clock struct {
	mu      sync.Mutex
	timer   *time.Timer
	left    time.Duration
	resumed time.Time
	waiting int
}

// start returns a context that ends once d has passed, not counting waits. It has
// no deadline of its own, because that would move with every wait.
func (c *Clock) start(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left, c.resumed = d, time.Now()
	c.timer = time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })
	return ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.timer.Stop()
		cancel(nil)
	}
}

// Wait runs wait without counting its time.
func (c *Clock) Wait(wait func() error) error {
	c.mu.Lock()
	if c.waiting++; c.waiting == 1 && c.timer != nil {
		c.timer.Stop()
		c.left -= time.Since(c.resumed)
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.waiting--; c.waiting == 0 && c.timer != nil {
			c.resumed = time.Now()
			c.timer.Reset(max(c.left, 0))
		}
	}()
	return wait()
}

// explainTimeout names the timeout as the reason if ctx ended because of its
// Clock. Such a context otherwise reports a plain cancellation.
func explainTimeout(ctx context.Context, err error) error {
	if ctx.Err() == context.Canceled && context.Cause(ctx) == context.DeadlineExceeded {
		return fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
	}
	return err
}
