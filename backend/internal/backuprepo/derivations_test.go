package backuprepo

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDerivationLimiterBoundsSimultaneousDerivations(t *testing.T) {
	limiter := NewDerivationLimiter(2, time.Minute)
	first, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := limiter.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := limiter.Acquire(cancelled); !errors.Is(err, ErrDerivationsBusy) {
		t.Errorf("third derivation of a cancelled request = %v, want ErrDerivationsBusy", err)
	}

	waiting := make(chan error, 1)
	go func() {
		_, err := limiter.Acquire(context.Background())
		waiting <- err
	}()
	first()
	if err := <-waiting; err != nil {
		t.Errorf("waiting derivation = %v, want the released slot", err)
	}
}

func TestDerivationLimiterGivesUpAfterItsWait(t *testing.T) {
	limiter := NewDerivationLimiter(1, time.Millisecond)
	if _, err := limiter.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := limiter.Acquire(context.Background()); !errors.Is(err, ErrDerivationsBusy) {
		t.Errorf("second derivation = %v, want ErrDerivationsBusy", err)
	}
}
