package claim

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var errDatabase = errors.New("database down")

func held(context.Context) (bool, error)   { return true, nil }
func lost(context.Context) (bool, error)   { return false, nil }
func failed(context.Context) (bool, error) { return false, errDatabase }

// hung is a renewal that ends only when its context does.
func hung(ctx context.Context) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestWorkGoesOnWhileTheClaimIsRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var renewals atomic.Int64
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: func(context.Context) (bool, error) {
			renewals.Add(1)
			return true, nil
		}})
		defer c.Release()
		time.Sleep(time.Hour + time.Second)
		if c.Context().Err() != nil || renewals.Load() != 120 {
			t.Fatalf("after an hour: cause = %v, renewals = %d", context.Cause(c.Context()), renewals.Load())
		}
	})
}

func TestWorkStopsWhenTheClaimIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: lost})
		defer c.Release()
		start := time.Now()
		<-c.Context().Done()
		if time.Since(start) != 30*time.Second || !Lost(c.Context()) || !Lost(c.Held()) {
			t.Fatalf("stopped after %v with cause %v", time.Since(start), context.Cause(c.Context()))
		}
		if err := c.Explain(errors.New("upload failed")); !errors.Is(err, ErrLost) {
			t.Errorf("Explain() = %v, want the lost claim", err)
		}
		if err := c.Explain(nil); err != nil {
			t.Errorf("Explain(nil) = %v", err)
		}
	})
}

// The settings are those of the callers.
func TestWorkStopsBeforeAClaimThatCannotBeRenewedExpires(t *testing.T) {
	for name, tc := range map[string]struct{ lease, interval time.Duration }{
		"task, restore item":     {2 * time.Minute, 10 * time.Second},
		"preview, verification":  {2 * time.Minute, 15 * time.Second},
		"maintenance":            {2 * time.Minute, 30 * time.Second},
		"shortest indexing pass": {2 * time.Minute, 30 * time.Second},
		"longest indexing pass":  {20 * time.Minute, 5 * time.Minute},
		"backup run":             {10 * time.Minute, 30 * time.Second},
	} {
		for kind, broken := range map[string]func(context.Context) (bool, error){"failing": failed, "hanging": hung} {
			t.Run(name+" "+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var renewals, failures atomic.Int64
					var confirmed atomic.Int64
					c := Hold(t.Context(), Config{Lease: tc.lease, Interval: tc.interval,
						Renew: func(ctx context.Context) (bool, error) {
							if renewals.Add(1) > 3 {
								return broken(ctx)
							}
							confirmed.Store(time.Now().UnixNano())
							return true, nil
						},
						OnError: func(error) { failures.Add(1) },
					})
					defer c.Release()
					<-c.Context().Done()
					trusted := time.Since(time.Unix(0, confirmed.Load()))
					if trusted > tc.lease*3/4 {
						t.Errorf("worked for %v on a claim of %v", trusted, tc.lease)
					}
					if failures.Load() < 2 {
						t.Errorf("stopped after %d failed renewal(s), want at least one tolerated", failures.Load())
					}
					if !Lost(c.Context()) {
						t.Errorf("cause = %v", context.Cause(c.Context()))
					}
				})
			})
		}
	}
}

func TestASuccessfulRenewalForgivesEarlierFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var renewals atomic.Int64
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: func(ctx context.Context) (bool, error) {
			if renewals.Add(1)%2 == 1 {
				return failed(ctx)
			}
			return true, nil
		}})
		defer c.Release()
		time.Sleep(time.Hour)
		if c.Context().Err() != nil {
			t.Fatalf("cause = %v", context.Cause(c.Context()))
		}
	})
}

func TestOtherCancellationsAreNotALostClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errUser := errors.New("cancelled by the user")
		for _, cause := range []error{nil, errUser} {
			parent, cancel := context.WithCancelCause(t.Context())
			var renewals atomic.Int64
			c := Hold(parent, Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: func(context.Context) (bool, error) {
				renewals.Add(1)
				return true, nil
			}})
			cancel(cause)
			<-c.Context().Done()
			if Lost(c.Context()) || !errors.Is(context.Cause(c.Context()), context.Cause(parent)) {
				t.Errorf("cause = %v, want %v", context.Cause(c.Context()), context.Cause(parent))
			}
			// The work may still be winding down, so the claim is kept.
			time.Sleep(time.Minute + time.Second)
			if c.Held().Err() != nil || renewals.Load() != 2 {
				t.Errorf("held = %v after %d renewals, want the claim kept until Release", c.Held().Err(), renewals.Load())
			}
			errWork := errors.New("work failed")
			if err := c.Explain(errWork); err != errWork {
				t.Errorf("Explain() = %v", err)
			}
			c.Release()
			if c.Held().Err() == nil || Lost(c.Held()) {
				t.Errorf("after Release: cause = %v", context.Cause(c.Held()))
			}
		}
	})
}

func TestALossAfterAShutdownIsStillReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		c := Hold(parent, Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: lost})
		defer c.Release()
		cancel()
		<-c.Held().Done()
		if err := c.Settle(); !errors.Is(err, ErrLost) {
			t.Errorf("Settle() = %v, want ErrLost", err)
		}
	})
}

func TestIdleWorkIsNotRenewedAndNotStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var idle atomic.Bool
		var renewals atomic.Int64
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Idle: idle.Load, Renew: func(context.Context) (bool, error) {
			renewals.Add(1)
			return !idle.Load() && renewals.Load() == 1, nil
		}})
		defer c.Release()
		time.Sleep(31 * time.Second)
		idle.Store(true)
		time.Sleep(time.Hour)
		if renewals.Load() != 1 || c.Context().Err() != nil {
			t.Fatalf("idle: renewals = %d, cause = %v", renewals.Load(), context.Cause(c.Context()))
		}
		// Another worker took the item meanwhile.
		idle.Store(false)
		time.Sleep(30 * time.Second)
		if !Lost(c.Context()) {
			t.Error("the takeover was not noticed after the work resumed")
		}
	})
}

func TestAFailedRenewalAfterIdleWorkIsTolerated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var idle, broken atomic.Bool
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 10 * time.Second, Idle: idle.Load, Renew: func(ctx context.Context) (bool, error) {
			if broken.Load() {
				return failed(ctx)
			}
			return true, nil
		}})
		defer c.Release()
		idle.Store(true)
		time.Sleep(time.Hour + time.Second)
		idle.Store(false)
		broken.Store(true)
		time.Sleep(40 * time.Second)
		if c.Context().Err() != nil {
			t.Fatalf("stopped right after the pause: %v", context.Cause(c.Context()))
		}
		time.Sleep(time.Minute)
		if !Lost(c.Context()) {
			t.Error("the work goes on although renewing keeps failing")
		}
	})
}

func TestSettleEndsTheRenewalAndKeepsTheContexts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: lost})
		defer c.Release()
		if err := c.Settle(); err != nil {
			t.Fatalf("Settle() = %v", err)
		}
		time.Sleep(time.Hour)
		if err := c.Renew(); err != nil || c.Context().Err() != nil || c.Held().Err() != nil {
			t.Errorf("Renew() = %v, contexts = %v, %v", err, c.Context().Err(), c.Held().Err())
		}
	})
}

func TestSettleInterruptsAHangingRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Hold(t.Context(), Config{Lease: time.Second, Interval: time.Second, Renew: hung})
		defer c.Release()
		time.Sleep(time.Second)
		synctest.Wait()
		start := time.Now()
		if err := c.Settle(); err != nil || time.Since(start) != 0 {
			t.Errorf("Settle() = %v after %v, want nil at once", err, time.Since(start))
		}
	})
}

func TestRenewAsksImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, tc := range map[string]struct {
			renew func(context.Context) (bool, error)
			lost  bool
		}{"held": {held, false}, "lost": {lost, true}, "one failure": {failed, false}} {
			c := Hold(t.Context(), Config{Lease: 2 * time.Minute, Interval: 30 * time.Second, Renew: tc.renew})
			if err := c.Renew(); errors.Is(err, ErrLost) != tc.lost {
				t.Errorf("%s: Renew() = %v", name, err)
			}
			c.Release()
		}
	})
}
