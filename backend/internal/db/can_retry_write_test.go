package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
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

func TestIsOutage(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{sql.ErrNoRows, false},
		{context.Canceled, false},
		{errors.New("sql: Scan error on column index 0"), false},
		{&pq.Error{Code: "23505"}, false},                        // unique violation
		{&pq.Error{Code: "53100"}, false},                        // disk full
		{&pq.Error{Code: "53200"}, false},                        // out of memory
		{&pq.Error{Code: "08P01"}, false},                        // protocol violation
		{&pq.Error{Code: "57014"}, false},                        // statement cancelled
		{fmt.Errorf("load: %w", &pq.Error{Code: "57P01"}), true}, // server shuts down
		{&pq.Error{Code: "57P03"}, true},                         // server starts up
		{&pq.Error{Code: "25006"}, true},                         // read-only during a failover
		{&pq.Error{Code: "53300"}, true},                         // too many connections
		{&pq.Error{Code: "08006"}, true},                         // connection failure
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{driver.ErrBadConn, true},
		{io.ErrUnexpectedEOF, true},
		{context.DeadlineExceeded, true},
	} {
		if got := IsOutage(tc.err); got != tc.want {
			t.Errorf("IsOutage(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
