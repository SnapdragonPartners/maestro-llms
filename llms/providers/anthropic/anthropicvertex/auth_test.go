package anthropicvertex_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic/anthropicvertex"
)

// entry signals, once, that a fake credential call has started, so a test
// can end a request's context only after its lookup certainly reached the
// credentials, instead of hoping a short timeout is long enough.
type entry struct {
	once sync.Once
	ch   chan struct{}
}

func newEntry() *entry { return &entry{ch: make(chan struct{})} }

func (e *entry) enter() { e.once.Do(func() { close(e.ch) }) }

// cancelOnEntry returns a context cancelled as soon as e signals. If e
// never signals, a watchdog cancels it after 5 s and fails the test.
func cancelOnEntry(t *testing.T, e *entry) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		select {
		case <-e.ch:
		case <-time.After(5 * time.Second):
			t.Errorf("the credentials were never called")
		}
		cancel()
	}()
	return ctx
}

// stalledToken is a token provider whose fetch blocks until release is
// closed and, like the fetch #214 hit, ignores its context while it does.
// It records the contexts it was given.
type stalledToken struct {
	release chan struct{}
	entered *entry
	calls   atomic.Int32
	mu      sync.Mutex
	ctxs    []context.Context
}

func newStalledToken() *stalledToken {
	return &stalledToken{release: make(chan struct{}), entered: newEntry()}
}

func (s *stalledToken) Token(ctx context.Context) (*auth.Token, error) {
	s.calls.Add(1)
	s.mu.Lock()
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
	s.entered.enter()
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
// and once the fetch finishes its token is cached and used. The provider is
// wrapped in the auth library's cache, as credentials.DetectDefault's are,
// so the second request also waits behind the cache's lock.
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
			c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: auth.NewCachedTokenProvider(tp, nil),
			}), hc)

			// A cancellation while the fetch stalls: the request returns at
			// once, though the provider ignores its context.
			if err := completeWithin(t, cancelOnEntry(t, tp.entered), c); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: got %v, want context.Canceled", err)
			}

			// A deadline while a second request waits behind that fetch,
			// which still holds the lookup slot and the cache's lock: a
			// retryable timeout, as any other deadline is.
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := completeWithin(t, ctx, c)
			var pe *llms.ProviderError
			if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindTimeout || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: got %v, want a timeout *ProviderError wrapping context.DeadlineExceeded", err)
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
			ctxs := tp.ctxs
			tp.mu.Unlock()
			if len(ctxs) != 1 || ctxs[0].Err() == nil {
				t.Fatalf("token fetch contexts %v: want one, the cancelled request's", ctxs)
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

// The injected client's CheckRedirect is kept: a redirect it refuses is not
// followed.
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

// Credentials from another universe than the configured one
// (GOOGLE_CLOUD_UNIVERSE_DOMAIN, default googleapis.com) are refused before
// a token is fetched or anything is sent, as Google's transports refuse
// them (Codex round 3: the configured universe, not only the default).
func TestUniverseDomainChecked(t *testing.T) {
	for _, tc := range []struct {
		configured, domain string
		ok                 bool
	}{
		{"", "googleapis.com", true},
		{"", "", true},
		{"", "example-universe.test", false},
		{"example-universe.test", "googleapis.com", false},
		{"example-universe.test", "", false},
		{"example-universe.test", "example-universe.test", true},
	} {
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.configured)
		srv, hits, _ := countingServer(t)
		creds := auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: staticToken{}, UniverseDomainProvider: staticDomain(tc.domain),
		})
		_, err := vertexClient(t, srv.URL, creds, nil).Complete(context.Background(), hi())
		if tc.ok && err != nil {
			t.Fatalf("configured %q, credentials %q: %v", tc.configured, tc.domain, err)
		}
		if !tc.ok && (err == nil || hits.Load() != 0) {
			t.Fatalf("configured %q, credentials %q: got err %v and %d requests, want an error and none", tc.configured, tc.domain, err, hits.Load())
		}
	}
}

// failAfterRelease fails every fetch: the first after release is closed,
// ignoring its context, the rest at once.
type failAfterRelease struct {
	release chan struct{}
	entered *entry
	calls   atomic.Int32
}

func (f *failAfterRelease) Token(context.Context) (*auth.Token, error) {
	f.calls.Add(1)
	f.entered.enter()
	<-f.release
	return nil, errTokenFetch
}

// Requests that gave up while a fetch stalled must not each fetch again once
// it fails. A failed fetch leaves the auth library's cache empty, so without
// the client's lookup slot every expired waiter would call the provider in
// turn (Codex round 1).
func TestExpiredWaitersDoNotFetch(t *testing.T) {
	srv, hits, _ := countingServer(t)
	tp := &failAfterRelease{release: make(chan struct{}), entered: newEntry()}
	c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: auth.NewCachedTokenProvider(tp, nil),
	}), nil)
	// The first request certainly starts the stalled fetch; the next three
	// time out waiting behind it.
	if err := completeWithin(t, cancelOnEntry(t, tp.entered), c); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		if err := completeWithin(t, ctx, c); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want a deadline", err)
		}
		cancel()
	}
	close(tp.release)
	// This request takes its turn after the stalled lookup ends, so the
	// count below includes everything the expired requests started.
	if err := completeWithin(t, context.Background(), c); !errors.Is(err, errTokenFetch) {
		t.Fatalf("got %v, want the fetch error", err)
	}
	if n := tp.calls.Load(); n != 2 {
		t.Fatalf("provider called %d times, want 2 (the stalled fetch and the last request)", n)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("server received %d requests, want none", n)
	}
}

// rotatingToken returns a new token on every call, with no expiry.
type rotatingToken struct{ n atomic.Int32 }

func (r *rotatingToken) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: fmt.Sprintf("rot-%d", r.n.Add(1))}, nil
}

// The package doesn't cache tokens a provider chooses not to cache: a
// rotating provider is asked on every request (Codex round 1).
func TestProviderCachingLeftToCaller(t *testing.T) {
	srv, _, lastAuth := countingServer(t)
	tp := &rotatingToken{}
	c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: tp}), nil)
	for i := 1; i <= 2; i++ {
		if _, err := c.Complete(context.Background(), hi()); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if got, want := lastAuth.Load(), fmt.Sprintf("Bearer rot-%d", i); got != want {
			t.Fatalf("request %d: Authorization = %v, want %s", i, got, want)
		}
	}
}

// panicToken panics with a value holding a secret, after block (if any) is
// closed; once panicked it returns a token.
type panicToken struct {
	block    chan struct{}
	entered  *entry
	panicked atomic.Bool
}

func (p *panicToken) Token(context.Context) (*auth.Token, error) {
	if p.panicked.CompareAndSwap(false, true) {
		if p.entered != nil {
			p.entered.enter()
		}
		if p.block != nil {
			<-p.block
		}
		panic("secret-credential-material")
	}
	return &auth.Token{Value: "after-panic"}, nil
}

// A provider's panic reaches the request's goroutine, as it did before the
// lookup had its own, without the panic value; a panic in a lookup the
// request abandoned doesn't take the process down (Codex round 1).
func TestTokenProviderPanic(t *testing.T) {
	t.Run("waiting request", func(t *testing.T) {
		srv, hits, _ := countingServer(t)
		c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: &panicToken{}}), nil)
		var got any
		func() {
			defer func() { got = recover() }()
			_, _ = c.Complete(context.Background(), hi())
		}()
		msg, ok := got.(string)
		if !ok || !strings.Contains(msg, "the Google credentials panicked with a string") {
			t.Fatalf("recovered %v, want the package's panic description", got)
		}
		if strings.Contains(msg, "secret-credential-material") {
			t.Fatal("the panic value reached the caller")
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("server received %d requests, want none", n)
		}
	})
	t.Run("abandoned lookup", func(t *testing.T) {
		srv, _, lastAuth := countingServer(t)
		tp := &panicToken{block: make(chan struct{}), entered: newEntry()}
		c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: tp}), nil)
		if err := completeWithin(t, cancelOnEntry(t, tp.entered), c); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		close(tp.block)
		// Takes its turn after the abandoned lookup has panicked.
		if err := completeWithin(t, context.Background(), c); err != nil {
			t.Fatalf("after the abandoned panic: %v", err)
		}
		if got := lastAuth.Load(); got != "Bearer after-panic" {
			t.Fatalf("Authorization = %v", got)
		}
	})
}

// redirector answers every request with a 307 to target.
func redirector(t *testing.T, target string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The token never reaches another origin through a redirect: the default
// client follows no redirects, as the SDK's didn't, and on an injected
// client that follows them the transport refuses a cross-origin one. A
// same-origin redirect on an injected client is followed and signed
// (Codex round 1, P0).
func TestRedirectsKeepTheToken(t *testing.T) {
	t.Run("default client", func(t *testing.T) {
		other, otherHits, _ := countingServer(t)
		c := vertexClient(t, redirector(t, other.URL).URL, staticCreds(), nil)
		if _, err := c.Complete(context.Background(), hi()); err == nil {
			t.Fatal("a 307 was treated as success")
		}
		if n := otherHits.Load(); n != 0 {
			t.Fatalf("the redirect target received %d requests, want none", n)
		}
	})
	t.Run("default client, same origin", func(t *testing.T) {
		// The origin check allows this redirect, so only the default
		// client's own no-redirect policy stops it (buggrit f-1410f1).
		var moved atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("moved") != "" {
				moved.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, msgRespJSON)
				return
			}
			http.Redirect(w, r, r.URL.Path+"?moved=1", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)
		if _, err := vertexClient(t, srv.URL, staticCreds(), nil).Complete(context.Background(), hi()); err == nil {
			t.Fatal("the 307 was followed, or treated as success")
		}
		if n := moved.Load(); n != 0 {
			t.Fatalf("the redirect was followed %d times, want none", n)
		}
	})
	t.Run("injected client, cross-origin", func(t *testing.T) {
		other, otherHits, _ := countingServer(t)
		hc := &http.Client{Transport: http.DefaultTransport} // follows redirects
		c := vertexClient(t, redirector(t, other.URL).URL, staticCreds(), hc)
		_, err := c.Complete(context.Background(), hi())
		if err == nil || !strings.Contains(err.Error(), "redirect to another origin") {
			t.Fatalf("got %v, want the cross-origin refusal", err)
		}
		if n := otherHits.Load(); n != 0 {
			t.Fatalf("the redirect target received %d requests, want none", n)
		}
	})
	t.Run("injected client, same origin", func(t *testing.T) {
		var gotAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("moved") == "" {
				http.Redirect(w, r, r.URL.Path+"?moved=1", http.StatusTemporaryRedirect)
				return
			}
			gotAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, msgRespJSON)
		}))
		t.Cleanup(srv.Close)
		c := vertexClient(t, srv.URL, staticCreds(), &http.Client{Transport: http.DefaultTransport})
		if _, err := c.Complete(context.Background(), hi()); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got := gotAuth.Load(); got != "Bearer test-token" {
			t.Fatalf("Authorization after the redirect = %v", got)
		}
	})
}

// The default client sends the quota project the SDK's client sent, which
// with a token source came only from GOOGLE_CLOUD_QUOTA_PROJECT, never the
// credentials JSON. An injected client gets none, as before (Codex rounds 1
// and 2).
func TestQuotaProjectHeader(t *testing.T) {
	credsJSON := []byte(`{"type":"authorized_user","quota_project_id":"json-quota"}`)
	for _, tc := range []struct {
		name, env, want string
		injected        bool
	}{
		{name: "none", want: ""},
		{name: "JSON only is not sent", want: ""},
		{name: "env", env: "env-quota", want: "env-quota"},
		{name: "injected client", env: "env-quota", injected: true, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", tc.env)
			var got atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got.Store(r.Header.Get("X-Goog-User-Project"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, msgRespJSON)
			}))
			t.Cleanup(srv.Close)
			var hc *http.Client
			if tc.injected {
				hc = &http.Client{Transport: http.DefaultTransport}
			}
			creds := auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: staticToken{}, JSON: credsJSON})
			if _, err := vertexClient(t, srv.URL, creds, hc).Complete(context.Background(), hi()); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if g := got.Load(); g != tc.want {
				t.Fatalf("X-Goog-User-Project = %q, want %q", g, tc.want)
			}
		})
	}
}

// blockingDomain is a universe-domain lookup that blocks until release is
// closed, ignoring its context, then answers googleapis.com.
type blockingDomain struct {
	release chan struct{}
	entered *entry
}

func (b blockingDomain) GetProperty(context.Context) (string, error) {
	b.entered.enter()
	<-b.release
	return "googleapis.com", nil
}

// countingToken counts its calls.
type countingToken struct{ calls atomic.Int32 }

func (c *countingToken) Token(context.Context) (*auth.Token, error) {
	c.calls.Add(1)
	return &auth.Token{Value: "counted"}, nil
}

// A lookup abandoned during the universe-domain check doesn't go on to
// fetch a token with its ended context (Codex round 2).
func TestAbandonedDomainLookupFetchesNoToken(t *testing.T) {
	srv, _, _ := countingServer(t)
	dom := blockingDomain{release: make(chan struct{}), entered: newEntry()}
	tp := &countingToken{}
	c := vertexClient(t, srv.URL, auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: tp, UniverseDomainProvider: dom,
	}), nil)
	if err := completeWithin(t, cancelOnEntry(t, dom.entered), c); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	close(dom.release)
	// Takes its turn after the abandoned lookup ends.
	if err := completeWithin(t, context.Background(), c); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if n := tp.calls.Load(); n != 1 {
		t.Fatalf("token fetched %d times, want 1 (only the live request)", n)
	}
}

// bareRedirectRT answers requests to from with a 307 to to whose Response
// carries no Request, as a custom RoundTripper may; other requests go to
// http.DefaultTransport.
type bareRedirectRT struct{ from, to string }

func (b bareRedirectRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if "http://"+r.URL.Host == b.from {
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": []string{b.to + r.URL.Path}},
			Body:       http.NoBody,
		}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The cross-origin refusal holds even when the transport's redirect
// response doesn't name its request (Codex round 2).
func TestBareRedirectResponseRefused(t *testing.T) {
	other, otherHits, _ := countingServer(t)
	from := "http://127.0.0.1:1" // never dialed: the transport answers it
	hc := &http.Client{Transport: bareRedirectRT{from: from, to: other.URL}}
	_, err := vertexClient(t, from, staticCreds(), hc).Complete(context.Background(), hi())
	if err == nil || !strings.Contains(err.Error(), "redirect to another origin") {
		t.Fatalf("got %v, want the cross-origin refusal", err)
	}
	if n := otherHits.Load(); n != 0 {
		t.Fatalf("the redirect target received %d requests, want none", n)
	}
}

// A universe other than googleapis.com needs WithBaseURL: the regional
// Vertex endpoints are in googleapis.com, so New refuses before any token is
// fetched (Codex round 4). With WithBaseURL the credentials' universe is
// checked against it per request (TestUniverseDomainChecked).
func TestNonDefaultUniverseNeedsBaseURL(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "example-universe.test")
	tp := &countingToken{}
	_, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: tp, UniverseDomainProvider: staticDomain("example-universe.test"),
		})),
	)
	var pe *llms.ProviderError
	if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindConfig {
		t.Fatalf("got %v, want a config *ProviderError", err)
	}
	if n := tp.calls.Load(); n != 0 {
		t.Fatalf("token fetched %d times, want none", n)
	}
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	if _, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(staticCreds()),
	); err != nil {
		t.Fatalf("default universe without WithBaseURL: %v", err)
	}
}

// The injected client's Timeout still applies: the copy the package sends
// through keeps it (buggrit f-abbcfc). The error is net/http's client
// timeout, wherever the 50 ms ran out (no assumption that the request got
// as far as the server).
func TestInjectedClientTimeoutKept(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close
	hc := &http.Client{Transport: http.DefaultTransport, Timeout: 50 * time.Millisecond}
	// completeWithin's watchdog fails the test, instead of hanging, if the
	// Timeout was lost.
	err := completeWithin(t, context.Background(), vertexClient(t, srv.URL, staticCreds(), hc))
	var ue *url.Error
	// The request's context has no deadline, so a timeout *url.Error can
	// only come from the client's Timeout. (Its "Client.Timeout exceeded"
	// text isn't checked: net/http omits it when its deadline wins the race
	// with its own timer.)
	if !errors.As(err, &ue) || !ue.Timeout() {
		t.Fatalf("got %v, want net/http's client timeout in the chain", err)
	}
}
