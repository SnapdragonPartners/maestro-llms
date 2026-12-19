package mcpserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Defaults for BoundOptions.
const (
	defaultMaxTokenBytes = 4 << 10
	defaultLookupTimeout = 5 * time.Second
	defaultMaxConcurrent = 8
	defaultLookupBurst   = 20
	defaultLookupEvery   = 100 * time.Millisecond
	defaultRejectedTTL   = time.Minute
)

const (
	// maxRemembered bounds each of a verifier's two token tables.
	maxRemembered = 4096
	// noExpiryKnown is how long an accepted token without an expiration
	// stays known after its last lookup.
	noExpiryKnown = time.Hour
)

// Fixed RejectedError reasons, for rejections the lookup gave no reason for.
const (
	reasonTooLong  = "token too long"
	reasonRejected = "rejected"
)

// ErrVerifierBusy is what a BoundedVerifier returns when its lookup limits
// are full. It isn't the token's fault, so the client gets a 500, not a 401.
var ErrVerifierBusy = errors.New("mcpserver: token lookup limits are full")

// TokenLookup checks a token and returns what it asserts, like a
// TokenVerifier (an error wrapping ErrInvalidToken is the token's fault, any
// other is the server's), but gets no request: its result is shared between
// requests that carry the same token. It should honor ctx: requests stop
// waiting when ctx ends, but one that runs on keeps its place in the limits,
// and its late answer is discarded. It must not change the TokenInfo's slices
// or map after returning it.
type TokenLookup func(ctx context.Context, token string) (TokenInfo, error)

// RejectedError is a token's rejection. It wraps ErrInvalidToken. A
// TokenLookup may return one to say why.
type RejectedError struct {
	// Reason is a fixed description, safe to log: never put any part of the
	// token in it.
	Reason string
	// Cached is set when the answer came from the rejected-token cache.
	Cached bool
}

func (e *RejectedError) Error() string { return "mcpserver: token rejected: " + e.Reason }

func (*RejectedError) Unwrap() error { return ErrInvalidToken }

// lookupError is a lookup's error already found to be the server's fault, and
// its text. Requests share it, so neither is worked out again from err.
// OnError can still unwrap it.
type lookupError struct {
	err  error
	text string
}

func (e *lookupError) Error() string { return e.text }

func (e *lookupError) Unwrap() error { return e.err }

// BoundOptions configure BoundedVerifier. A zero field takes its default,
// and so does a negative one unless its comment says otherwise.
type BoundOptions struct {
	// OnReject receives every rejection, cached ones included, and may be
	// called concurrently. Anyone can cause one, so an app that logs them
	// should limit how often. Optional.
	OnReject func(ctx context.Context, rejected *RejectedError)
	// AcceptedTTL is how long an accepted token is served from memory,
	// counted from when its lookup started and never past its Expiration,
	// and so how long a revoked one can keep working.
	// Zero or negative looks the token up on every request, so a revocation
	// takes effect at once.
	AcceptedTTL time.Duration
	// RejectedTTL is how long a rejected token is answered from memory.
	// Default 1 minute; negative doesn't remember rejected tokens.
	RejectedTTL time.Duration
	// LookupTimeout bounds one lookup, and how long a request waits for one,
	// even if the lookup ignores its context. Default 5 seconds.
	LookupTimeout time.Duration
	// LookupEvery and LookupBurst limit lookups of tokens this verifier
	// hasn't accepted before: LookupBurst at once, then one per LookupEvery.
	// Defaults 20 and 100 milliseconds.
	LookupEvery time.Duration
	LookupBurst int
	// MaxConcurrent caps those lookups in flight. Default 8.
	MaxConcurrent int
	// MaxTokenBytes rejects a longer token without a lookup. Default 4 KiB.
	MaxTokenBytes int
}

// BoundedVerifier makes a TokenVerifier of lookup that bounds what the
// tokens anyone on the internet can send may cost (ADR-0055):
//
//   - a token over MaxTokenBytes is rejected without a lookup;
//   - concurrent requests with one token share one lookup, and a caller that
//     gives up doesn't end it for the others;
//   - lookups of tokens not accepted before are limited in rate and number,
//     and fail with ErrVerifierBusy rather than wait;
//   - a rejected token is answered from memory for RejectedTTL, and an
//     accepted one, only if the app asks for it, for AcceptedTTL.
//
// Tokens accepted before, and not expired, skip the lookup limits, so a
// flood of bogus tokens doesn't lock out clients already connected, even
// with every request looked up. Tokens are remembered only by their SHA-256.
// The state is per process. A TokenInfo may be shared between requests.
//
// It returns nil for a nil lookup, which New refuses.
func BoundedVerifier(lookup TokenLookup, opts BoundOptions) TokenVerifier {
	if lookup == nil {
		return nil
	}
	opts.setDefaults()
	b := &bounded{
		lookup:   lookup,
		opts:     opts,
		limiter:  rate.NewLimiter(rate.Every(opts.LookupEvery), opts.LookupBurst),
		slots:    make(chan struct{}, opts.MaxConcurrent),
		accepted: make(map[tokenKey]acceptedToken),
		rejected: make(map[tokenKey]rejectedToken),
		flights:  make(map[tokenKey]*flight),
	}
	return b.verify
}

func (o *BoundOptions) setDefaults() {
	if o.RejectedTTL == 0 {
		o.RejectedTTL = defaultRejectedTTL
	}
	if o.LookupTimeout <= 0 {
		o.LookupTimeout = defaultLookupTimeout
	}
	if o.LookupEvery <= 0 {
		o.LookupEvery = defaultLookupEvery
	}
	if o.LookupBurst <= 0 {
		o.LookupBurst = defaultLookupBurst
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = defaultMaxConcurrent
	}
	if o.MaxTokenBytes <= 0 {
		o.MaxTokenBytes = defaultMaxTokenBytes
	}
}

// tokenKey identifies a token without keeping it.
type tokenKey [sha256.Size]byte

// acceptedToken is a token the lookup accepted: served from memory until
// fresh, and exempt from the lookup limits until known.
type acceptedToken struct {
	fresh, known time.Time
	info         TokenInfo
}

type rejectedToken struct {
	until  time.Time
	reason string
}

type bounded struct {
	lookup   TokenLookup
	limiter  *rate.Limiter
	slots    chan struct{}
	accepted map[tokenKey]acceptedToken
	rejected map[tokenKey]rejectedToken
	flights  map[tokenKey]*flight
	opts     BoundOptions
	mu       sync.Mutex // guards the maps
}

// outcome is an answer about a token: one of panicked, rejection and err, or
// info when none is set.
type outcome struct {
	err       error          // the server's fault
	rejection *RejectedError // the token's fault
	panicked  string         // describes the lookup's panic
	info      TokenInfo
}

// flight is one running lookup. Requests with its token wait for done and
// then read out; one that stops waiting leaves nothing behind.
type flight struct {
	done chan struct{}
	out  outcome
}

func (b *bounded) verify(ctx context.Context, token string, _ *http.Request) (TokenInfo, error) {
	if len(token) > b.opts.MaxTokenBytes {
		return TokenInfo{}, b.reject(ctx, &RejectedError{Reason: reasonTooLong})
	}
	out := b.answer(ctx, token)
	switch {
	case out.panicked != "":
		panic(out.panicked) // in the request's goroutine, where net/http recovers it
	case out.rejection != nil:
		return TokenInfo{}, b.reject(ctx, out.rejection)
	case out.err != nil:
		return TokenInfo{}, out.err
	}
	return out.info, nil
}

func (b *bounded) reject(ctx context.Context, rej *RejectedError) error {
	if b.opts.OnReject != nil {
		own := *rej // rej is shared with the lookup's other callers
		b.opts.OnReject(ctx, &own)
	}
	return rej
}

// answer answers from memory, or waits for the token's lookup, at most
// LookupTimeout.
func (b *bounded) answer(ctx context.Context, token string) outcome {
	f, out := b.join(ctx, token)
	if f == nil {
		return out
	}
	wait, cancel := context.WithTimeout(ctx, b.opts.LookupTimeout)
	defer cancel()
	select {
	case <-f.done:
		return f.out
	case <-wait.Done():
		return outcome{err: fmt.Errorf("mcpserver: token lookup: %w", context.Cause(wait))}
	}
}

// join returns the token's running lookup, starting one if there is none and
// the limits allow it. If no lookup is needed or allowed the flight is nil,
// and the outcome is the answer.
func (b *bounded) join(ctx context.Context, token string) (*flight, outcome) {
	key := tokenKey(sha256.Sum256([]byte(token)))
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	known := false
	if a, ok := b.accepted[key]; ok {
		if now.Before(a.fresh) {
			return nil, outcome{info: a.info}
		}
		known = now.Before(a.known)
	}
	if r, ok := b.rejected[key]; ok && now.Before(r.until) {
		return nil, outcome{rejection: &RejectedError{Reason: r.reason, Cached: true}}
	}
	if f, ok := b.flights[key]; ok {
		return f, outcome{}
	}
	release := func() {}
	if !known {
		select {
		case b.slots <- struct{}{}:
			release = func() { <-b.slots }
		default:
			return nil, outcome{err: ErrVerifierBusy}
		}
		if !b.limiter.Allow() {
			release()
			return nil, outcome{err: ErrVerifierBusy}
		}
	}
	f := &flight{done: make(chan struct{})}
	b.flights[key] = f
	go b.fly(context.WithoutCancel(ctx), f, key, token, release)
	return f, outcome{}
}

// fly runs a flight to its end, however the lookup ends: by returning, by a
// panic, or by runtime.Goexit. It is the only place that touches what the
// app's lookup returned or panicked with, because that may run the app's own
// code (an error's Is, As and Error methods), which may panic too.
func (b *bounded) fly(ctx context.Context, f *flight, key tokenKey, token string, release func()) {
	returned := false
	defer func() {
		r := recover()
		if !returned {
			// The value is not quoted, or its methods called: net/http logs
			// this text, and the value might hold the token.
			f.out = outcome{panicked: fmt.Sprintf("mcpserver: token lookup panicked with a %T\n\n%s", r, debug.Stack())}
		}
		release()
		b.mu.Lock()
		delete(b.flights, key)
		b.mu.Unlock()
		close(f.done)
	}()
	f.out = b.resolve(ctx, key, token)
	returned = true
}

// resolve looks the token up and remembers the answer.
func (b *bounded) resolve(ctx context.Context, key tokenKey, token string) outcome {
	start := time.Now()
	deadline := start.Add(b.opts.LookupTimeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	info, err := b.lookup(ctx, token)
	switch {
	case !time.Now().Before(deadline): // too late to act on; ctx.Err can lag behind the clock
		return outcome{err: fmt.Errorf("mcpserver: token lookup: %w", context.DeadlineExceeded)}
	case err == nil:
		b.accept(key, &info, start)
		return outcome{info: info}
	case errors.Is(err, ErrInvalidToken):
		rej := &RejectedError{Reason: reasonRejected}
		var given *RejectedError
		if errors.As(err, &given) && given != nil && given.Reason != "" {
			rej.Reason = given.Reason
		}
		b.forget(key, rej.Reason)
		return outcome{rejection: rej}
	}
	return outcome{err: &lookupError{err: err, text: err.Error()}}
}

// accept remembers a token whose lookup started at start: the answer may be
// as old as that, so freshness counts from it.
func (b *bounded) accept(key tokenKey, info *TokenInfo, start time.Time) {
	now := time.Now()
	a := acceptedToken{known: info.Expiration}
	if info.Expiration.IsZero() {
		a.known = now.Add(max(noExpiryKnown, b.opts.AcceptedTTL))
	}
	if b.opts.AcceptedTTL > 0 {
		a.info = *info
		a.fresh = start.Add(b.opts.AcceptedTTL)
		if a.fresh.After(a.known) {
			a.fresh = a.known
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.rejected, key)
	makeRoom(b.accepted, key, func(a acceptedToken) bool { return !now.Before(a.known) })
	b.accepted[key] = a
}

// forget drops a token the lookup rejected, and remembers the rejection.
func (b *bounded) forget(key tokenKey, reason string) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.accepted, key)
	if b.opts.RejectedTTL <= 0 {
		return
	}
	makeRoom(b.rejected, key, func(r rejectedToken) bool { return !now.Before(r.until) })
	b.rejected[key] = rejectedToken{until: now.Add(b.opts.RejectedTTL), reason: reason}
}

// makeRoom keeps m under maxRemembered before key is added: it drops the
// expired entries and, if there are none, an arbitrary one.
func makeRoom[V any](m map[tokenKey]V, key tokenKey, expired func(V) bool) {
	if _, ok := m[key]; ok || len(m) < maxRemembered {
		return
	}
	for k, v := range m {
		if expired(v) {
			delete(m, k)
		}
	}
	for k := range m {
		if len(m) < maxRemembered {
			return
		}
		delete(m, k)
	}
}
