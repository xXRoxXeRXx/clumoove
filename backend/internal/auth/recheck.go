package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrSessionEnded reports that the token which authorized a request would no
// longer be accepted: it expired, was superseded by a credential change, or the
// account is missing, suspended or must change its password.
var ErrSessionEnded = errors.New("session ended")

type recheckKey struct{}

// withRecheck stores what RecheckSession needs to repeat the middleware's
// account check while a long-lived request is still open.
func withRecheck(ctx context.Context, claims *Claims, lookup AuthStateLookup) context.Context {
	return context.WithValue(ctx, recheckKey{}, func() error {
		if claims.ExpiresAt != nil && time.Now().After(claims.ExpiresAt.Add(tokenLeeway)) {
			return ErrSessionEnded
		}
		state, err := lookup(claims.UserID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionEnded
		}
		if err != nil {
			return fmt.Errorf("recheck session: %w", err)
		}
		// Work on a copy: handlers may read the request's claims concurrently.
		current := *claims
		if RefreshClaimsFromAuthState(&current, state) != nil || RequireAuthenticated(&current) != nil {
			return ErrSessionEnded
		}
		return nil
	})
}

// RecheckSession repeats the account check of AuthMiddleware for a request that
// stays open, such as an event stream. It returns ErrSessionEnded if the request
// would be rejected now, and another error if the state could not be determined;
// callers must not deliver data in either case. Requests that did not pass
// AuthMiddleware have no session to check.
func RecheckSession(ctx context.Context) error {
	if recheck, ok := ctx.Value(recheckKey{}).(func() error); ok {
		return recheck()
	}
	return nil
}
