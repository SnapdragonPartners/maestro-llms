# Architecture Decision Records

This directory holds the **Architecture Decision Records (ADRs)** for
`maestro-llms`: short, immutable documents that capture a single significant
architectural decision, its context, and its consequences.

## Why ADRs here

`docs/specification.md` is the binding *contract* (what the package must do).
`docs/MAESTRO_DIVERGENCES.md` is a per-row *checklist* of where this package
intentionally differs from Maestro, for cut-over acceptance. Neither captures
**why a structural choice was made, what was rejected, and what it costs us
later**. ADRs fill that gap so a future contributor (or a future us) does not
relitigate a settled decision or trip over a deliberate limitation.

## Format

Lightweight Nygard-style. One decision per file, named
`NNNN-kebab-title.md`, numbered in creation order (zero-padded, four digits).
Each ADR has: **Status**, **Date**, **Context**, **Decision**,
**Consequences**, and **References**.

- ADRs are **append-only**. Do not rewrite history: to change a decision,
  add a new ADR and set the old one's status to `Superseded by ADR-NNNN`.
- Status values: `Proposed`, `Accepted`, `Superseded by ADR-NNNN`,
  `Deprecated`.
- Keep them terse and binding, matching the house style of
  `specification.md`. An ADR is a decision, not an essay.
- Retrofitting ADRs for decisions already made is fine and encouraged;
  date them to when the decision was actually taken.

Copy `0001`'s structure as the template.

## Index

| ADR | Title | Status |
|---|---|---|
| [0001](0001-record-architecture-decisions.md) | Record architecture decisions | Accepted |
| [0002](0002-ollama-no-sdk-hand-rolled-client.md) | Ollama provider: no SDK, hand-rolled `/api/chat` client | Accepted |
| [0003](0003-middleware-complete-only-defer-streaming.md) | Middleware wraps `Complete` only; defer streaming semantics | Accepted |
| [0004](0004-retry-circuit-reuse-llms-retryable.md) | Retry/circuit middleware reuse `llms.Retryable`, not a ported classifier | Accepted; amended by 0033 |
| [0005](0005-circuit-open-error.md) | Circuit breaker emits a distinct, non-retryable `CircuitOpenError` | Accepted; amended by 0033 |
| [0006](0006-validation-error.md) | Validation middleware: distinct non-retryable `ValidationError`, structural scope only | Accepted; amended by 0045 |
| [0007](0007-toolchoice-required.md) | `ToolChoiceRequired` — force a tool call without naming one | Accepted |
| [0008](0008-prompt-cache-hint.md) | Provider-neutral prompt-cache hint (`ContentPart.CacheBreakpoint`) | Accepted; amended by 0040 |
| [0009](0009-vertex-backend-psc-and-gemini-embeddings.md) | Vertex backend (Anthropic + Gemini embeddings), PSC injection, task-typed embeddings — design of record; v0.4 implementation | Accepted; amended by 0027, 0028, 0029, 0045 |
| [0010](0010-toolcall-provider-signature.md) | Round-trip opaque provider state via `ToolCall.ProviderSignature` (Gemini 3 thought_signature) | Accepted |
| [0011](0011-toolloop-helper.md) | Tool loop helper — scope, API, and non-goals | Accepted; partially superseded by 0017; amended by 0019, 0020, 0026, 0030, 0047 |
| [0012](0012-model-lister.md) | Model listing & per-family upgrade detection (`llms.ModelLister`, per-provider `LatestInFamily`) | Accepted; amended by 0037 |
| [0013](0013-text-token-estimator.md) | Text-level token estimator (`EstimateTextTokens`) — neutral-biased free function distinct from the high-biased middleware estimator | Accepted |
| [0015](0015-vllm-provider.md) | vLLM provider — leaf package, OpenAI Chat Completions wire shape (no auth allowed, no `LatestInFamily`, `Created` is local load time) | Accepted; amended by 0027, 0035 |
| [0016](0016-usage-reasoning-tokens.md) | `Usage.ReasoningTokens` — surface reasoning-model thinking budget alongside visible output | Accepted; partially superseded by 0018; amended by 0034 |
| [0017](0017-toolloop-terminal-tools.md) | Tool loop terminal tools (`ToolResult.Stop`, `OutcomeTerminalTool`) and executed limit turn | Accepted; amended by 0019, 0032 |
| [0018](0018-anthropic-thinking-tokens.md) | Anthropic `ReasoningTokens` from `output_tokens_details.thinking_tokens` (retires the ADR-0016 exception) | Accepted |
| [0019](0019-toolloop-deadline-and-no-iteration-limit.md) | Tool loop `OutcomeDeadline` and `NoIterationLimit` (the loop's context decides deadline vs failure; negative `MaxIterations` is unlimited) | Accepted; amended by 0032 |
| [0020](0020-toolloop-empty-response.md) | Tool loop `OutcomeEmptyResponse` (an empty response is reported, not appended) | Accepted; amended by 0032 |
| [0021](0021-reasoning-content-part.md) | Round-trip provider reasoning as a `ContentReasoning` part (Anthropic thinking blocks); typed `ProviderID` | Accepted; amended by 0030 |
| [0022](0022-reasoning-effort.md) | Provider-neutral reasoning control (`ChatRequest.Reasoning`, `ChatResponse.AppliedReasoning`): 1:1 mapping or omitted, no per-model prediction | Accepted; amended by 0032 |
| [0023](0023-usage-input-includes-cache.md) | `Usage.InputTokens` includes cached input on every provider; cache reads/writes are subsets | Accepted; amended by 0034 |
| [0024](0024-provider-params.md) | Per-request `ProviderParams`: raw provider body fields keyed by `ProviderID`, deep-merged after mapping | Accepted |
| [0025](0025-bucket-distributed-limiter.md) | Generic `bucket` limiter with a Postgres backend (lease rows + renewal for slots; FIFO queue planned, not MVP) | Accepted; amended by 0033, 0034, 0046, 0052, 0054 |
| [0026](0026-context-length-error-kind.md) | Context-window overflow: `ErrorKindContextLength` (deterministic provider signals only) and toolloop `OutcomeContextExceeded` | Accepted; amended by 0030, 0032 |
| [0027](0027-pre-v1-api-cleanup.md) | Pre-v1 API cleanup: `openaicompat` package (`vllm` a permanent alias), `*auth.Credentials` for both Vertex entry points, one `google.Option` for chat and embeddings | Accepted; amended by 0028 |
| [0028](0028-gemini-chat-on-vertex.md) | Gemini chat on Vertex AI: `google.New` accepts `WithVertex`/`WithCredentials`, one backend selector for chat and embeddings, Vertex model-listing prefix | Accepted; amended by 0029, 0037 |
| [0029](0029-vertex-injected-client-auth.md) | Vertex: `WithCredentials` authenticates an injected `WithHTTPClient` (network-only on every provider; caller's client never mutated); `anthropicvertex` fetches the token under the request's context (#214) | Accepted; amended by 0035 and 2026-12-21 (#214) |
| [0030](0030-toolloop-compaction.md) | Tool loop compaction: one `Compact` hook (before each turn, and once on overflow), `OutcomeCompactionError`, separate `CompactionUsage`, `KeepLast`/`Summarize` in the `compact` leaf | Accepted; amended by 0032, 0038, 0039 |
| [0031](0031-attempt-context-observer.md) | Per-attempt correlation: optional `ContextObserver` (each `Event` with its context) and the retry attempt number via `AttemptFromContext`; no chain-order change | Accepted; amended by 0033 |
| [0032](0032-enum-like-types-v1.md) | Enum-like types at v1: the grow list (switches need a `default` case, no silent reclassification), a new `OutcomeKind` still needs an ADR, `CompactReason` fixed for v1 | Accepted |
| [0033](0033-limit-error-classification.md) | Limiter rejections: `LimitError` is neutral to the circuit; `Permanent` and canceled rejections are not retryable (a deadline still is) | Accepted |
| [0034](0034-limiter-config-and-charging.md) | Limiter configuration is validated (`NewInMemoryLimiter` returns an error; `bucket.Limits.Validate` rejects non-finite and overflowing values); usage is charged from the normalized fields with `TotalTokens` as a floor | Accepted |
| [0035](0035-provider-naming.md) | Provider naming: `openai.New` is chat and `NewEmbeddings` embeddings (`New` rejects `WithDimensions`); `anthropicvertex` takes `WithVertex(project, location)`/`WithBaseURL`, no `WithContext`; a test keeps `vllm` in export parity with `openaicompat` | Accepted |
| [0036](0036-recommended-retry-pointer.md) | `RecommendedConfig.Retry` is `*RetryConfig`: nil selects the jittered `DefaultRetryConfig()`, an explicit config keeps `Jitter: 0` (off); copied when the chain is built | Accepted |
| [0037](0037-no-model-listing-on-vertex.md) | No model listing on Vertex AI: `ListModels` (and the one-shot `LatestInFamily`) fail fast with a config error on `anthropicvertex` and Gemini-on-Vertex; the catalog and quotas don't say what a project can call | Accepted |
| [0038](0038-compact-pins-in-flight-prompt.md) | Compaction pins the in-flight prompt: `KeepLast`/`Summarize` keep the last user messages the in-flight turns answer, so a chat transcript's new question survives; summaries are never pinned and keep rolling | Accepted; amended by 0039 |
| [0039](0039-compact-summary-message-format.md) | The compaction summary message is exported (`SummaryMessage`/`SummaryText`) so apps can store and roll it, and its format is fixed for v1; a summary in the head is rolled in place; "compact now" stays `Reason: CompactOverflow` | Accepted |
| [0040](0040-image-and-document-parts.md) | Image and document parts: `ContentImage`/`ContentDocument` with inline bytes (`Media`), user messages only, per-provider mapping with a pre-call `bad_request` for anything unsupported (no per-model prediction); `CacheBreakpoint` on media; `DefaultEstimator` counts media from documented figures; a placeholder under compaction | Accepted; amended by 0041 |
| [0041](0041-tool-result-parts.md) | Image and document content in tool results: `ToolResult.Parts` (text, image, document) beside `Content`, the two exclusive; per-provider mapping (Anthropic blocks, OpenAI output list, Gemini 3 function-response parts) with a pre-call `bad_request` and no fallback; Ollama and `openaicompat` text-only; `toolloop` passes Parts through | Accepted |
| [0042](0042-limiter-composition-and-rollback.md) | Limiter composition: `ratelimit.All` admits only when every limiter admits, reserving in order and rolling back held reservations on a refusal; optional `Rollbacker` on a reservation tells "never sent" from "sent and failed"; built-in limiters release instead | Accepted |
| [0043](0043-input-bound.md) | An input bound beside the estimate: optional `middleware.InputBounder` on a `TokenEstimator` fills `ReservationRequest.BoundUnits` (nil = no bound); `DefaultEstimator` bounds text by UTF-8 bytes plus margins on Anthropic/OpenAI/Google, with a 1,024-token tool allowance on Anthropic; no bound for media, ProviderParams, other providers or embeddings; live tests check it | Accepted |
| [0044](0044-maxtokens-caps-billable-output.md) | `MaxTokens` caps billable output, reasoning included, on Anthropic (incl. Vertex), OpenAI and Gemini (API and Vertex), verified by live tests that hit the cap with and without reasoning; nothing promised for Ollama, `openaicompat`, unset `MaxTokens` or body overrides | Accepted |
| [0045](0045-embedding-media-inputs.md) | Image and document inputs for embeddings: `EmbeddingInput.Parts` (text, image, document) exclusive with `Text`, one vector per input; new `ValidationEmbeddings`; Gemini maps parts 1:1, OpenAI rejects media pre-call; `MaxInputBytes` counts text only; the Vertex route and single-input rule follow genai's routing (the model ID since genai v1.79; text-only on predict); Vertex usage from embedding statistics | Accepted |
| [0046](0046-bucket-caller-transactions.md) | `bucket/postgres` limit changes in a caller's transaction: `EnsureTx` (Ensure's rules, caller owns the transaction and lock waits), `LockLimits` (SELECT ... FOR UPDATE) and an unlocked `Limits` read over a driver-neutral two-method `Tx`; stale checks compare stored values | Accepted; amended by 0054 |
| [0047](0047-toolloop-toolboxes.md) | Tool loop toolboxes: `Config.Toolboxes` (one tool declaration, core and boxes by name), a loop-made `get_toolbox`, union availability, LRU put-away under a cap validated per box (default 20), declared-but-unadvertised calls execute | Accepted |
| [0048](0048-provider-neutral-constructor.md) | Provider-neutral chat constructor: `providers.New(id, Options)` routes every `ProviderID` (Vertex for anthropic and google) to its package; an option a provider can't use is refused, everything else is the provider's own validation; sentinels for unknown provider and unsupported option | Accepted |
| [0049](0049-mcp-module-and-client.md) | MCP module: a nested v0 module `mcp/` (go-sdk kept out of the v1 graph, no SDK types exported) with one shared translation package; `mcpclient` turns a server's tools into `toolloop.Tool` (portable names checked never rewritten, local `$ref`s inlined, fail-closed listing, `isError` model-visible, transport errors loop-visible); reserves `mcpserver` for ADR-0050 | Accepted |
| [0050](0050-mcp-server.md) | `mcpserver`: serves `[]toolloop.Tool` over stateless Streamable HTTP and stdio as an OAuth resource server only (app `TokenVerifier`; package-enforced audience, expiry and scope checks with RFC 6750/9728 challenges; RFC 9728 metadata handler); results are the exact reverse of the client's; `Execute` errors become fixed-message JSON-RPC errors; per-tool scopes deferred; amended for #188: `Options.AllowedHosts` and a default with `Auth` that accepts `Resource`'s host on loopback (reverse proxies); amended for #200: `MetaFromContext` passes a request's app `_meta` keys to `Execute`; amended for #215: request bodies bounded in size and arrival time (`MaxBodyBytes`, `BodyReadTimeout`); §7 extended by 0055 | Accepted |
| [0051](0051-otel-module.md) | OpenTelemetry module: a nested v0 module `otel/` (OTel API only, no root change) whose `llmotel` decorators, tool wrapper and run span emit GenAI spans and metrics pinned to released semconv v1.41.0; app-injected providers, overridable `gen_ai.provider.name`, no content and no error text | Accepted |
| [0052](0052-bucket-detached-leases.md) | `bucket` leases held by ID from another process: `bucket/postgres` detached leases whose row records their own terms (charge, adjusted flag, TTL, hard deadline; schema v2), single-attempt `TryAcquireDetached` and key-checked `RenewLease`/`AdjustLease`/`ReleaseLease`, adjust only while live; `bucket/remote` holder-side `bucket.Limiter` with holder-side waiting and renewal | Accepted; amended by 0054 |
| [0053](0053-mcpclient-meta-and-call-errors.md) | `mcpclient` per-call `_meta` (`Options.Meta`, reserved keys refused, failure is not sent) and classified call errors: `ErrNotSent` only when the call never reaches the SDK, `ErrServerError` (`*CallError`) only for this call's own JSON-RPC answer or a malformed result, `ErrOutcomeUnknown` for everything else, since the go-sdk's errors can't tell "never written" from "written, no answer"; amends ADR-0049 §4.6; amended for go-sdk v1.9.1: the SDK's own resends of a call are turned off, and most failed HTTP requests no longer end a 2026-07-28 session | Accepted |
| [0054](0054-bucket-transient-attempt-timeouts.md) | `bucket` waits: an acquire attempt that runs out of `OpTimeout` before COMMIT is transient and polled again (at most 3 in a row); a timed-out COMMIT stays unknown and ends the wait; `Adjust`/`Release` and `bucket/remote` unchanged | Accepted |
| [0055](0055-mcpserver-bounded-verifier.md) | `mcpserver.BoundedVerifier`: bounds what bogus bearer tokens can cost (token size, lookup time, merged lookups, rate and concurrency limits, rejected-token cache); tokens accepted before skip the limits, so looking up every request, the default, is safe in a flood and a revocation takes effect at once; `AcceptedTTL` opts into caching; a request-less `TokenLookup` because its result is shared | Accepted |
