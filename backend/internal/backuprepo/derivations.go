package backuprepo

import (
	"context"
	"errors"
	"time"
)

// ErrDerivationsBusy reports that no slot for a key derivation became free in
// time. Nothing was tried, so the caller can repeat the request.
var ErrDerivationsBusy = errors.New("too many simultaneous key derivations")

// DerivationLimiter bounds how many keys are derived from passphrases at once,
// because each derivation takes the memory set in its KDFParams. Every caller
// of GenerateKeyPair and KeyPair.Unlock in a process shares one limiter.
type DerivationLimiter struct {
	slots chan struct{}
	wait  time.Duration
}

// NewDerivationLimiter allows limit derivations at once. Others wait for a slot
// for up to wait.
func NewDerivationLimiter(limit int, wait time.Duration) *DerivationLimiter {
	return &DerivationLimiter{slots: make(chan struct{}, limit), wait: wait}
}

// Acquire takes a slot. Call release once, as soon as the key is derived.
func (l *DerivationLimiter) Acquire(ctx context.Context) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, l.wait)
	defer cancel()
	release = func() { <-l.slots }
	select {
	case l.slots <- struct{}{}:
		return release, nil
	default:
	}
	select {
	case l.slots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ErrDerivationsBusy
	}
}
