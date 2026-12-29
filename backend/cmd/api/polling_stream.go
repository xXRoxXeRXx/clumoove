package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"backend/internal/auth"
)

// streamKeepaliveInterval keeps idle streams open behind proxies that drop
// connections without traffic.
const streamKeepaliveInterval = 15 * time.Second

// streamAuthInterval limits how long an open stream can outlive its session
// after a suspension, credential change or token expiry.
const streamAuthInterval = 15 * time.Second

// pollingStream describes one Server-Sent Events feed that is backed by polling.
type pollingStream struct {
	// event is the SSE event name of every data frame.
	event string
	// interval is the time between two loads.
	interval time.Duration
	// load returns the value to send as JSON. done ends the stream once that
	// value has been delivered.
	load func(ctx context.Context) (value any, done bool, err error)
	// retryFailedLoads keeps polling after a failed load. An "error" event is
	// sent once if the first load or two loads in a row fail; the next
	// successful load is then always sent so the client can clear the error.
	// Without it a failed load ends the stream, as detail streams need when
	// their record is deleted.
	retryFailedLoads bool
}

// servePollingStream runs a polling stream until the client disconnects, the
// feed is done, the session ends, or a write fails. A failed load ends it too
// unless retryFailedLoads is set. It sends the first value immediately and later
// values only when their JSON changed.
//
// Callers authorize the request and hold the stream slot for the duration of
// the call. Nothing is written to w before this function runs.
func servePollingStream(w http.ResponseWriter, r *http.Request, logf func(*http.Request, string, ...any), stream pollingStream) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	// Clear the server write deadline before setting the stream headers, so a
	// failure is still sent as a regular JSON error.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		logf(r, "clear %s stream write deadline failed: %v", stream.event, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ctx := r.Context()
	send := func(format string, args ...any) bool {
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// The middleware has just authorized the request.
	authorizedAt := time.Now()
	var previous []byte
	// poll loads and sends the current value and reports whether to go on.
	poll := func() (bool, error) {
		if time.Since(authorizedAt) >= streamAuthInterval {
			if err := auth.RecheckSession(ctx); err != nil {
				return false, err
			}
			authorizedAt = time.Now()
		}
		value, done, err := stream.load(ctx)
		if err != nil {
			return false, err
		}
		current, err := json.Marshal(value)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(current, previous) {
			if !send("event: %s\ndata: %s\n\n", stream.event, current) {
				return false, nil
			}
			previous = current
		}
		return !done, nil
	}
	failures := 0
	reported := false
	// step polls once, applies the failure policy and reports whether to go on.
	step := func() bool {
		more, err := poll()
		if err == nil {
			failures, reported = 0, false
			return more
		}
		// A disconnected client, an ended session and a deleted record are
		// normal ways to end.
		if ctx.Err() != nil || errors.Is(err, auth.ErrSessionEnded) || errors.Is(err, sql.ErrNoRows) {
			return false
		}
		failures++
		if failures == 1 {
			logf(r, "load %s stream failed: %v", stream.event, err)
		}
		if !stream.retryFailedLoads {
			return false
		}
		if !reported && (previous == nil || failures > 1) {
			reported = true
			previous = nil
			return send("event: error\ndata: %s\n\n", ErrInternalError)
		}
		return true
	}

	if !step() {
		return
	}

	ticker := time.NewTicker(stream.interval)
	defer ticker.Stop()
	keepalive := time.NewTicker(streamKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-keepalive.C:
			if !send(": keepalive\n\n") {
				return
			}
		case <-ticker.C:
			if !step() {
				return
			}
		}
	}
}

// startingWith returns a loader that yields first once and then calls fetch.
// Detail streams use it to send the record they already loaded for the
// ownership check.
func startingWith[T any](first T, fetch func(context.Context) (T, error)) func(context.Context) (T, error) {
	started := false
	return func(ctx context.Context) (T, error) {
		if !started {
			started = true
			return first, nil
		}
		return fetch(ctx)
	}
}
