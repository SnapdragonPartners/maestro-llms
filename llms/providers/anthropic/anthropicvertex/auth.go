package anthropicvertex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/httptransport"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// authClient returns the client that sends every Vertex request, replacing
// the one vertex.WithCredentials builds, whose oauth2 transport fetched
// tokens through golang.org/x/oauth2's context-free TokenSource, so a
// stalled fetch ignored the request's deadline and cancellation (#214,
// ADR-0029 amendment).
//
// With an injected client c it is a shallow copy of c whose transport
// attaches creds' token over c's own transport (or http.DefaultTransport);
// c keeps its Timeout, Jar and CheckRedirect and is not mutated (ADR-0029).
// With none it is what the SDK's client was: no redirects followed, and the
// quota project header from GOOGLE_CLOUD_QUOTA_PROJECT or the credentials'
// JSON. creds are only read, never mutated or wrapped: a provider caches
// tokens if it chooses to (credentials.DetectDefault's do).
func authClient(c *http.Client, creds *auth.Credentials) *http.Client {
	t := &authTransport{creds: creds, slot: make(chan struct{}, 1)}
	var out http.Client
	if c != nil {
		out = *c
		t.base = c.Transport
	} else {
		out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		t.quota = quotaProject(creds)
	}
	if t.base == nil {
		t.base = http.DefaultTransport
	}
	out.Transport = t
	return &out
}

// quotaProject is the quota project the SDK's own client sent
// (google.golang.org/api's GetQuotaProject): GOOGLE_CLOUD_QUOTA_PROJECT,
// else the credentials JSON's quota_project_id. It reads no network.
func quotaProject(creds *auth.Credentials) string {
	if env := os.Getenv("GOOGLE_CLOUD_QUOTA_PROJECT"); env != "" {
		return env
	}
	var v struct {
		QuotaProject string `json:"quota_project_id"`
	}
	if err := json.Unmarshal(creds.JSON(), &v); err != nil {
		return ""
	}
	return v.QuotaProject
}

// universeDomain is the only universe the Vertex endpoints serve: the
// default one, which httptransport also requires when none is configured.
const universeDomain = "googleapis.com"

// errCrossOriginRedirect refuses to send a redirected request to another
// origin: the transport would attach the token to it, which net/http's own
// stripping of sensitive headers on such a redirect can't prevent.
var errCrossOriginRedirect = errors.New("anthropicvertex: refusing to follow a redirect to another origin with the Google token")

// authTransport attaches a bearer token fetched under the request's context,
// after checking the credentials belong to the googleapis.com universe, as
// httptransport's own auth transport does.
type authTransport struct {
	base  http.RoundTripper
	creds *auth.Credentials
	// slot admits one credential lookup at a time; a request waits for it
	// on its context, so a request whose context has ended never calls the
	// credentials (see lookup).
	slot  chan struct{}
	quota string
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.token(req)
	if err != nil {
		// A RoundTripper must close the body, even on error.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	req2 := req.Clone(req.Context())
	httptransport.SetAuthHeader(tok, req2)
	if t.quota != "" {
		req2.Header.Set("X-Goog-User-Project", t.quota)
	}
	return t.base.RoundTrip(req2) //nolint:wrapcheck // a RoundTripper returns its base's errors as they are
}

func (t *authTransport) token(req *http.Request) (*auth.Token, error) {
	if crossOrigin(req) {
		return nil, errCrossOriginRedirect
	}
	return t.lookup(req.Context())
}

// crossOrigin reports whether req follows a redirect from a request to
// another scheme or host.
func crossOrigin(req *http.Request) bool {
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	return first.URL.Scheme != req.URL.Scheme || first.URL.Host != req.URL.Host
}

// lookupResult is how a lookup ended: a token, an error, or a panic,
// described without its value.
type lookupResult struct {
	tok      *auth.Token
	err      error
	panicked string
}

// lookup checks the credentials' universe domain and returns their token,
// or ctx's error as soon as ctx ends. Both lookups are given ctx, but may
// still not return when it ends: the auth library's token cache, and its
// metadata-server universe-domain lookup, hold a lock across a fetch, and a
// caller waiting on that lock can't be cancelled.
//
// So the lookup runs in its own goroutine and is abandoned, not waited for,
// once ctx ends. Abandoning it is safe because nothing has been sent, and a
// token it gets may be cached by the provider for the next request. Lookups
// on one client take turns through t.slot, which a request waits for on its
// context: a request whose context ends while it waits never calls the
// credentials, so requests that gave up can't queue fetches behind a stalled
// one (a failed fetch leaves the cache empty, and each later caller would
// otherwise fetch again). The cost is that one client's lookups don't run
// in parallel, which costs nothing for a caching provider, whose lookups
// are serialized by its lock anyway.
func (t *authTransport) lookup(ctx context.Context) (*auth.Token, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // the context's own error, for errors.Is
	default:
	}
	select {
	case t.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // the context's own error, for errors.Is
	}
	done := make(chan lookupResult, 1) // buffered: an abandoned lookup must not block
	go t.run(ctx, done)
	select {
	case r := <-done:
		if r.panicked != "" {
			// In the request's goroutine, as before the lookup moved to its
			// own, so the app's recovery sees it and the process survives.
			panic(r.panicked)
		}
		return r.tok, r.err
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // the context's own error, for errors.Is
	}
}

// run performs one lookup and reports how it ended: by returning, by a
// panic, or by runtime.Goexit. It then frees the slot.
func (t *authTransport) run(ctx context.Context, done chan<- lookupResult) {
	returned := false
	var r lookupResult
	defer func() {
		p := recover()
		if !returned {
			// The value is not quoted, or its methods called: it might hold
			// credential material. A nil p is runtime.Goexit.
			r = lookupResult{panicked: fmt.Sprintf("anthropicvertex: the Google credentials panicked with a %T\n\n%s", p, debug.Stack())}
		}
		done <- r
		<-t.slot
	}()
	r = t.resolve(ctx)
	returned = true
}

func (t *authTransport) resolve(ctx context.Context) lookupResult {
	ud, err := t.creds.UniverseDomain(ctx)
	if err != nil {
		return lookupResult{err: err}
	}
	if ud != universeDomain {
		return lookupResult{err: fmt.Errorf("anthropicvertex: the credentials' universe domain is %q; Vertex AI here needs %q", ud, universeDomain)}
	}
	tok, err := t.creds.Token(ctx)
	return lookupResult{tok: tok, err: err}
}

// errSDKTokenSource is what the token source handed to vertex.WithCredentials
// returns if it is ever asked for a token. It never should be: authClient
// replaces the client that would use it. Failing closed means a change in
// the SDK shows up as a failed request, not a silent return to the
// context-free path.
var errSDKTokenSource = errors.New("anthropicvertex: internal error: the Anthropic SDK's own Vertex client was used")

type unusedTokenSource struct{}

func (unusedTokenSource) Token() (*oauth2.Token, error) { return nil, errSDKTokenSource }

// sdkCredentials is the placeholder vertex.WithCredentials needs to install
// its Vertex middleware and regional base URL. Its token source is never
// used. Building it doesn't touch the app's credentials, so New makes no
// network call (oauth2adapt's conversion read the project ID, which for
// metadata-server credentials can ask the server).
func sdkCredentials() *google.Credentials {
	return &google.Credentials{TokenSource: unusedTokenSource{}}
}
