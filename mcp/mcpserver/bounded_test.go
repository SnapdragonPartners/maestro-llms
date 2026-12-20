package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeLookup accepts the tokens in good, which a test may change, and
// rejects the rest. Each lookup takes delay.
type fakeLookup struct {
	good  map[string]TokenInfo
	err   error // answers every lookup when set
	calls atomic.Int32
	delay time.Duration
	mu    sync.Mutex
}

func (f *fakeLookup) lookup(ctx context.Context, token string) (TokenInfo, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return TokenInfo{}, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return TokenInfo{}, f.err
	}
	if info, ok := f.good[token]; ok {
		return info, nil
	}
	return TokenInfo{}, fmt.Errorf("no such token %s: %w", token, ErrInvalidToken)
}

// revoke makes the lookup reject every token.
func (f *fakeLookup) revoke() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.good)
}

func (f *fakeLookup) wantCalls(t *testing.T, want int32) {
	t.Helper()
	if got := f.calls.Load(); got != want {
		t.Fatalf("lookups = %d, want %d", got, want)
	}
}

func accepting(tokens ...string) *fakeLookup {
	f := &fakeLookup{good: make(map[string]TokenInfo)}
	for _, tok := range tokens {
		f.good[tok] = TokenInfo{Subject: tok, Expiration: time.Now().Add(time.Hour)}
	}
	return f
}

const (
	accepted = "accepted"
	rejected = "rejected"
	busy     = "busy"
	failed   = "failed"
)

// result verifies token and names the outcome.
func result(t *testing.T, v TokenVerifier, token string) string {
	t.Helper()
	info, err := v(t.Context(), token, nil)
	switch {
	case err == nil && info.Subject == token:
		return accepted
	case errors.Is(err, ErrInvalidToken):
		if strings.Contains(err.Error(), token) {
			t.Errorf("error %q has the token", err)
		}
		return rejected
	case errors.Is(err, ErrVerifierBusy):
		return busy
	default:
		return failed
	}
}

func want(t *testing.T, v TokenVerifier, token, outcome string) {
	t.Helper()
	if got := result(t, v, token); got != outcome {
		t.Fatalf("token %.20s: %s, want %s", token, got, outcome)
	}
}

// TestBoundedRevocation: by default every request is looked up, so a
// revocation shows on the next one; with AcceptedTTL it shows once that ends.
func TestBoundedRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		v := BoundedVerifier(f.lookup, BoundOptions{})
		want(t, v, "a", accepted)
		want(t, v, "a", accepted)
		f.wantCalls(t, 2)
		f.revoke()
		want(t, v, "a", rejected)
	})
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		v := BoundedVerifier(f.lookup, BoundOptions{AcceptedTTL: time.Minute})
		want(t, v, "a", accepted)
		f.revoke()
		time.Sleep(time.Minute - 1)
		want(t, v, "a", accepted)
		f.wantCalls(t, 1)
		time.Sleep(time.Nanosecond)
		want(t, v, "a", rejected)
	})
}

// TestBoundedAcceptedTTLEndsAtExpiration: a token isn't served from memory
// past its own expiration.
func TestBoundedAcceptedTTLEndsAtExpiration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		v := BoundedVerifier(f.lookup, BoundOptions{AcceptedTTL: 24 * time.Hour})
		want(t, v, "a", accepted)
		f.revoke()
		time.Sleep(time.Hour - 1)
		want(t, v, "a", accepted)
		time.Sleep(time.Nanosecond)
		want(t, v, "a", rejected)
	})
}

func TestBoundedRejectedTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting()
		v := BoundedVerifier(f.lookup, BoundOptions{})
		want(t, v, "x", rejected)
		time.Sleep(defaultRejectedTTL - 1)
		want(t, v, "x", rejected)
		f.wantCalls(t, 1)
		time.Sleep(time.Nanosecond)
		want(t, v, "x", rejected)
		f.wantCalls(t, 2)
	})
	f := accepting()
	v := BoundedVerifier(f.lookup, BoundOptions{RejectedTTL: -1})
	want(t, v, "x", rejected)
	want(t, v, "x", rejected)
	f.wantCalls(t, 2)
}

// TestBoundedServerErrorNotRemembered: a lookup that couldn't decide fails
// the request and is tried again on the next.
func TestBoundedServerErrorNotRemembered(t *testing.T) {
	f := accepting("a")
	f.err = errors.New("database down")
	v := BoundedVerifier(f.lookup, BoundOptions{AcceptedTTL: time.Minute})
	if _, err := v(t.Context(), "a", nil); err == nil || !strings.Contains(err.Error(), "database down") || errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want the lookup's own", err)
	}
	f.err = nil
	want(t, v, "a", accepted)
}

func TestBoundedTokenSize(t *testing.T) {
	long := strings.Repeat("a", defaultMaxTokenBytes)
	f := accepting(long, long+"a")
	v := BoundedVerifier(f.lookup, BoundOptions{})
	want(t, v, long, accepted)
	want(t, v, long+"a", rejected)
	f.wantCalls(t, 1)
}

// TestBoundedFlood: bogus tokens use up the lookup rate, which refuses new
// tokens but not one accepted before, though that one is looked up each time.
func TestBoundedFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("old", "new")
		v := BoundedVerifier(f.lookup, BoundOptions{LookupBurst: 3, LookupEvery: time.Second, MaxConcurrent: 1})
		want(t, v, "old", accepted)
		want(t, v, "x1", rejected)
		want(t, v, "x2", rejected)
		want(t, v, "x3", busy)
		want(t, v, "new", busy)
		want(t, v, "x1", rejected) // from memory
		for range 10 {
			want(t, v, "old", accepted)
		}
		f.wantCalls(t, 13)
		time.Sleep(time.Second)
		want(t, v, "new", accepted)
		want(t, v, "x3", busy)

		// Once expired, it is limited like any other.
		f.mu.Lock()
		f.good["old"] = TokenInfo{Subject: "old", Expiration: time.Now().Add(time.Second)}
		f.mu.Unlock()
		want(t, v, "old", accepted)
		time.Sleep(time.Second)
		want(t, v, "x4", rejected)
		want(t, v, "old", busy)
	})
}

// TestBoundedRevokedIsLimited: a token the lookup stops accepting loses its
// exemption from the limits.
func TestBoundedRevokedIsLimited(t *testing.T) {
	f := accepting("a")
	v := BoundedVerifier(f.lookup, BoundOptions{LookupBurst: 1, LookupEvery: time.Hour, RejectedTTL: -1})
	want(t, v, "a", accepted)
	f.revoke()
	want(t, v, "a", rejected)
	want(t, v, "a", busy)
}

// TestBoundedConcurrency: with every slot taken, a new token fails at once,
// and one accepted before is still looked up.
func TestBoundedConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("old", "slow")
		v := BoundedVerifier(f.lookup, BoundOptions{MaxConcurrent: 1})
		want(t, v, "old", accepted)
		f.delay = time.Second
		slow := make(chan string, 1)
		go func() { slow <- result(t, v, "slow") }()
		synctest.Wait()
		start := time.Now()
		want(t, v, "new", busy)
		if d := time.Since(start); d != 0 {
			t.Errorf("busy after %v, want at once", d)
		}
		want(t, v, "old", accepted)
		if got := <-slow; got != accepted {
			t.Errorf("slow token: %s", got)
		}
	})
}

// TestBoundedMerged: callers with one token share a lookup, and one that
// gives up returns at once without ending it, even the one that started it.
func TestBoundedMerged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		f.delay = time.Second
		v := BoundedVerifier(f.lookup, BoundOptions{})
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := v(ctx, "a", nil); !errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalidToken) {
				t.Errorf("canceled caller: %v", err)
			}
			if d := time.Since(start); d != 100*time.Millisecond {
				t.Errorf("canceled caller returned after %v", d)
			}
		})
		synctest.Wait()
		for range 5 {
			wg.Go(func() {
				if got := result(t, v, "a"); got != accepted {
					t.Errorf("waiting caller: %s", got)
				}
			})
		}
		time.Sleep(100 * time.Millisecond)
		cancel()
		wg.Wait()
		f.wantCalls(t, 1)
	})
}

func TestBoundedLookupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		f.delay = time.Minute
		v := BoundedVerifier(f.lookup, BoundOptions{})
		start := time.Now()
		if _, err := v(t.Context(), "a", nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the timeout", err)
		}
		if d := time.Since(start); d != defaultLookupTimeout {
			t.Errorf("took %v", d)
		}
	})
}

// TestBoundedOnReject: every rejection is reported with a reason that is the
// lookup's own only when it gave a RejectedError, never its error text.
func TestBoundedOnReject(t *testing.T) {
	var got []RejectedError
	v := BoundedVerifier(func(_ context.Context, token string) (TokenInfo, error) {
		if token == "tok-1" {
			return TokenInfo{}, fmt.Errorf("grant for %s: %w", token, &RejectedError{Reason: "grant revoked"})
		}
		return TokenInfo{}, fmt.Errorf("unknown token %s: %w", token, ErrInvalidToken)
	}, BoundOptions{MaxTokenBytes: 10, OnReject: func(_ context.Context, r *RejectedError) {
		got = append(got, *r)
		r.Reason = "changed" // must not reach the cache
	}})
	for _, token := range []string{"tok-1", "tok-1", "tok-2", "tok-2", "far too long"} {
		if _, err := v(t.Context(), token, nil); !errors.Is(err, ErrInvalidToken) || strings.Contains(err.Error(), "changed") {
			t.Errorf("%s: %v, want a rejection OnReject can't change", token, err)
		}
	}
	wanted := []RejectedError{{Reason: "grant revoked"}, {Reason: "grant revoked", Cached: true},
		{Reason: reasonRejected}, {Reason: reasonRejected, Cached: true}, {Reason: reasonTooLong}}
	if fmt.Sprint(got) != fmt.Sprint(wanted) {
		t.Errorf("rejections %v, want %v", got, wanted)
	}
}

// TestBoundedTTLCountsFromLookupStart: the answer may be as old as the start
// of its lookup, so a slow lookup doesn't extend a revoked token's life.
func TestBoundedTTLCountsFromLookupStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var revoked atomic.Bool
		v := BoundedVerifier(func(context.Context, string) (TokenInfo, error) {
			if revoked.Load() {
				return TokenInfo{}, ErrInvalidToken
			}
			time.Sleep(2 * time.Second) // the grant has been read; the answer is slow
			return TokenInfo{Subject: "a", Expiration: time.Now().Add(time.Hour)}, nil
		}, BoundOptions{AcceptedTTL: 3 * time.Second})
		want(t, v, "a", accepted)
		revoked.Store(true)
		time.Sleep(time.Second - time.Nanosecond)
		want(t, v, "a", accepted)
		time.Sleep(time.Nanosecond)
		want(t, v, "a", rejected)
	})
}

// TestBoundedLookupIgnoresContext: requests stop waiting at the timeout, the
// late answer isn't used, and the lookup keeps its slot until it returns.
func TestBoundedLookupIgnoresContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		v := BoundedVerifier(func(context.Context, string) (TokenInfo, error) {
			if calls.Add(1) == 1 {
				time.Sleep(3 * time.Second)
			}
			return TokenInfo{Subject: "a", Expiration: time.Now().Add(time.Hour)}, nil
		}, BoundOptions{LookupTimeout: time.Second, MaxConcurrent: 1, AcceptedTTL: time.Hour})
		start := time.Now()
		if _, err := v(t.Context(), "a", nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the timeout", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("waited %v, want 1s", d)
		}
		want(t, v, "b", busy)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		want(t, v, "a", accepted)
		if calls.Load() != 2 {
			t.Errorf("lookups = %d, want 2: the late answer was remembered", calls.Load())
		}
	})
}

// badError panics when it is inspected.
type badError struct{}

func (badError) Error() string { return "bad" }
func (badError) Is(error) bool { panic("inspecting top-secret") }

// TestBoundedPanic: a panic anywhere in the shared lookup reaches the caller,
// not a goroutine of its own, gives its slot back, and doesn't quote a value
// that could hold the token.
func TestBoundedPanic(t *testing.T) {
	for _, tt := range []struct {
		name, says string
		lookup     TokenLookup
	}{
		{"string", "a string", func(context.Context, string) (TokenInfo, error) { panic("bad token top-secret") }},
		{"error", "a *errors.errorString", func(context.Context, string) (TokenInfo, error) { panic(errors.New("top-secret")) }},
		{"runtime error", "a runtime.boundsError", func(_ context.Context, token string) (TokenInfo, error) {
			return TokenInfo{Subject: strings.Split(token, ".")[1]}, nil
		}},
		{"nil runtime error", "a *runtime.TypeAssertionError", func(context.Context, string) (TokenInfo, error) {
			panic((*runtime.TypeAssertionError)(nil)) // its Error method panics
		}},
		{"goexit", "a <nil>", func(context.Context, string) (TokenInfo, error) { runtime.Goexit(); return TokenInfo{}, nil }},
		{"error inspection", "a string", func(context.Context, string) (TokenInfo, error) { return TokenInfo{}, badError{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := BoundedVerifier(tt.lookup, BoundOptions{MaxConcurrent: 1})
			for range 2 {
				func() {
					defer func() {
						got := fmt.Sprint(recover())
						if !strings.Contains(got, tt.says) || !strings.Contains(got, "goroutine ") {
							t.Errorf("recovered %.200s, want %q and the stack", got, tt.says)
						}
						if strings.Contains(got, "top-secret") {
							t.Errorf("the panic quotes the token: %.200s", got)
						}
					}()
					_, _ = v(t.Context(), "top-secret", nil)
				}()
			}
		})
	}
}

// asError is a server error whose As claims to be a rejection.
type asError struct{}

func (asError) Error() string { return "database down" }
func (asError) As(target any) bool {
	if rej, ok := target.(**RejectedError); ok {
		*rej = &RejectedError{Reason: "not really"}
		return true
	}
	return false
}

// TestBoundedServerErrorStaysOne: only ErrInvalidToken makes an error the
// token's fault, whatever its As method says.
func TestBoundedServerErrorStaysOne(t *testing.T) {
	v := BoundedVerifier(func(context.Context, string) (TokenInfo, error) { return TokenInfo{}, asError{} }, BoundOptions{})
	if _, err := v(t.Context(), "a", nil); err == nil || errors.Is(err, ErrInvalidToken) || errors.As(err, new(*RejectedError)) {
		t.Errorf("err = %v, want a server error", err)
	}
}

// TestBoundedLateAnswerByTheClock: the deadline is the clock's, even if the
// context hasn't noticed it yet.
func TestBoundedLateAnswerByTheClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := accepting("a")
		b := &bounded{accepted: map[tokenKey]acceptedToken{}, opts: BoundOptions{LookupTimeout: time.Second}}
		b.lookup = func(_ context.Context, token string) (TokenInfo, error) {
			time.Sleep(time.Second) // exactly the deadline: whether ctx has ended is a race
			return f.good[token], nil
		}
		if out := b.resolve(t.Context(), tokenKey{}, "a"); !errors.Is(out.err, context.DeadlineExceeded) || len(b.accepted) != 0 {
			t.Errorf("outcome %+v, remembered %d, want a timeout and nothing remembered", out, len(b.accepted))
		}
	})
}

// TestBoundedStuckLookup: requests that join a lookup that never returns
// leave nothing behind when they give up.
func TestBoundedStuckLookup(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	v := BoundedVerifier(func(context.Context, string) (TokenInfo, error) { <-stuck; return TokenInfo{}, ErrInvalidToken }, BoundOptions{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := v(ctx, "a", nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for range 50_000 {
		_, _ = v(ctx, "a", nil)
	}
	if after := heap(); after > before+1<<20 {
		t.Errorf("%d bytes kept after 50,000 requests left", after-before)
	}
}

// TestBoundedNilRejectedError: a typed nil is still a rejection.
func TestBoundedNilRejectedError(t *testing.T) {
	v := BoundedVerifier(func(context.Context, string) (TokenInfo, error) {
		var rej *RejectedError
		return TokenInfo{}, rej
	}, BoundOptions{})
	if _, err := v(t.Context(), "a", nil); !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), reasonRejected) {
		t.Errorf("err = %v, want a rejection", err)
	}
}

// TestBoundedMemory: the tables don't grow past their bound, and making room
// drops expired entries before live ones.
func TestBoundedMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &bounded{accepted: map[tokenKey]acceptedToken{}, rejected: map[tokenKey]rejectedToken{}}
		b.opts.RejectedTTL = time.Minute
		key := func(i int) tokenKey { return tokenKey{byte(i), byte(i >> 8), byte(i >> 16)} }
		b.accept(key(0), &TokenInfo{Expiration: time.Now().Add(time.Hour)}, time.Now())
		for i := 1; i < maxRemembered; i++ {
			b.accept(key(i), &TokenInfo{Expiration: time.Now().Add(time.Minute)}, time.Now())
		}
		time.Sleep(time.Minute)
		b.accept(key(maxRemembered), &TokenInfo{Expiration: time.Now().Add(time.Hour)}, time.Now())
		if _, ok := b.accepted[key(0)]; len(b.accepted) != 2 || !ok {
			t.Errorf("%d accepted tokens, want the 2 live ones", len(b.accepted))
		}
		for i := range maxRemembered + 10 {
			b.accept(key(i), &TokenInfo{Expiration: time.Now().Add(time.Hour)}, time.Now())
		}
		for i := range maxRemembered + 10 {
			b.forget(key(-1-i), "")
		}
		if len(b.accepted) > maxRemembered || len(b.rejected) > maxRemembered {
			t.Errorf("%d accepted, %d rejected, want at most %d", len(b.accepted), len(b.rejected), maxRemembered)
		}
	})
}

// fickleError is a server error the first time it is asked, and then calls
// again, whose result is the second answer.
type fickleError struct {
	again func() bool
	asked atomic.Int32
	told  atomic.Int32
}

func (e *fickleError) Is(target error) bool {
	if target != ErrInvalidToken { //nolint:errorlint // an Is method compares
		return false
	}
	return e.asked.Add(1) > 1 && e.again()
}

func (e *fickleError) Error() string {
	if e.told.Add(1) > 1 {
		return "changed"
	}
	return "database down"
}

// TestBoundedErrorInspectedOnce: past the lookup's goroutine, nothing in the
// package asks its error anything, so it can't turn a 500 into a 401, panic
// with the token, or change its text.
func TestBoundedErrorInspectedOnce(t *testing.T) {
	for name, again := range map[string]func() bool{
		"changes its mind": func() bool { return true },
		"panics":           func() bool { panic("top-secret") },
	} {
		t.Run(name, func(t *testing.T) {
			lookupErr := &fickleError{again: again}
			var reported error
			a := validAuth()
			inner := BoundedVerifier(func(context.Context, string) (TokenInfo, error) { return TokenInfo{}, lookupErr }, BoundOptions{})
			a.Verifier = func(ctx context.Context, token string, r *http.Request) (TokenInfo, error) {
				info, err := inner(ctx, token, r)
				if err != nil {
					err = fmt.Errorf("outer: %w", err) // an app's wrapper changes nothing
				}
				return info, err
			}
			s, err := New(nil, Options{Auth: a, OnError: func(_ context.Context, err error) { reported = err }})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", http.NoBody)
			req.Header.Set("Authorization", "Bearer top-secret")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status %d, want 500", rec.Code)
			}
			if reported == nil || !strings.HasSuffix(reported.Error(), "database down") {
				t.Errorf("reported %v, want the lookup's text", reported)
			}
		})
	}
}

// TestBoundedWrappedRejection: a verifier around a bounded one can still
// turn its server error into a rejection.
func TestBoundedWrappedRejection(t *testing.T) {
	inner := BoundedVerifier(func(context.Context, string) (TokenInfo, error) {
		return TokenInfo{}, errors.New("database down")
	}, BoundOptions{})
	for want, wrap := range map[int]func(error) error{
		http.StatusUnauthorized:        func(err error) error { return errors.Join(ErrInvalidToken, err) },
		http.StatusInternalServerError: func(err error) error { return fmt.Errorf("outer: %w", err) },
	} {
		a := validAuth()
		a.Verifier = func(ctx context.Context, token string, r *http.Request) (TokenInfo, error) {
			_, err := inner(ctx, token, r)
			return TokenInfo{}, wrap(err)
		}
		s, err := New(nil, Options{Auth: a})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", http.NoBody)
		req.Header.Set("Authorization", "Bearer t")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want || (rec.Header().Get("WWW-Authenticate") != "") != (want == http.StatusUnauthorized) {
			t.Errorf("status %d, challenge %q, want %d", rec.Code, rec.Header().Get("WWW-Authenticate"), want)
		}
	}
}

// TestBoundedOverHTTP: the outcomes reach the client as 401 and 500, the
// latter reported to OnError, and a nil lookup is refused by New.
func TestBoundedOverHTTP(t *testing.T) {
	f := accepting()
	var reported atomic.Int32
	url := serveHTTP(t, &Auth{
		Verifier:             BoundedVerifier(f.lookup, BoundOptions{LookupBurst: 1, LookupEvery: time.Hour}),
		Audience:             "aud",
		AuthorizationServers: []string{"https://as.example.com"},
	}, Options{OnError: func(_ context.Context, err error) {
		if errors.Is(err, ErrVerifierBusy) {
			reported.Add(1)
		}
	}})
	host := strings.TrimPrefix(url, "http://")
	if status, _ := post(t, url+"/mcp", host, "x1"); status != http.StatusUnauthorized {
		t.Errorf("rejected token: %d, want 401", status)
	}
	if status, _ := post(t, url+"/mcp", host, "x2"); status != http.StatusInternalServerError || reported.Load() != 1 {
		t.Errorf("busy: %d, reported %d, want 500 and 1", status, reported.Load())
	}
	a := validAuth()
	a.Verifier = BoundedVerifier(nil, BoundOptions{})
	if _, err := New(nil, Options{Auth: a}); err == nil {
		t.Error("New accepted a nil lookup")
	}
}
