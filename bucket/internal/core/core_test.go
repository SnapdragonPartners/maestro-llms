package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/bucket"
)

func TestSettle(t *testing.T) {
	l := bucket.Limits{TokensPerMinute: 60, BufferFactor: 1} // 1 token/s, capacity 60
	t0 := time.Unix(0, 0)
	if got := Settle(l, 10, t0, t0.Add(5*time.Second)); got != 15 {
		t.Errorf("refill = %v, want 15", got)
	}
	if got := Settle(l, 50, t0, t0.Add(time.Minute)); got != 60 {
		t.Errorf("capped = %v, want 60", got)
	}
	if got := Settle(l, -30, t0, t0.Add(10*time.Second)); got != -20 {
		t.Errorf("debt repaid = %v, want -20", got)
	}
	if got := Settle(l, 10, t0, t0.Add(-time.Second)); got != 10 {
		t.Errorf("clock went back = %v, want 10", got)
	}
	if got := Settle(bucket.Limits{}, 7, t0, t0.Add(time.Hour)); got != 7 {
		t.Errorf("unlimited = %v, want unchanged", got)
	}
}

func TestAdjusted(t *testing.T) {
	l := bucket.Limits{TokensPerMinute: 60, BufferFactor: 1}
	if got := Adjusted(l, 10, 30, 20); got != 20 {
		t.Errorf("refund = %v, want 20", got)
	}
	if got := Adjusted(l, 10, 30, 50); got != -10 {
		t.Errorf("charge = %v, want -10", got)
	}
	if got := Adjusted(l, 55, 30, 0); got != 60 {
		t.Errorf("refund capped = %v, want 60", got)
	}
}

func TestRetryAfterAndFits(t *testing.T) {
	l := bucket.Limits{TokensPerMinute: 60, MaxConcurrency: 2, BufferFactor: 1}
	if got := RetryAfter(l, 0, 10); got != 10*time.Second {
		t.Errorf("RetryAfter = %v, want 10s", got)
	}
	if got := RetryAfter(l, 20, 10); got != 0 {
		t.Errorf("RetryAfter fits = %v, want 0", got)
	}
	if !Fits(l, 10, 10, 1) || Fits(l, 9, 10, 1) || Fits(l, 10, 10, 2) {
		t.Error("Fits wrong")
	}
	if Impossible(l, 61) == "" || Impossible(l, 60) != "" {
		t.Error("Impossible wrong")
	}
}

func TestWaitAdmits(t *testing.T) {
	calls := 0
	want := fakeLease{}
	got, err := Wait(context.Background(), "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) {
			calls++
			if calls < 3 {
				return Result{}, nil
			}
			return Result{Lease: want}, nil
		})
	if err != nil || got != want || calls != 3 {
		t.Fatalf("Wait = %v, %v after %d calls", got, err, calls)
	}
}

func TestWaitImpossibleAndBackendError(t *testing.T) {
	_, err := Wait(context.Background(), "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) { return Result{Impossible: "too big"}, nil })
	var le *bucket.LimitError
	if !errors.As(err, &le) || le.Reason != "too big" || !le.Permanent || le.Cause != nil {
		t.Fatalf("impossible: want a Permanent LimitError, got %#v", err)
	}
	boom := errors.New("db down")
	_, err = Wait(context.Background(), "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) { return Result{}, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("backend error: %v", err)
	}
}

func TestWaitMaxWait(t *testing.T) {
	start := time.Now()
	_, err := Wait(context.Background(), "k", Waiter{MaxWait: 30 * time.Millisecond, Initial: 5 * time.Millisecond, Max: 10 * time.Millisecond},
		func(context.Context) (Result, error) { return Result{RetryAfter: time.Hour}, nil })
	var le *bucket.LimitError
	if !errors.As(err, &le) || le.RetryAfter != time.Hour || !strings.Contains(le.Reason, "MaxWait") {
		t.Fatalf("MaxWait: %v", err)
	}
	// MaxWait is the limiter's own budget, not the caller's context: a
	// temporary rejection with no Cause (ADR-0033).
	if le.Permanent || le.Cause != nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("MaxWait must be temporary with no Cause: %#v", le)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("MaxWait overslept: %v", el)
	}
}

// TestWaitMaxWaitBoundsABlockedAttempt: an attempt that blocks (a database
// lock wait) sees MaxWait through its context and cannot admit late.
func TestWaitMaxWaitBoundsABlockedAttempt(t *testing.T) {
	start := time.Now()
	_, err := Wait(context.Background(), "k", Waiter{MaxWait: 50 * time.Millisecond, Initial: time.Millisecond, Max: time.Millisecond},
		func(ctx context.Context) (Result, error) {
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(2 * time.Second):
				return Result{Lease: fakeLease{}}, nil // would admit late
			}
		})
	var le *bucket.LimitError
	if !errors.As(err, &le) || !strings.Contains(le.Reason, "MaxWait") {
		t.Fatalf("blocked attempt: %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("blocked attempt ran %v past MaxWait", el)
	}
}

func TestWaitContextCanceled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := Wait(ctx, "k", Waiter{Initial: 5 * time.Millisecond, Max: 5 * time.Millisecond},
		func(context.Context) (Result, error) { return Result{}, nil })
	var le *bucket.LimitError
	if !errors.As(err, &le) || !errors.Is(err, context.DeadlineExceeded) || le.Permanent {
		t.Fatalf("ctx done: want a LimitError caused by the deadline, got %#v", err)
	}
	// A backend error caused by the caller's cancellation is reported as an
	// ended wait, not a backend failure.
	ctx2, cancel2 := context.WithCancel(context.Background())
	_, err = Wait(ctx2, "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(ctx context.Context) (Result, error) { cancel2(); return Result{}, ctx.Err() })
	if !errors.As(err, &le) || !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx canceled mid-try: want a LimitError caused by cancellation, got %#v", err)
	}
}

func TestJitterBounds(t *testing.T) {
	for range 1000 {
		if j := jitter(100); j < 50 || j > 100 {
			t.Fatalf("jitter(100) = %d", j)
		}
	}
	if jitter(0) != 1 {
		t.Fatal("jitter(0) must be positive")
	}
}

type fakeLease struct{}

func (fakeLease) Adjust(context.Context, int) error { return nil }
func (fakeLease) Release(context.Context) error     { return nil }
func (fakeLease) Lost() <-chan struct{}             { return nil }

// TestRetryAfterSaturates: a deficit whose wait exceeds int64 nanoseconds
// saturates instead of reaching an undefined float-to-int conversion
// (ADR-0034).
func TestRetryAfterSaturates(t *testing.T) {
	if got := RetryAfter(bucket.Limits{TokensPerMinute: 1}, -1e18, 1); got != time.Duration(math.MaxInt64) {
		t.Fatalf("RetryAfter = %v, want MaxInt64", got)
	}
}

// An attempt whose outcome is unknown is returned as is, never as a
// refusal, whether or not the wait has ended.
func TestWaitReturnsUnknownAsIs(t *testing.T) {
	cause := errors.New("commit ack lost")
	for name, ended := range map[string]bool{"wait live": false, "wait ended": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := Wait(ctx, "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond}, func(context.Context) (Result, error) {
				if ended {
					cancel()
				}
				return Result{}, Unknown(cause)
			})
			var le *bucket.LimitError
			if errors.As(err, &le) || !errors.Is(err, cause) || !IsUnknown(err) {
				t.Fatalf("Wait = %v, want the Unknown error as is", err)
			}
		})
	}
	// A plain error once the wait ended still reads as the ended wait.
	ctx, cancel := context.WithCancel(context.Background())
	_, err := Wait(ctx, "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond}, func(context.Context) (Result, error) {
		cancel()
		return Result{}, cause
	})
	var le *bucket.LimitError
	if !errors.As(err, &le) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait = %v, want a LimitError with the Cause", err)
	}
	if Unknown(nil) != nil || IsUnknown(cause) {
		t.Fatal("Unknown(nil) or IsUnknown on an unmarked error")
	}
}

// A transient attempt is waited out like a refusal; the wait succeeds when
// a later attempt admits (#197).
func TestWaitRetriesTransient(t *testing.T) {
	timeout := Transient(context.DeadlineExceeded)
	// transient, refusal, transient, transient, admit: the refusal resets
	// the count, so MaxTransient in a row is never reached.
	script := []error{timeout, nil, timeout, timeout, nil}
	calls := 0
	got, err := Wait(context.Background(), "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) {
			e := script[calls]
			calls++
			if e != nil {
				return Result{}, e
			}
			if calls == len(script) {
				return Result{Lease: fakeLease{}}, nil
			}
			return Result{RetryAfter: time.Millisecond}, nil
		})
	if err != nil || got == nil || calls != len(script) {
		t.Fatalf("Wait = %v, %v after %d calls, want a lease after %d", got, err, calls, len(script))
	}
}

// MaxTransient transient attempts in a row end the wait with the last
// attempt's error, not a refusal.
func TestWaitTransientInARow(t *testing.T) {
	cause := fmt.Errorf("set lock_timeout: %w", context.DeadlineExceeded)
	calls := 0
	_, err := Wait(context.Background(), "k", Waiter{MaxWait: time.Minute, Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) {
			calls++
			return Result{}, Transient(cause)
		})
	var le *bucket.LimitError
	if errors.As(err, &le) || !errors.Is(err, cause) || calls != MaxTransient {
		t.Fatalf("Wait = %v after %d calls, want the transient error after %d", err, calls, MaxTransient)
	}
	if !strings.Contains(err.Error(), "3 attempts in a row failed") {
		t.Fatalf("error %q does not say the attempts failed in a row", err)
	}
}

// Unknown wins over Transient: an attempt whose outcome is unknown ends the
// wait at once, never retried.
func TestWaitUnknownWinsOverTransient(t *testing.T) {
	cause := errors.New("commit: deadline exceeded")
	for name, marked := range map[string]error{
		"unknown(transient)": Unknown(Transient(cause)),
		"transient(unknown)": Transient(Unknown(cause)),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			_, err := Wait(context.Background(), "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
				func(context.Context) (Result, error) { calls++; return Result{}, marked })
			if calls != 1 || !IsUnknown(err) || IsTransient(err) || !errors.Is(err, cause) {
				t.Fatalf("Wait = %v after %d calls, want the Unknown error after 1", err, calls)
			}
		})
	}
	if Transient(nil) != nil || IsTransient(cause) {
		t.Fatal("Transient(nil) or IsTransient on an unmarked error")
	}
}

// The caller's context and MaxWait still end a wait that is backing off
// after a transient attempt, as a refusal.
func TestWaitTransientThenWaitEnds(t *testing.T) {
	timeout := Transient(context.DeadlineExceeded)
	_, err := Wait(context.Background(), "k", Waiter{MaxWait: 30 * time.Millisecond, Initial: time.Hour, Max: time.Hour},
		func(context.Context) (Result, error) { return Result{}, timeout })
	var le *bucket.LimitError
	if !errors.As(err, &le) || !strings.Contains(le.Reason, "MaxWait") || le.Cause != nil {
		t.Fatalf("MaxWait during transient backoff: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err = Wait(ctx, "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(context.Context) (Result, error) {
			if calls++; calls == 2 {
				cancel()
			}
			return Result{}, timeout
		})
	if !errors.As(err, &le) || !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("ctx canceled during transient attempts: %v after %d calls", err, calls)
	}
}

// A transient attempt carries no RetryAfter hint: an earlier refusal's short
// hint doesn't cap the backoff after it (it is stale), but an ended wait
// still reports the last hint.
func TestWaitTransientIgnoresStaleHint(t *testing.T) {
	var transientDone time.Time
	var gap time.Duration
	calls := 0
	_, err := Wait(context.Background(), "k", Waiter{Initial: 100 * time.Millisecond, Max: 100 * time.Millisecond},
		func(context.Context) (Result, error) {
			calls++
			switch calls {
			case 1:
				return Result{RetryAfter: time.Millisecond}, nil
			case 2:
				transientDone = time.Now()
				return Result{}, Transient(context.DeadlineExceeded)
			default:
				gap = time.Since(transientDone)
				return Result{Lease: fakeLease{}}, nil
			}
		})
	if err != nil || calls != 3 {
		t.Fatalf("Wait = %v after %d calls", err, calls)
	}
	if gap < 50*time.Millisecond { // jitter(100ms) is at least 50ms
		t.Fatalf("backoff after a transient attempt was %v: capped by the stale 1ms hint", gap)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls = 0
	_, err = Wait(ctx, "k", Waiter{Initial: time.Millisecond, Max: time.Millisecond},
		func(ctx context.Context) (Result, error) {
			calls++
			switch calls {
			case 1:
				return Result{RetryAfter: time.Hour}, nil
			case 2:
				return Result{}, Transient(context.DeadlineExceeded)
			default:
				cancel()
				return Result{}, ctx.Err()
			}
		})
	var le *bucket.LimitError
	if !errors.As(err, &le) || le.RetryAfter != time.Hour {
		t.Fatalf("ended wait after a transient attempt = %#v, want the last hint (1h)", err)
	}
}
