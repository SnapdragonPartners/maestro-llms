# 0029. Vertex: `WithCredentials` authenticates an injected `WithHTTPClient`

- **Status:** Accepted; amended by [ADR-0035](0035-provider-naming.md) (`anthropicvertex.WithEndpoint` is now `WithBaseURL`; the precedence is unchanged) and by the 2026-12-21 amendment below (#214: `anthropicvertex` fetches the token under the request's context)
- **Date:** 2026-10-18

## Context

ADR-0009 set the PSC precedence rule for the Vertex paths: the caller's
`WithHTTPClient` is applied after the SDK's Vertex setup, so it **replaces**
the client the SDK built from the credentials, and "therefore MUST carry
Google auth itself". ADR-0028 (#104) found genai behaves the same way: it
uses `ClientConfig.Credentials` only for a client it builds itself.

Every other provider works the other way. The Anthropic, OpenAI,
openaicompat and Gemini API key backends add their API key per request
whatever client is injected (genai sets `x-goog-api-key` per request). So
"`WithHTTPClient` handles the network, the credentials option handles auth"
held everywhere except Vertex. As a result:

- Moving between a direct backend and Vertex changed what the app's
  PSC/proxy client had to do.
- `WithCredentials` was required but did nothing once a client was
  injected.
- Forgetting the rule produced a 401 on the first call.

The package exists so that changes of model and provider touch consumers as
little as possible, and no current consumer injects a client on a Vertex
path (#108).

## Decision

On every Vertex constructor, `WithCredentials` authenticates the injected
client. The client supplies only the network layer (dialer, CA, proxy,
observability).

- **`anthropicvertex`:** the caller's client is passed to the SDK
  **before** `vertex.WithCredentials`. anthropic-sdk-go documents that a
  client passed first "is honored ...: its transport is wrapped with OAuth
  authorization and its other settings (Timeout, CheckRedirect, Jar) are
  preserved" (`vertex.authorizeClient`, on a shallow copy). `WithEndpoint`
  is still applied after it, so it wins over the regional URL. The Vertex
  path and `anthropic_version` middleware apply either way. This uses the
  SDK's own mechanism; nothing is reimplemented.
- **`google`** (`New` and `NewEmbeddings`, Vertex backend): the shared
  `clientConfig` (ADR-0028) builds a shallow copy of the caller's client
  whose transport is `httptransport.NewClient` over the caller's transport,
  with the credentials and the `X-Goog-User-Project` quota header. That is
  what genai does for the client it builds when none is injected. The Gemini
  API key backend is unchanged: an injected client is used as given.
- **The caller's client is never mutated.** Its `Timeout`, `Jar` and
  `CheckRedirect` carry over to the copy. `anthropicvertex` always passes
  the SDK a shallow copy, because the SDK treats the pointer
  `http.DefaultClient` as "no client" and would otherwise substitute its own,
  dropping an app's PSC transport set on `DefaultClient`.
- **The caller's credentials are never mutated.** `httptransport.NewClient`
  replaces `Credentials.TokenProvider` in place (with a caching wrapper).
  genai calls it with the app's credentials for the client it builds itself,
  so through v0.12 even a plain Vertex `google.New` / `NewEmbeddings`
  mutated them, which races when an app shares one `*auth.Credentials`
  across goroutines. `clientConfig` now gives genai and `authorizeClient` a
  private shallow copy (the struct holds only provider fields and the JSON
  bytes). `anthropicvertex` converts the credentials with `oauth2adapt` and
  never passes them to `httptransport`.
- `WithCredentials` stays required, so no configuration falls back to
  ambient ADC.

### Rejected

- **Keep ADR-0009's rule** (documented in ADR-0028): a provider-specific
  trap, and the opposite of every direct provider.
- **A separate network-only option** (for example `WithTransport`): two ways
  to inject networking, with the trap left on `WithHTTPClient`.

## Consequences

- **Behavior change, breaking on paper only.** An injected client that
  already adds Google auth keeps working. The toolkit's layer sets the
  header and the client's own layer then sets it again, normally for the
  same identity, so the client may drop its auth layer. Morris passes only
  `WithEndpoint`, so no current consumer is affected.
- The toolkit's auth layer runs the credentials' universe-domain check, as
  the SDK-built clients already did.
- Tests pin, on both paths, that a plain injected client gets the
  `WithCredentials` token and that the caller's client is unchanged:
  - `TestVertexPSCPrecedenceAndMiddleware`
  - `TestVertexChatRoutingAndAuth`
  - `TestAutoTruncateTrueVertexPassesThrough`
  - `TestInjectedDefaultClientHonored` (`http.DefaultClient` injected)

  `TestVertexConstructorsDoNotMutateCredentials` builds every google Vertex
  constructor concurrently from one credentials value, with and without an
  injected client. It fails under `-race` and on the `TokenProvider` check
  without the private copy.

  The Gemini API key backend is pinned as not wrapped
  (`TestGeminiAPIInjectedClientNotWrapped`).
- Live tests use injected clients with no auth of their own:
  `TestIntegrationVertexAnthropicReasoningReplay` and
  `TestIntegrationVertexGeminiInjectedClient`.
- **Amends ADR-0009** (the PSC precedence rule) and **ADR-0028** (its
  statement of that rule for genai).

## References

- Issue #108; ADR-0009, ADR-0027, ADR-0028
- `docs/MAESTRO_DIVERGENCES.md` X12, X18 (the #214 amendment)

## Amendment: the token is fetched under the request's context (2026-12-21, #214)

### Context

Morris found that an `anthropicvertex` call could outlast its deadline: a
request that needed a new token waited for the fetch however long it took,
and neither the request's deadline nor its cancellation ended the wait.

The cause was the mechanism this ADR chose for `anthropicvertex`. The
Anthropic SDK authenticates through `golang.org/x/oauth2`, whose
`TokenSource.Token()` takes no context. `oauth2adapt` bridges the app's
`*auth.Credentials` to it by calling `TokenProvider.Token(context.Background())`.
A fetch that honors its context (the metadata-server fetch does) was
therefore never given one to honor. Both paths had the bug: the SDK's
`authorizeClient` wrapping an injected client, and the client
`vertex.WithCredentials` builds when none is injected.

A second wait sits above the fetch. The auth library's token cache
(`auth.NewCachedTokenProvider`, which `credentials.DetectDefault` and
`httptransport` both use) holds a mutex across a blocking refresh. A request
waiting on that mutex can't be cancelled, even when the refresh itself
can be.

`google` is not affected by the first bug: `httptransport` fetches with
`req.Context()`. It does have the second wait.

### Decision

`anthropicvertex` authenticates requests itself, with the SDK's Vertex
setup otherwise unchanged:

- **The package's client comes after `vertex.WithCredentials`** and
  replaces the client the SDK built. The Vertex path and
  `anthropic_version` middleware still apply, `WithBaseURL` is still
  applied last, and the client passed is never the `http.DefaultClient`
  pointer. Its transport is a small auth transport over the base transport.
  - **With an injected client** it is a shallow copy of that client, which
    is never mutated and keeps its `Timeout` and `Jar`, and whose
    `CheckRedirect` still decides redirects (inside the origin check
    below); the base transport is the client's own, or
    `http.DefaultTransport`, used as given, as the SDK's `authorizeClient`
    used it.
  - **With none** it is the SDK's client without its authentication. The
    SDK built it with google.golang.org/api's `transport/http.NewClient`
    and the token source; the package calls the same constructor with
    `option.WithoutAuthentication()` and puts its auth transport on top. So
    the client keeps Google's base transport, its client-certificate (mTLS)
    setup when enabled, its OpenTelemetry layer (`otelhttp`, which
    propagates trace context) and its no-redirect policy. Construction
    reads settings, the environment and the certificate configuration, and
    makes no network call.
  - **Quota project:** with authentication off, Google's transport sends no
    quota header, so the auth transport adds `X-Goog-User-Project` from
    `GOOGLE_CLOUD_QUOTA_PROJECT`, the only source the SDK's client had
    (with only a token source, google.golang.org/api's `GetQuotaProject`
    saw no credentials JSON). An injected client gets none, as before (the
    SDK's `authorizeClient` added none; `google` adds one from the
    credentials: the difference predates this amendment and is left alone
    so that a bug fix doesn't move billing).
- **The token is fetched under `req.Context()`, and the request stops
  waiting when it ends.** The universe-domain check and the token fetch run
  in a goroutine, and the transport returns the context's error as soon as
  the context ends, whether the fetch is slow or a lock it waits on is (the
  auth library's token cache and its metadata-server universe-domain
  lookup each hold a mutex across their fetch). The lookup is abandoned,
  not cancelled, and it checks the context before each call into the
  credentials, so an abandoned lookup starts nothing more (no token fetch
  after a universe-domain check that outlived the request). Nothing has been sent, so abandoning it can't duplicate a
  request, and the error is the context's own (`DeadlineExceeded` → a
  retryable timeout `*ProviderError`, `Canceled` as is, per
  `apierr.Classify`). A context already ended starts no lookup.
- **One lookup at a time per client, admitted on the request's context.**
  A request waits for the client's lookup slot with `select` on its
  context, so a request that gives up while a fetch stalls never calls the
  credentials. Without the slot, expired requests would queue on the
  cache's mutex, and after a *failed* fetch (which leaves the cache empty)
  each would fetch again in turn, with its expired context, a backlog that
  can keep a stalled source from recovering. The cost is that one client's
  lookups don't run in parallel, which costs nothing for a caching provider,
  whose lookups the cache already serializes.
- **A panic in the credentials reaches the request's goroutine**, as it did
  when the fetch ran there, so an application's recovery still sees it. It
  is re-raised with a fixed description (the value's type and the stack),
  never the value, which might hold credential material; `runtime.Goexit`
  is reported the same way. A panic in a lookup the request abandoned is
  recovered and dropped, and doesn't end the process. The pattern is
  `mcpserver`'s `BoundedVerifier` (ADR-0055).
- **The credentials are used as given**: not copied, mutated or wrapped in
  a cache. A provider that returns a fresh token on each call (a rotating
  broker token, say) is still asked on each request, as before;
  `credentials.DetectDefault`'s providers cache their own. One exception
  to "as before": with `GOOGLE_API_GO_EXPERIMENTAL_ENABLE_NEW_AUTH_LIB=true`
  and no injected client, the SDK's client went through Google's
  `httptransport`, which wraps the provider in `auth.NewCachedTokenProvider`.
  There an uncached provider was cached and is now asked per request.
- **The token never follows a redirect to another origin.** The transport
  attaches the token to each request it sends, and net/http's stripping of
  `Authorization` on a cross-origin redirect happens before the transport,
  so it can't help. The client's `CheckRedirect` refuses a redirect unless
  it is certainly to the first request's origin, erring toward "different"
  because "same" lets the token through: the same scheme; the same
  effective port (the scheme's default when none is written, otherwise as
  written, so `0443` and `443` differ); and the same host name, byte for
  byte or, when both are pure ASCII, ignoring ASCII case. A non-ASCII name
  is compared only byte for byte, since Unicode case folding can equate
  names that IDNA maps to different hosts; a trailing dot is significant
  (an absolute name and one resolved through a search domain can differ);
  IP addresses are compared as written, and a scoped IPv6 address (with a
  zone, which names a case-sensitive interface) only byte for byte. It
  then defers to the
  injected client's own policy (or net/http's default of 10 redirects).
  It reads `via`, the history net/http itself keeps, so it holds even when
  a custom transport's redirect response doesn't name its request. The
  default client follows no redirects anyway; an injected client that
  follows them gets same-origin redirects, signed. The SDK's
  `authorizeClient` path signed cross-origin redirects too, so this is
  stricter than before.
- **The universe checks are Google's.** The configured universe is read as
  Google's clients read it: `GOOGLE_CLOUD_UNIVERSE_DOMAIN`, else
  `googleapis.com`. `New` reads it once and gives that value to both checks
  below, so a concurrent change to the variable can't make them disagree.
  - Credentials from another universe than the configured one are refused
    per request, before a token is fetched. The SDK's default client
    refused a mismatch the same way (at least with Google's new auth
    library enabled), and `google` refuses it; built without
    authentication, Google's client no longer checks, so the auth
    transport does.
  - A configured universe other than `googleapis.com` needs `WithBaseURL`:
    the regional endpoints `vertex.WithCredentials` picks are in
    `googleapis.com`, so without an endpoint the app names, `New` returns a
    config error and no token is ever fetched. Google's clients refuse an
    endpoint outside the configured universe the same way. With
    `WithBaseURL` the endpoint is the app's (a PSC endpoint in that
    universe).
- **Headers:** `Authorization`, set by `httptransport.SetAuthHeader`, and
  the quota header above. `SetAuthHeader` also sets `x-allowed-locations`
  when the app opts in to regional access boundaries with
  `GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED`, as on `google`; the oauth2 path
  dropped the token metadata it needs.
- **`vertex.WithCredentials` gets a placeholder `*google.Credentials`**
  whose token source fails closed (an "internal error" naming the SDK's
  client). It only lets the SDK install its middleware and base URL; if an
  SDK change ever made it use its own client, requests would fail instead
  of silently going back to context-free fetches. `New` no longer calls
  `oauth2adapt`, which read the project ID and for metadata-server
  credentials could ask the server during construction.

### Rejected

- **`httptransport.NewClient`, as `google` uses it.** It fetches under
  `req.Context()`, which fixes the first bug, but it wraps the provider in
  its own cache, so a context-bounded wrapper given to it would sit
  *inside* that cache's mutex and a waiter still couldn't be cancelled, and
  it would start caching providers that don't cache. It would also add the
  credentials' quota project and an OpenTelemetry layer to injected
  clients, which never had them here.
- **A bounded wrapper on the `oauth2.TokenSource`.** `Token()` has no
  context to bound it by.
- **Fixing `google`'s mutex wait in the same change.** It is a separate,
  smaller exposure (the fetch honors the context; only waiters behind it
  don't), and `google`'s client is `httptransport`'s. Noted on #214 for
  later.

### Consequences

- An `anthropicvertex` request whose token fetch stalls ends with its
  context, and sends nothing.
- A goroutine per request runs the lookup; an abandoned one lives until
  the fetch it is in ends, and holds the client's lookup slot until then.
- Tests (`auth_test.go`; each fails with its safeguard removed). Tests of
  an abandoned lookup end the request's context only once the fake
  credentials signal they were called, with a watchdog, rather than
  relying on a short timeout:
  - `TestStalledTokenFetchHonorsContext`, with and without an injected
    client, over a cached provider that ignores its context and blocks: a
    cancellation once the fetch has started, a deadline while waiting
    behind it, and an ended context (no fetch) all return promptly with
    nothing sent; the
    provider is given the request's context; after the fetch finishes its
    token is cached and used, fetched once. It fails on the old code.
  - `TestExpiredWaitersDoNotFetch`: four requests time out behind a stalled
    fetch that then fails; the provider is called only by the stalled fetch
    and the next live request.
  - `TestProviderCachingLeftToCaller` (a rotating provider is asked per
    request), `TestTokenProviderPanic` (re-raised in the request without
    the value; an abandoned panic doesn't end the process),
    `TestRedirectsKeepTheToken`, `TestBareRedirectResponseRefused`,
    `TestQuotaProjectHeader` (environment only; JSON not sent),
    `TestAbandonedDomainLookupFetchesNoToken`, `TestSameOriginURL`
    (normalized origins, through the redirect policy),
    `TestUniverseDomainChecked` (configured and default universe),
    `TestNonDefaultUniverseNeedsBaseURL`, `TestAuthClientUsesGivenUniverse`,
    `TestDefaultClientKeepsGoogleTransport` (an internal test on the client
    itself: trace context propagated on the default client, not added to an
    injected one; through `New` the Anthropic SDK's own telemetry would
    propagate it either way),
    `TestTokenFetchErrorNotSent` and
    `TestInjectedClientSettingsKept` (`CheckRedirect` kept).
  - `TestAuthCredentialsSignRequests` and `TestInjectedDefaultClientHonored`
    check the caller's credentials are not mutated.
- The earlier Decision bullet for `anthropicvertex` ("passed to the SDK
  **before** `vertex.WithCredentials`" and "`anthropicvertex` converts the
  credentials with `oauth2adapt`") describes the mechanism through v1.8.1.
  The behavior it promises is unchanged.
