package anthropicvertex_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic/anthropicvertex"
)

// stalledToken is a token provider whose fetch blocks until release is
// closed and, like the fetch #214 hit, ignores its context while it does.
// It records the contexts it was given.
type stalledToken struct {
	release chan struct{}
	calls   atomic.Int32
	mu      sync.Mutex
	ctxs    []context.Context
}

func newStalledToken() *stalledToken { return &stalledToken{release: make(chan struct{})} }

func (s *stalledToken) Token(ctx context.Context) (*auth.Token, error) {
	s.calls.Add(1)
	s.mu.Lock()
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
	<-s.release
	return &auth.Token{Value: "late-token", Expiry: time.Now().Add(time.Hour)}, nil
}

// countingServer answers every request and records the Authorization header.
func countingServer(t *testing.T) (srv *httptest.Server, hits *atomic.Int32, lastAuth *atomic.Value) {
	t.Helper()
	hits, lastAuth = new(atomic.Int32), new(atomic.Value)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, msgRespJSON)
	}))
	t.Cleanup(srv.Close)
	return srv, hits, lastAuth
}

func vertexClient(t *testing.T, srvURL string, creds *auth.Credentials, hc *http.Client) *anthropic.Client {
	t.Helper()
	opts := []anthropicvertex.Option{
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(creds),
		anthropicvertex.WithBaseURL(srvURL),
	}
	if hc != nil {
		opts = append(opts, anthropicvertex.WithHTTPClient(hc))
	}
	c, err := anthropicvertex.New(opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func hi() llms.ChatRequest { return llms.ChatRequest{Messages: []llms.Message{llms.UserText("hi")}} }

// completeWithin runs Complete and fails the test if it hasn't returned
// within limit: before #214 was fixed, these calls waited for the token.
func completeWithin(t *testing.T, ctx context.Context, c *anthropic.Client) error {
	const limit = 5 * time.Second
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Complete(ctx, hi())
		errc <- err
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(limit):
		t.Fatalf("Complete did not return within %v of its context ending (#214)", limit)
		return nil
	}
}

// #214: a stalled token fetch must not outlast the request's context, for a
// deadline (a retryable timeout error) and for a cancellation (returned as
// context.Canceled), with and without an injected client. Nothing is sent,
// and once the fetch finishes its token is cached and used.
func TestStalledTokenFetchHonorsContext(t *testing.T) {
	for _, injected := range []bool{false, true} {
		name := "default client"
		if injected {
			name = "injected client"
		}
		t.Run(name, func(t *testing.T) {
			srv, hits, lastAuth := countingServer(t)
			tp := newStalledToken()
			var hc *http.Client
			if injected {
				hc = &http.Client{Transport: http.DefaultTransport}
			}
			c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: tp}), hc)

			// A deadline: a retryable timeout, as any other deadline is.
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := completeWithin(t, ctx, c)
			var pe *llms.ProviderError
			if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindTimeout || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: got %v, want a timeout *ProviderError wrapping context.DeadlineExceeded", err)
			}

			// A cancellation while a second request waits behind the first
			// fetch, which still holds the cache's lock.
			ctx2, cancel2 := context.WithCancel(context.Background())
			time.AfterFunc(50*time.Millisecond, cancel2)
			if err := completeWithin(t, ctx2, c); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: got %v, want context.Canceled", err)
			}

			// An already-ended context doesn't start a fetch.
			before := tp.calls.Load()
			done, cancel3 := context.WithCancel(context.Background())
			cancel3()
			if err := completeWithin(t, done, c); !errors.Is(err, context.Canceled) {
				t.Fatalf("ended context: got %v, want context.Canceled", err)
			}
			if got := tp.calls.Load(); got != before {
				t.Fatalf("an ended context started %d token fetches, want none", got-before)
			}
			if n := hits.Load(); n != 0 {
				t.Fatalf("server received %d requests without a token, want none", n)
			}

			// The provider was given the request's context, so a fetch that
			// honors it (as the metadata-server fetch does) stops with it.
			tp.mu.Lock()
			first := tp.ctxs[0]
			tp.mu.Unlock()
			if _, ok := first.Deadline(); !ok {
				t.Fatal("the token fetch was not given the request's context (it had no deadline)")
			}

			// The abandoned fetch finishes; its token is cached and used.
			close(tp.release)
			if err := completeWithin(t, context.Background(), c); err != nil {
				t.Fatalf("after the fetch finished: %v", err)
			}
			if got := lastAuth.Load(); got != "Bearer late-token" {
				t.Fatalf("Authorization = %v, want the fetched token", got)
			}
			if n := tp.calls.Load(); n != 1 {
				t.Fatalf("token fetched %d times, want 1 (the waiters share the cached token)", n)
			}
		})
	}
}

// failingToken fails every fetch.
type failingToken struct{}

var errTokenFetch = errors.New("token fetch failed")

func (failingToken) Token(context.Context) (*auth.Token, error) { return nil, errTokenFetch }

// A failed token fetch fails the request without sending it, and the error
// is in the chain.
func TestTokenFetchErrorNotSent(t *testing.T) {
	srv, hits, _ := countingServer(t)
	c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: failingToken{}}), nil)
	_, err := c.Complete(context.Background(), hi())
	if !errors.Is(err, errTokenFetch) {
		t.Fatalf("got %v, want the token fetch error in the chain", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("server received %d requests, want none", n)
	}
}

// The injected client's Timeout still applies, and its CheckRedirect is
// kept: a redirect it refuses is not followed.
func TestInjectedClientSettingsKept(t *testing.T) {
	var redirected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			redirected.Store(true)
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	errNoRedirect := errors.New("no redirects")
	hc := &http.Client{
		Transport:     http.DefaultTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errNoRedirect },
	}
	c := vertexClient(t, srv.URL, staticCreds(), hc)
	_, err := c.Complete(context.Background(), hi())
	if !errors.Is(err, errNoRedirect) {
		t.Fatalf("got %v, want the injected client's CheckRedirect error", err)
	}
	if redirected.Load() {
		t.Fatal("the redirect was followed")
	}
}

type staticDomain string

func (d staticDomain) GetProperty(context.Context) (string, error) { return string(d), nil }

// Credentials from another universe are refused before a token is fetched
// or anything is sent, as httptransport refuses them; the default universe
// is accepted.
func TestUniverseDomainChecked(t *testing.T) {
	for _, tc := range []struct {
		domain string
		ok     bool
	}{{"googleapis.com", true}, {"", true}, {"example-universe.test", false}} {
		srv, hits, _ := countingServer(t)
		creds := auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: staticToken{}, UniverseDomainProvider: staticDomain(tc.domain),
		})
		_, err := vertexClient(t, srv.URL, creds, nil).Complete(context.Background(), hi())
		if tc.ok && err != nil {
			t.Fatalf("universe %q: %v", tc.domain, err)
		}
		if !tc.ok && (err == nil || hits.Load() != 0) {
			t.Fatalf("universe %q: got err %v and %d requests, want an error and none", tc.domain, err, hits.Load())
		}
	}
}
