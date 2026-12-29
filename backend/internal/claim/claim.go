// Package claim keeps a worker's claim on a work item alive and ends the work
// when the claim is lost, so that two workers never process the same item.
//
// db.Lease fences database writes. This package protects everything a fence
// cannot reach, above all writes to a cloud target.
package claim

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrLost is the cause of a context that ended because the claim did: the row no
// longer belongs to this worker, or the claim could soon expire because renewing
// it kept failing. A shutdown or a cancellation by the user has another cause.
var ErrLost = errors.New("claim lost")

// renewTimeout bounds a single renewal.
const renewTimeout = 10 * time.Second

// Config describes one claim.
type Config struct {
	// Lease is how long the claim lasts without a renewal. Failed renewals are
	// tolerated only while the next one is sure to end within three quarters of
	// it. The rest is left for the work to stop.
	Lease time.Duration
	// Interval is the time between two renewals. Keep it at a quarter of Lease or
	// less, so that at least one failure is tolerated.
	Interval time.Duration
	// Renew extends the claim. It returns false when this worker no longer holds it.
	Renew func(ctx context.Context) (held bool, err error)
	// Idle, if set, suspends the renewal while it returns true. The work goes on,
	// but the claim may expire, so that recovery can hand the item to another
	// worker. The next renewal notices that. Failures are counted from the end of
	// the pause, because the work already went on without a renewal until then.
	Idle func() bool
	// OnError, if set, receives every failed renewal.
	OnError func(err error)
}

// Claim is a held claim. The holder must call Release.
type Claim struct {
	cfg Config

	work     context.Context
	stopWork context.CancelCauseFunc
	held     context.Context
	lose     context.CancelCauseFunc

	renewing context.Context
	settle   context.CancelFunc
	done     chan struct{}

	mu        sync.Mutex
	confirmed time.Time // start of the last successful renewal, or the last idle tick
}

// Hold renews a claim that was just granted or renewed.
func Hold(ctx context.Context, cfg Config) *Claim {
	c := &Claim{cfg: cfg, confirmed: time.Now(), done: make(chan struct{})}
	c.work, c.stopWork = context.WithCancelCause(ctx)
	c.held, c.lose = context.WithCancelCause(context.WithoutCancel(ctx))
	c.renewing, c.settle = context.WithCancel(c.held)
	go c.run()
	return c
}

// Context ends with the claim and with the context given to Hold.
func (c *Claim) Context() context.Context { return c.work }

// Held ends only with the claim. It is meant for steps that a shutdown must not
// interrupt halfway, and for the cleanup after the work.
func (c *Claim) Held() context.Context { return c.held }

func (c *Claim) run() {
	defer close(c.done)
	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.renewing.Done():
			return
		case <-ticker.C:
			if c.cfg.Idle != nil && c.cfg.Idle() {
				c.mu.Lock()
				c.confirmed = time.Now()
				c.mu.Unlock()
				continue
			}
			_ = c.Renew()
		}
	}
}

// Renew renews the claim now. It returns the reason why the work has to stop, if
// there is one. A tolerated failure is not a reason. After Settle it only reports.
func (c *Claim) Renew() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.renewing.Err() != nil {
		return context.Cause(c.work)
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(c.renewing, renewTimeout)
	defer cancel()
	held, err := c.cfg.Renew(ctx)
	switch {
	case err != nil && c.renewing.Err() != nil:
		// Settle interrupted the renewal, so the error says nothing about the claim.
	case err != nil:
		if c.cfg.OnError != nil {
			c.cfg.OnError(err)
		}
		if started.Sub(c.confirmed)+c.cfg.Interval+renewTimeout > c.cfg.Lease*3/4 {
			c.abandon(fmt.Errorf("%w: renewal keeps failing: %w", ErrLost, err))
		}
	case !held:
		c.abandon(ErrLost)
	default:
		c.confirmed = started
	}
	return context.Cause(c.work)
}

func (c *Claim) abandon(cause error) {
	c.lose(cause)
	c.stopWork(cause)
}

// Settle ends the renewal and returns an error if the claim is lost. Call it
// before the item gets its final status, because a renewal after that would look
// like a lost claim. Both contexts stay usable until Release.
func (c *Claim) Settle() error {
	c.settle()
	<-c.done
	return c.lost()
}

// Explain replaces an error of the work with the loss of the claim if that is why
// the work was stopped.
func (c *Claim) Explain(err error) error {
	if lost := c.lost(); err != nil && lost != nil {
		return lost
	}
	return err
}

func (c *Claim) lost() error {
	if cause := context.Cause(c.held); errors.Is(cause, ErrLost) {
		return cause
	}
	return nil
}

// Release ends the renewal and both contexts. It can be called more than once.
func (c *Claim) Release() {
	_ = c.Settle()
	c.stopWork(nil)
	c.lose(nil)
}

// Lost reports whether ctx, or a context it is derived from, ended because of a
// lost claim.
func Lost(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrLost)
}
