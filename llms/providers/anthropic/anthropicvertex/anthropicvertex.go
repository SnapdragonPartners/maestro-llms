// Package anthropicvertex constructs an Anthropic chat client that talks to
// Claude via Google Vertex AI. It is a separate leaf package on purpose: it
// imports github.com/anthropics/anthropic-sdk-go/vertex (which pulls Google
// auth dependencies), so only consumers that actually use Vertex pay that
// cost — the base llms/providers/anthropic package stays SDK-backend-free
// (ADR-0009).
//
// It returns the same *anthropic.Client as the base package, so all request/
// response/tool/cache translation is reused unchanged; only construction,
// auth, and endpoint differ. One consequence: the client has the base
// package's ListModels, so it satisfies llms.ModelLister, but on Vertex the
// call fails fast, without a request, with a *llms.ProviderError of kind
// config (ADR-0037). Vertex doesn't serve the Anthropic models endpoint, and
// its Model Garden catalog lists what exists on Vertex, not what the project
// can call, so there is nothing useful to list.
//
// Auth and endpoint are app-supplied. The package performs no ADC discovery:
// the caller passes *auth.Credentials (cloud.google.com/go/auth), and for
// Private Service Connect a custom base URL and *http.Client. The option
// names match the google package's Vertex options (WithVertex, WithBaseURL;
// ADR-0035).
//
// Precedence (ADR-0029, amending ADR-0009, and its #214 amendment):
// vertex.WithCredentials installs the Vertex request middleware (path
// rewrite to the rawPredict shape + anthropic_version injection) and the
// regional base URL. The package's own client is applied AFTER it and
// replaces the SDK's: a shallow copy of the caller's PSC client (the
// caller's client is not mutated), or a new client, whose transport attaches
// the WithCredentials token over the caller's transport. The token is
// fetched under each request's context, so a stalled fetch ends with the
// request's deadline or cancellation; the SDK's own client fetched it
// without one. The caller's base URL is applied last, so it wins over the
// regional URL. So:
//
//   - the Vertex path/version middleware ALWAYS applies;
//   - WithCredentials ALWAYS authenticates, with or without a PSC client;
//   - the PSC client supplies only the network layer (dialer, CA, proxy).
//
// This matches every other provider, where WithHTTPClient never removes
// auth.
package anthropicvertex

import (
	"context"
	"net/http"

	"cloud.google.com/go/auth"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/vertex"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic/internal/backend"
)

const providerName = llms.ProviderAnthropic

// Option configures the Vertex-backed client. Applications own config
// resolution; this package accepts already-resolved values.
type Option func(*settings)

//nolint:govet // fieldalignment: internal one-shot config struct, layout irrelevant.
type settings struct {
	project    string
	location   string
	model      string
	creds      *auth.Credentials
	baseURL    string
	httpClient *http.Client
}

// WithVertex sets the GCP project and Vertex location (e.g. "us-central1",
// "global"), as google.WithVertex does. Required, with both values
// non-empty: the Vertex path includes them.
func WithVertex(project, location string) Option {
	return func(s *settings) { s.project, s.location = project, location }
}

// WithModel sets the Vertex Anthropic model identifier (Vertex naming, e.g.
// "claude-sonnet-4@20250514"). Required.
func WithModel(m string) Option { return func(s *settings) { s.model = m } }

// WithCredentials supplies the Google credentials, as the
// cloud.google.com/go/auth type that google.WithCredentials also takes
// (ADR-0027; e.g. from credentials.DetectDefault). Required: the package does
// no ADC discovery. They authenticate every request, including those sent
// through a WithHTTPClient client (ADR-0029); each token is fetched under
// the request's context. They must belong to the configured universe
// (GOOGLE_CLOUD_UNIVERSE_DOMAIN, default googleapis.com); a universe other
// than googleapis.com also needs WithBaseURL, because the regional Vertex
// endpoints are in googleapis.com.
// The caller's value is not mutated.
func WithCredentials(c *auth.Credentials) Option { return func(s *settings) { s.creds = c } }

// WithBaseURL overrides the base URL (Private Service Connect endpoint,
// proxies, tests). Applied after the Vertex option so it wins over the
// regional URL.
func WithBaseURL(u string) Option { return func(s *settings) { s.baseURL = u } }

// WithHTTPClient injects the network client for PSC (dialer, custom CA,
// proxy, observability). It needs no Google auth of its own: the package
// adds WithCredentials' token to a shallow copy of it (ADR-0029), keeping
// its Timeout, Jar and CheckRedirect. The caller's client is not mutated.
func WithHTTPClient(c *http.Client) Option { return func(s *settings) { s.httpClient = c } }

func cfgErr(msg string) error {
	return &llms.ProviderError{Provider: providerName, Kind: llms.ErrorKindConfig, Message: msg}
}

// New builds an Anthropic-via-Vertex chat client. It returns a
// *llms.ProviderError of kind config when required values are missing.
func New(opts ...Option) (*anthropic.Client, error) {
	var s settings
	for _, o := range opts {
		o(&s)
	}
	// vertex.WithCredentials panics on an empty region or nil creds; validate
	// up front and return a typed config error instead.
	switch {
	case s.project == "" || s.location == "":
		return nil, cfgErr("WithVertex requires a non-empty project and location")
	case s.model == "":
		return nil, cfgErr("missing model")
	case s.creds == nil:
		return nil, cfgErr("missing Google credentials (this package does no ADC discovery)")
	case s.creds.TokenProvider == nil:
		// A Credentials with no TokenProvider converts to an oauth2
		// Credentials whose token source cannot mint tokens, so every call
		// would fail (or, with a nil TokenSource, Google's transport would
		// fall back to ambient ADC, violating the app-supplied-credentials
		// contract). Reject it up front.
		return nil, cfgErr("Google credentials have no TokenProvider (refusing to fall back to ADC)")
	}
	// Order is load-bearing (ADR-0029 and its #214 amendment):
	// vertex.WithCredentials installs the Vertex middleware (path rewrite +
	// anthropic_version) and the regional base URL, and its own HTTP client.
	// The package's client comes AFTER it and replaces that client: it is the
	// caller's PSC client (a shallow copy, so the caller's is not mutated, and
	// never the http.DefaultClient pointer, which the SDK treats as "no
	// client"), or a new one, with a transport that attaches the caller's
	// token fetched under each request's context. The SDK's client fetched
	// tokens without it (#214). The base URL comes last, so a PSC URL wins
	// over the regional one. The Vertex middleware applies either way.
	//
	// The context only builds the SDK's client, which is then replaced; no
	// discovery or network call happens here (ADR-0035 removed WithContext).
	// The regional endpoints vertex.WithCredentials picks are in Google's
	// default universe. Credentials for another universe go only to an
	// endpoint the app names (WithBaseURL); otherwise refuse before any
	// token is fetched, as Google's clients refuse an endpoint outside the
	// configured universe.
	// The universe is read once, so the endpoint check and the credential
	// check can't see different values.
	universe := configuredUniverse()
	if universe != defaultUniverse && s.baseURL == "" {
		return nil, cfgErr("GOOGLE_CLOUD_UNIVERSE_DOMAIN is " + universe + ", but the Vertex regional endpoints are in " + defaultUniverse + "; set WithBaseURL to an endpoint in that universe")
	}
	hc, err := authClient(s.httpClient, s.creds, universe)
	if err != nil {
		return nil, &llms.ProviderError{
			Provider: providerName, Kind: llms.ErrorKindConfig,
			Message: "building the Vertex HTTP client failed", Cause: err,
		}
	}
	reqOpts := []option.RequestOption{
		vertex.WithCredentials(context.Background(), s.location, s.project, sdkCredentials()),
		option.WithHTTPClient(hc),
	}
	if s.baseURL != "" {
		reqOpts = append(reqOpts, option.WithBaseURL(s.baseURL))
	}
	// A signal to the base package, not an SDK option: ListModels fails fast.
	reqOpts = append(reqOpts, backend.NoModelListing("Vertex AI"))

	c, err := anthropic.New(anthropic.WithModel(s.model), anthropic.WithRequestOptions(reqOpts...))
	if err != nil {
		return nil, err //nolint:wrapcheck // already a typed *llms.ProviderError from the base package
	}
	return c, nil
}
