package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/lib/pq"
)

func TestCanRetryWrite(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("update: %w", sql.ErrNoRows), false},
		{ErrInvalidLease, false},
		{&pq.Error{Code: "22021"}, false}, // invalid byte sequence
		{&pq.Error{Code: "23505"}, false}, // unique violation
		{&pq.Error{Code: "42703"}, false}, // undefined column
		{&pq.Error{Code: "57P01"}, true},  // server shuts down
		{&pq.Error{Code: "25006"}, true},  // read-only during a failover
		{&pq.Error{Code: "40P01"}, true},  // deadlock
		{driver.ErrBadConn, true},
		{context.DeadlineExceeded, true},
		{errors.New("dial tcp: connection refused"), true},
	} {
		if got := CanRetryWrite(tc.err); got != tc.want {
			t.Errorf("CanRetryWrite(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
