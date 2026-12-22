package anthropicvertex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"unicode/utf8"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/httptransport"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
)

// authClient returns the client that sends every Vertex request, replacing
// the one vertex.WithCredentials builds, whose oauth2 transport fetched
// tokens through golang.org/x/oauth2's context-free TokenSource, so a
// stalled fetch ignored the request's deadline and cancellation (#214,
// ADR-0029 amendment). creds are only read, never mutated or wrapped: a
// provider caches tokens if it chooses to (credentials.DetectDefault's do).
//
// With an injected client c it is a shallow copy of c whose transport
// attaches creds' token over c's own transport (or http.DefaultTransport);
// c keeps its Timeout and Jar, its CheckRedirect still decides redirects,
// and it is not mutated (ADR-0029).
//
// With none it is the SDK's client without its authentication: Google's
// HTTP client built with no credentials (its base transport, client
// certificates when enabled, OpenTelemetry, no redirects followed), plus
// the quota project header the SDK's client sent, which with a token source
// came only from GOOGLE_CLOUD_QUOTA_PROJECT. Credentials must belong to
// universe, New's one reading of configuredUniverse.
func authClient(c *http.Client, creds *auth.Credentials, universe string) (*http.Client, error) {
	t := &authTransport{creds: creds, slot: make(chan struct{}, 1), universe: universe}
	var out http.Client
	if c != nil {
		out = *c
		t.base = c.Transport
	} else {
		// No network call: construction reads only settings, the
		// environment and the client-certificate configuration.
		g, _, err := htransport.NewClient(context.Background(), option.WithoutAuthentication())
		if err != nil {
			return nil, err //nolint:wrapcheck // New wraps it in a config error
		}
		out = *g
		t.base = g.Transport
		t.quota = os.Getenv("GOOGLE_CLOUD_QUOTA_PROJECT")
	}
	if t.base == nil {
		t.base = http.DefaultTransport
	}
	out.Transport = t
	out.CheckRedirect = sameOrigin(out.CheckRedirect)
	return &out, nil
}

// sameOriginURL reports whether a and b are certainly the same origin: the
// same scheme, host name and effective port (the scheme's default when none
// is written). It errs toward "different", because "same" lets the token
// through:
//
//   - host names match if they are equal byte for byte, or both pure ASCII
//     and equal ignoring ASCII case. A non-ASCII name is compared only byte
//     for byte, because Unicode case folding can equate names that IDNA
//     maps to different hosts;
//   - a trailing dot is significant ("proxy.example." is absolute,
//     "proxy.example" may resolve through a search domain);
//   - IP addresses are compared as written (127.1 and 127.0.0.1 differ),
//     and an IPv6 zone (an interface name) byte for byte;
//   - ports are compared as written once defaulted (0443 and 443 differ).
func sameOriginURL(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		}
		return ""
	}
	return sameHost(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func sameHost(a, b string) bool {
	if a == b {
		return true
	}
	// An IPv6 zone names an interface, and interface names are
	// case-sensitive, so a scoped address is compared byte for byte only.
	if strings.Contains(a, "%") || strings.Contains(b, "%") {
		return false
	}
	return isASCII(a) && isASCII(b) && strings.EqualFold(a, b)
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// errCrossOriginRedirect refuses a redirect to another origin: the
// transport attaches the token to every request it sends, so net/http's
// own stripping of Authorization on such a redirect can't protect it.
var errCrossOriginRedirect = errors.New("anthropicvertex: refusing to follow a redirect to another origin with the Google token")

// sameOrigin wraps a client's redirect policy (nil = net/http's default)
// with a refusal of redirects to another scheme or host than the first
// request's. It uses the client's own redirect history (via), which
// net/http keeps whatever the transport returns.
func sameOrigin(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOriginURL(via[0].URL, req.URL) {
			return errCrossOriginRedirect
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 { // net/http's default policy
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

// configuredUniverse is the universe the client is configured for, read as
// Google's clients read it: GOOGLE_CLOUD_UNIVERSE_DOMAIN, else the default
// googleapis.com (google.golang.org/api's DialSettings.GetUniverseDomain).
// Credentials from another universe are refused, as Google's
// authenticated transports refuse them.
func configuredUniverse() string {
	if ud := os.Getenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN"); ud != "" {
		return ud
	}
	return defaultUniverse
}

// defaultUniverse is Google's default universe, the only one the regional
// Vertex endpoints vertex.WithCredentials picks belong to.
const defaultUniverse = "googleapis.com"

// authTransport attaches a bearer token fetched under the request's context,
// after checking the credentials belong to the configured universe, as
// httptransport's own auth transport does.
type authTransport struct {
	base  http.RoundTripper
	creds *auth.Credentials
	// slot admits one credential lookup at a time; a request waits for it
	// on its context, so a request whose context has ended never calls the
	// credentials (see lookup).
	slot     chan struct{}
	quota    string
	universe string
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.lookup(req.Context())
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

// resolve checks ctx before each call into the credentials, so a lookup the
// request abandoned (its context ended) starts nothing more, and frees the
// slot as soon as the call in progress returns.
func (t *authTransport) resolve(ctx context.Context) lookupResult {
	if err := ctx.Err(); err != nil {
		return lookupResult{err: err}
	}
	ud, err := t.creds.UniverseDomain(ctx)
	if err != nil {
		return lookupResult{err: err}
	}
	if ud != t.universe {
		return lookupResult{err: fmt.Errorf("anthropicvertex: the credentials' universe domain %q does not match the configured universe domain %q (GOOGLE_CLOUD_UNIVERSE_DOMAIN, default googleapis.com)", ud, t.universe)}
	}
	if err = ctx.Err(); err != nil {
		return lookupResult{err: err}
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
