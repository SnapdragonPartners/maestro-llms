package anthropicvertex

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/httptransport"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// authClient returns the client that sends every Vertex request: a shallow
// copy of c (or a new client when c is nil) whose transport attaches creds'
// token over c's own transport, or http.DefaultTransport. c keeps its
// Timeout, Jar and CheckRedirect and is not mutated (ADR-0029).
//
// It replaces the client vertex.WithCredentials builds, whose oauth2
// transport fetches tokens through golang.org/x/oauth2's context-free
// TokenSource, so a stalled fetch ignored the request's deadline and
// cancellation (#214, ADR-0029 amendment).
func authClient(c *http.Client, creds *auth.Credentials) *http.Client {
	var out http.Client
	if c != nil {
		out = *c
	}
	base := out.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	// A private copy: the caller's credentials are never mutated, and the
	// token is cached (a no-op when the provider already caches, as
	// credentials.DetectDefault's do), as httptransport does.
	own := *creds
	own.TokenProvider = auth.NewCachedTokenProvider(creds.TokenProvider, nil)
	out.Transport = &authTransport{base: base, creds: &own}
	return &out
}

// universeDomain is the only universe the Vertex endpoints serve: the
// default one, which httptransport also requires when none is configured.
const universeDomain = "googleapis.com"

// authTransport attaches a bearer token fetched under the request's context,
// after checking the credentials belong to the googleapis.com universe, as
// httptransport's own auth transport does.
type authTransport struct {
	base  http.RoundTripper
	creds *auth.Credentials
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := tokenFor(req.Context(), t.creds)
	if err != nil {
		// A RoundTripper must close the body, even on error.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	req2 := req.Clone(req.Context())
	httptransport.SetAuthHeader(tok, req2)
	return t.base.RoundTrip(req2) //nolint:wrapcheck // a RoundTripper returns its base's errors as they are
}

// tokenFor checks creds' universe domain and returns their token, or ctx's
// error as soon as ctx ends. Both lookups are given ctx, but a fetch may
// still not return when it ends: the auth library's token cache holds a lock
// across a refresh, and a caller waiting on that lock can't be cancelled. So
// the lookups run in their own goroutine and is abandoned, not waited for, once ctx ends. Abandoning it
// is safe because nothing has been sent; the fetch ends when the holder's
// own fetch does, and a token it gets is cached for the next request.
func tokenFor(ctx context.Context, creds *auth.Credentials) (*auth.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // the context's own error, for errors.Is
	}
	type result struct {
		tok *auth.Token
		err error
	}
	done := make(chan result, 1) // buffered: an abandoned fetch must not block
	go func() {
		ud, err := creds.UniverseDomain(ctx)
		if err != nil {
			done <- result{nil, err}
			return
		}
		if ud != universeDomain {
			done <- result{nil, fmt.Errorf("anthropicvertex: the credentials' universe domain is %q; Vertex AI here needs %q", ud, universeDomain)}
			return
		}
		tok, err := creds.Token(ctx)
		done <- result{tok, err}
	}()
	select {
	case r := <-done:
		return r.tok, r.err
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // the context's own error, for errors.Is
	}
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
