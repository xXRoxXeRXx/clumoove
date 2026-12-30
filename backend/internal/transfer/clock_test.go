package transfer

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestClockDoesNotCountWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &Clock{}
		ctx, stop := clock.start(context.Background(), time.Minute)
		defer stop()
		time.Sleep(40 * time.Second)
		_ = clock.Wait(func() error { time.Sleep(time.Hour); return nil })
		time.Sleep(19 * time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("the wait used up the timeout")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if context.Cause(ctx) != context.DeadlineExceeded {
			t.Fatalf("cause = %v, want the timeout", context.Cause(ctx))
		}
	})
}

// hangingTarget accepts an upload and never finishes it.
type hangingTarget struct{ memoryTransferProvider }

func (*hangingTarget) StreamUpload(ctx context.Context, _, _ string, _ io.Reader, _ int64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRunWithAClockReportsATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := Run(Request{
			Context: context.Background(), Source: &streamOnlyTransferSource{data: []byte("x")}, Target: &hangingTarget{},
			ResourceType: "files", TargetPath: "/a", FileSize: 1, Clock: &Clock{},
		})
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Errorf("Run() error = %v, want a timeout", err)
		}
		if got := time.Since(started); got != timeoutBase {
			t.Errorf("ended after %v, want %v", got, timeoutBase)
		}
	})
}
