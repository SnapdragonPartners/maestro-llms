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
  replaces the client the SDK built. It is a shallow copy of the caller's
  client (or a new client), so the caller's client is never mutated, and
  its `Timeout`, `Jar` and `CheckRedirect` are kept. Its transport is a
  small auth transport over the caller's transport, or
  `http.DefaultTransport`. The Vertex path and `anthropic_version`
  middleware still apply, `WithBaseURL` is still applied last, and the
  client passed is never the `http.DefaultClient` pointer.
- **The auth transport fetches under `req.Context()` and stops waiting when
  it ends.** The universe-domain check and the token fetch run in a
  goroutine, and the transport returns the context's error as soon as the
  context ends, whether the fetch or the cache's mutex is what is slow.
  The fetch is abandoned, not cancelled: it ends when the fetch holding the
  mutex does, and a token it gets is cached. Nothing has been sent, so
  abandoning it can't duplicate a request, and the error is the context's
  own (`DeadlineExceeded` → a retryable timeout `*ProviderError`,
  `Canceled` as is, per `apierr.Classify`). A context already ended starts
  no fetch.
- **The credentials are a private shallow copy** with the token provider
  wrapped in `auth.NewCachedTokenProvider` (a no-op for an already-cached
  provider), as `httptransport` does. The caller's credentials are not
  mutated.
- **The universe-domain check is `httptransport`'s**: credentials from a
  universe other than `googleapis.com` are refused before a token is
  fetched, as `google` already refuses them. It is new for
  `anthropicvertex`, whose oauth2 token source carried no universe domain
  to check. It runs inside the same goroutine because the metadata-server
  lookup also holds a mutex across its fetch.
- **Headers:** `Authorization`, set by `httptransport.SetAuthHeader`. That
  function also sets `x-allowed-locations` when the app opts in to regional
  access boundaries with `GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED`, as `google`
  does; the oauth2 path dropped the token metadata it needs. Neither old
  path sent `X-Goog-User-Project`, so this one doesn't either (`google`
  does; the difference predates this amendment and is left alone so that a
  bug fix doesn't move billing).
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
  *inside* that cache's mutex and a waiter still couldn't be cancelled. It
  also adds an OpenTelemetry transport and the quota header, which the
  `anthropicvertex` path never had.
- **A bounded wrapper on the `oauth2.TokenSource`.** `Token()` has no
  context to bound it by.
- **Fixing `google`'s mutex wait in the same change.** It is a separate,
  smaller exposure (the fetch honors the context; only waiters behind it
  don't), and `google`'s client is `httptransport`'s. Noted on #214 for
  later.

### Consequences

- An `anthropicvertex` request whose token fetch stalls ends with its
  context, and sends nothing.
- A goroutine per request fetches the token; an abandoned one lives until
  the fetch it waits behind ends.
- Tests:
  - `TestStalledTokenFetchHonorsContext`, with and without an injected
    client: a provider that ignores its context and blocks; a deadline, a
    cancellation while waiting behind the first fetch, and an ended context
    (no fetch) all return promptly with nothing sent; the provider is given
    the request's context; after the fetch finishes its token is cached and
    used, fetched once. It fails on the old code.
  - `TestTokenFetchErrorNotSent`, `TestUniverseDomainChecked` and
    `TestInjectedClientSettingsKept` (`CheckRedirect` kept).
  - `TestAuthCredentialsSignRequests` and `TestInjectedDefaultClientHonored`
    check the caller's credentials are not mutated.
- The earlier Decision bullet for `anthropicvertex` ("passed to the SDK
  **before** `vertex.WithCredentials`" and "`anthropicvertex` converts the
  credentials with `oauth2adapt`") describes the mechanism through v1.8.1.
  The behavior it promises is unchanged.
