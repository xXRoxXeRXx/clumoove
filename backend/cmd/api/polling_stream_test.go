package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/auth"
	"backend/internal/db"
)

type streamStep struct {
	value any
	done  bool
	err   error
}

// scriptedLoad returns the steps in order and then repeats the last one.
func scriptedLoad(steps ...streamStep) func(context.Context) (any, bool, error) {
	next := 0
	return func(context.Context) (any, bool, error) {
		step := steps[min(next, len(steps)-1)]
		next++
		return step.value, step.done, step.err
	}
}

// streamTestWriter fails the write number failAt (1-based) and can refuse to
// clear the write deadline.
type streamTestWriter struct {
	*httptest.ResponseRecorder
	writes      int
	failAt      int
	deadlineErr error
}

func (w *streamTestWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, errors.New("broken pipe")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *streamTestWriter) SetWriteDeadline(time.Time) error { return w.deadlineErr }

// nonFlushingWriter hides the recorder's Flush method.
type nonFlushingWriter struct{ http.ResponseWriter }

// runStream serves a stream on the synctest clock, disconnects the client after
// d and returns the time at which the stream ended and the number of log calls.
func runStream(t *testing.T, w http.ResponseWriter, d time.Duration, stream pollingStream) (time.Duration, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	logs := 0
	start := time.Now()
	servePollingStream(w, httptest.NewRequest(http.MethodGet, "/stream", nil).WithContext(ctx),
		func(*http.Request, string, ...any) { logs++ }, stream)
	return time.Since(start), logs
}

func TestPollingStreamSendsFirstEventImmediatelyThenOnlyChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder()}
		ended, logs := runStream(t, w, 3500*time.Millisecond, pollingStream{
			event:    "items",
			interval: time.Second,
			load:     scriptedLoad(streamStep{value: 1}, streamStep{value: 1}, streamStep{value: 2}),
		})
		if want := "event: items\ndata: 1\n\nevent: items\ndata: 2\n\n"; w.Body.String() != want {
			t.Fatalf("body = %q, want %q", w.Body.String(), want)
		}
		if ended != 3500*time.Millisecond || logs != 0 {
			t.Fatalf("ended after %v with %d logs, want end on disconnect without logs", ended, logs)
		}
		for name, want := range map[string]string{
			"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "Connection": "keep-alive", "X-Accel-Buffering": "no",
		} {
			if got := w.Header().Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
	})
	synctest.Test(t, func(t *testing.T) {
		w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder()}
		runStream(t, w, time.Millisecond, pollingStream{event: "items", interval: time.Hour, load: scriptedLoad(streamStep{value: 1})})
		if w.Body.String() != "event: items\ndata: 1\n\n" {
			t.Fatalf("first event was not sent before the first interval: %q", w.Body.String())
		}
	})
}

func TestPollingStreamSendsKeepalives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder()}
		runStream(t, w, 2*streamKeepaliveInterval+time.Second, pollingStream{
			event: "items", interval: time.Hour, load: scriptedLoad(streamStep{value: 1}),
		})
		if got := strings.Count(w.Body.String(), ": keepalive\n\n"); got != 2 {
			t.Fatalf("keepalives = %d, want 2: %q", got, w.Body.String())
		}
	})
}

func TestPollingStreamEnds(t *testing.T) {
	loadErr := errors.New("database unavailable")
	const first = "event: items\ndata: 1\n\n"
	tests := []struct {
		name     string
		steps    []streamStep
		failAt   int
		wantBody string
		wantEnd  time.Duration
		wantLogs int
	}{
		{name: "done on first load", steps: []streamStep{{value: 1, done: true}}, wantBody: first},
		{name: "done after change", steps: []streamStep{{value: 1}, {value: 2, done: true}}, wantBody: first + "event: items\ndata: 2\n\n", wantEnd: time.Second},
		{name: "done without change", steps: []streamStep{{value: 1}, {value: 1, done: true}}, wantBody: first, wantEnd: time.Second},
		{name: "first load fails", steps: []streamStep{{err: loadErr}}, wantLogs: 1},
		{name: "reload fails", steps: []streamStep{{value: 1}, {err: loadErr}}, wantBody: first, wantEnd: time.Second, wantLogs: 1},
		{name: "record deleted", steps: []streamStep{{value: 1}, {err: sql.ErrNoRows}}, wantBody: first, wantEnd: time.Second},
		{name: "value cannot be marshaled", steps: []streamStep{{value: 1}, {value: func() {}}}, wantBody: first, wantEnd: time.Second, wantLogs: 1},
		{name: "first write fails", steps: []streamStep{{value: 1}}, failAt: 1},
		{name: "event write fails", steps: []streamStep{{value: 1}, {value: 2}}, failAt: 2, wantBody: first, wantEnd: time.Second},
		{name: "keepalive write fails", steps: []streamStep{{value: 1}}, failAt: 2, wantBody: first, wantEnd: streamKeepaliveInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder(), failAt: tt.failAt}
				pool := newUserStreamPool(1)
				var ended time.Duration
				var logs int
				func() {
					if !acquireStreamLease(w, httptest.NewRequest(http.MethodGet, "/stream", nil), allowAllLimiter{}, "1.2.3.4", pool, "alice", "test-stream") {
						t.Fatal("expected lease to be granted")
					}
					defer pool.Release("alice")
					ended, logs = runStream(t, w, time.Hour, pollingStream{
						event: "items", interval: time.Second, load: scriptedLoad(tt.steps...),
					})
				}()
				if w.Body.String() != tt.wantBody || ended != tt.wantEnd || logs != tt.wantLogs {
					t.Fatalf("body = %q, ended = %v, logs = %d; want %q, %v, %d", w.Body.String(), ended, logs, tt.wantBody, tt.wantEnd, tt.wantLogs)
				}
				if !pool.Acquire("alice") {
					t.Fatal("stream slot was not released")
				}
			})
		})
	}
}

func TestPollingStreamRetriesFailedLoads(t *testing.T) {
	failed := streamStep{err: errors.New("database unavailable")}
	const (
		one   = "event: items\ndata: 1\n\n"
		two   = "event: items\ndata: 2\n\n"
		alert = "event: error\ndata: " + string(ErrInternalError) + "\n\n"
	)
	for name, tt := range map[string]struct {
		steps    []streamStep
		wantBody string
		wantLogs int
	}{
		"first load fails, reported once":     {[]streamStep{failed, failed, failed, {value: 1}}, alert + one, 1},
		"single failed reload stays silent":   {[]streamStep{{value: 1}, failed, {value: 1}, {value: 2}}, one + two, 1},
		"outage clears with unchanged value":  {[]streamStep{{value: 1}, failed, failed, failed, {value: 1}}, one + alert + one, 1},
		"every outage is reported and logged": {[]streamStep{failed, {value: 1}, failed, failed, {value: 2}}, alert + one + alert + two, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder()}
				ended, logs := runStream(t, w, 9500*time.Millisecond, pollingStream{
					event: "items", interval: time.Second, load: scriptedLoad(tt.steps...), retryFailedLoads: true,
				})
				if w.Body.String() != tt.wantBody || logs != tt.wantLogs || ended != 9500*time.Millisecond {
					t.Fatalf("body = %q, logs = %d, ended = %v; want %q, %d, end on disconnect", w.Body.String(), logs, ended, tt.wantBody, tt.wantLogs)
				}
			})
		})
	}
}

func TestPollingStreamEndsWithTheSession(t *testing.T) {
	user := &db.User{ID: "user-1", Email: "user@example.com", Role: "USER", Active: true}
	for name, tt := range map[string]struct {
		change  func(*db.UserAuthState)
		wantEnd time.Duration
	}{
		"suspended":           {func(s *db.UserAuthState) { s.Active = false }, streamAuthInterval},
		"credentials changed": {func(s *db.UserAuthState) { s.TokenVersion++ }, streamAuthInterval},
		"token expired":       {func(*db.UserAuthState) {}, 15*time.Minute + 45*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := db.UserAuthState{Active: true, Role: "USER"}
				token, err := auth.GenerateAccessToken(user, testGatewayJWTSecret)
				if err != nil {
					t.Fatal(err)
				}
				handler := auth.AuthMiddlewareWithAuthStateLookup(testGatewayJWTSecret, func(string) (*db.UserAuthState, error) {
					current := state
					return &current, nil
				})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tt.change(&state)
					servePollingStream(w, r, func(*http.Request, string, ...any) { t.Error("an ended session must not be logged as a failure") },
						pollingStream{event: "items", interval: time.Second, load: scriptedLoad(streamStep{value: 1}), retryFailedLoads: true})
				}))
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				req := httptest.NewRequest(http.MethodGet, "/stream", nil).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				start := time.Now()
				handler.ServeHTTP(rec, req)
				if ended := time.Since(start); ended != tt.wantEnd || strings.Contains(rec.Body.String(), "event: error") {
					t.Fatalf("ended after %v with %q, want %v without error event", ended, rec.Body.String(), tt.wantEnd)
				}
			})
		})
	}
}

func TestPollingStreamSetupFailuresAreRegularErrors(t *testing.T) {
	stream := pollingStream{event: "items", interval: time.Second, load: func(context.Context) (any, bool, error) {
		t.Error("load must not run when the stream cannot start")
		return nil, true, nil
	}}
	for name, wrap := range map[string]func(*httptest.ResponseRecorder) http.ResponseWriter{
		"write deadline": func(rec *httptest.ResponseRecorder) http.ResponseWriter {
			return &streamTestWriter{ResponseRecorder: rec, deadlineErr: errors.New("connection closed")}
		},
		"no flusher": func(rec *httptest.ResponseRecorder) http.ResponseWriter { return nonFlushingWriter{rec} },
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			runStream(t, wrap(rec), time.Second, stream)
			assertAPIResponseError(t, rec, http.StatusInternalServerError, ErrInternalError, name)
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Fatalf("Content-Type = %q, want JSON", got)
			}
		})
	}
}

func TestStartingWithUsesFirstValueOnce(t *testing.T) {
	load := startingWith(1, func(context.Context) (int, error) { return 2, nil })
	for i, want := range []int{1, 2, 2} {
		if got, err := load(t.Context()); err != nil || got != want {
			t.Fatalf("load %d = %d, %v, want %d", i, got, err, want)
		}
	}
}
