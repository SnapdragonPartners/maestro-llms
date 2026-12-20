# maestro-llms

A small, app-neutral Go toolkit for talking to LLM and embedding providers
behind one stable interface.

`maestro-llms` gives you a single `ChatClient` / `EmbeddingClient` contract,
one conversation model, and one error model that work the same across
Anthropic, OpenAI, Google (Gemini), and Ollama — plus composable middleware
(retry, timeout, circuit breaker, rate limiting, metrics, validation) and
deterministic fakes for testing. It is intentionally **light**: a thin
adapter layer, not a framework. It carries no application policy, no agent
logic, no pricing tables, and the minimum of third-party dependencies.

It is shared by several consumers with deliberately different needs — Maestro
(desktop/local), Morris (cloud, multi-instance), maestro-cms (content
service, budget-aware chunking), maestro-agents (agent foundation
library), and Dot (a ChatGPT plugin, through the separate `mcp` module's
`mcpserver`) — so nothing in the package may import
product-specific assumptions from any of them. When a feature needs app
context, the answer is an interface the app implements, not a concrete
implementation here.

The binding design is [`docs/specification.md`](docs/specification.md).
Rationale for non-obvious decisions lives in [`docs/adr/`](docs/adr/).
Intentional differences from the original Maestro implementation are tracked
in [`docs/MAESTRO_DIVERGENCES.md`](docs/MAESTRO_DIVERGENCES.md).

## Features

- **One conversation model.** `Message` / `ContentPart` is the single
  representation; each provider adapter translates to/from that provider's
  wire shape at the boundary. Tool calls and results are content parts, not
  side-channel fields, so a conversation round-trips unambiguously.
- **Images and documents.** `llms.Image` and `llms.Document` parts carry
  inline bytes in user messages and in tool results (`ToolResult.Parts`);
  each adapter maps what its provider accepts and rejects the rest before
  the call. See [ADR-0040](docs/adr/0040-image-and-document-parts.md) and
  [ADR-0041](docs/adr/0041-tool-result-parts.md).
- **Reasoning round-trip.** Anthropic `thinking` blocks come back as
  `ContentReasoning` parts and are replayed unchanged when you resend the
  transcript; other providers drop parts that aren't theirs. See
  [ADR-0021](docs/adr/0021-reasoning-content-part.md).
- **Reasoning control.** `ChatRequest.Reasoning` (effort level and/or
  thinking budget) maps 1:1 to each provider's control or is omitted, and
  `ChatResponse.AppliedReasoning` reports what was sent. See
  [ADR-0022](docs/adr/0022-reasoning-effort.md).
- **Per-request provider fields.** `ChatRequest.ProviderParams` deep-merges
  raw body fields into a specific provider's wire request when you know
  more about a model than the neutral API covers. See
  [ADR-0024](docs/adr/0024-provider-params.md).
- **Five chat providers**: Anthropic (Messages), OpenAI (Responses API),
  Google (Gemini via genai), Ollama (hand-rolled `/api/chat`, no SDK),
  OpenAI-compatible servers and gateways such as vLLM and LunaRoute
  (`openaicompat`, OpenAI Chat Completions via openai-go; ADR-0015,
  ADR-0027; `vllm` remains as an alias).
- **Provider from configuration**: `providers.New(id, Options)` builds any
  of them (Vertex included) from a provider ID and common options
  (ADR-0048).
- **Embeddings**: OpenAI and Gemini/Vertex (`gemini-embedding-001`,
  `gemini-embedding-2`), order/ID-preserving, per-request dimension
  override, task-typed (`EmbeddingTask`/`Title`, advisory), image and
  document inputs on Gemini (`EmbeddingInput.Parts`, ADR-0045).
- **Vertex AI backend**: Claude via `anthropicvertex` (separate leaf
  package — base `anthropic` stays Google-dep-free), Gemini chat, and
  Gemini embeddings;
  app-supplied auth + PSC endpoint/transport injection, no ADC discovery.
- **One typed error model.** `*llms.ProviderError` (kind, HTTP status,
  `Retry-After`) and `*llms.LimitError`, both `errors.As`-able, with
  `llms.Retryable` / `llms.RetryAfter` helpers.
- **Prompt-cache hint.** `ContentPart.CacheBreakpoint` — an optional,
  advisory marker (no TTL/policy). Anthropic maps it to `cache_control`;
  OpenAI auto-caches (no-op); Gemini/Ollama ignore it. Output never changes,
  only cache economics.
- **Composable middleware**: validation, retry, per-attempt timeout, circuit
  breaker, rate-limit reservation, metrics/observer — plus `Recommended*`
  helpers that wire the spec's recommended order.
- **Tool loop helper** (`llms/toolloop`): synchronous, app-neutral helper
  for multi-turn tool round trips over a `ChatClient`. Executes
  app-supplied tools, preserves provider signatures, returns a typed
  `Outcome`. Optional compaction and toolboxes (load named tool sets
  mid-run). Deliberately a tool loop, not an agent loop — see
  [ADR-0011](docs/adr/0011-toolloop-helper.md).
- **MCP server tools** (`mcp/mcpclient`, a separate v0 module): connect to
  an MCP server over stdio or Streamable HTTP and run its tools in the tool
  loop as `toolloop.Tool` values, with per-call `_meta` and call errors
  that say whether a retry is safe. The MCP SDK stays out of the core
  module's dependency graph. See
  [ADR-0049](docs/adr/0049-mcp-module-and-client.md) and
  [ADR-0053](docs/adr/0053-mcpclient-meta-and-call-errors.md).
- **MCP server** (`mcp/mcpserver`, same module): serve your `toolloop.Tool`
  values to ChatGPT and other MCP clients over Streamable HTTP (optionally
  as an OAuth resource server) or stdio. See
  [ADR-0050](docs/adr/0050-mcp-server.md).
- **OpenTelemetry** (`otel/llmotel`, a separate v0 module): GenAI-convention
  spans for chat, embeddings, tool calls and tool-loop runs, and duration
  and token-usage metrics for chat and embeddings, exported through the app's own OpenTelemetry SDK. No content and no error
  text leave the process. See [ADR-0051](docs/adr/0051-otel-module.md).
- **Model listing & upgrade detection** (`llms.ModelLister`): optional
  capability for surfacing "newer model available in your family"
  prompts to users — applications decide whether to upgrade, the
  toolkit does not. Per-provider `LatestInFamily` helpers know each
  provider's family-naming convention; Ollama and openaicompat implement
  list-only (no canonical family). See [ADR-0012](docs/adr/0012-model-lister.md).
- **Text-level token estimator** (`llms.EstimateTextTokens`): exported
  `func(string) int` for budget-aware chunking, with documented
  **neutral** bias (distinct from the high-biased middleware
  estimator). See
  [ADR-0013](docs/adr/0013-text-token-estimator.md).
- **Deterministic fakes** (`llms/testllm`) so downstream code tests without
  network.
- **Provider packages are leaf imports.** The core `llms` package pulls no
  provider SDKs; you import only the providers you use. The opt-in
  exception is `llms/providers`, which links them all so configuration can
  pick one.

### Not in scope (by design)

- **Streaming.** `StreamingChatClient` is a forward-declared interface
  (outside the v1 contract until streaming is designed) and is **not
  implemented**, and no middleware forwards it
  ([ADR-0003](docs/adr/0003-middleware-complete-only-defer-streaming.md)). All
  clients/middleware are `Complete`/`Embed`-only. Streaming is deferred until
  a real consumer needs it.
- **OpenAI chat is the Responses API**, not Chat Completions.
- **No automatic embedding chunking / batching.** The caller owns chunking
  (it also owns retry policy, progress, source IDs). Providers return a typed
  error when an input batch exceeds the model limit.
- **No cost/pricing, no story/request attribution, no agent policy.** The
  metrics `Observer` emits provider-neutral facts only; pricing and
  attribution belong to the application.
- **Semantic versioning from v1.0.0.** The
  [stability contract](#stability-contract-v1) says what is covered.

## Install

```sh
go get github.com/SnapdragonPartners/maestro-llms@latest
```

Requires Go 1.26+ (see the [Go version policy](#stability-contract-v1)). Core import path: `github.com/SnapdragonPartners/maestro-llms/llms`.

## Usage

### Chat

```go
import (
	"context"
	"fmt"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic"
)

func run(ctx context.Context, apiKey string) error {
	client, err := anthropic.New(
		anthropic.WithAPIKey(apiKey),
		anthropic.WithModel("claude-haiku-4-5-20251001"),
	)
	if err != nil {
		return err
	}

	temp := float32(0)
	resp, err := client.Complete(ctx, llms.ChatRequest{
		Purpose:     llms.PurposeChat,
		System:      []llms.ContentPart{llms.Text("Answer in one sentence.")},
		Messages:    []llms.Message{llms.UserText("What is a goroutine?")},
		MaxTokens:   256,
		Temperature: &temp, // *float32: nil means "provider default"
	})
	if err != nil {
		return err
	}
	fmt.Println(resp.Text)                 // assistant text
	fmt.Println(resp.StopReason)           // why generation stopped
	fmt.Println(resp.Usage.InputTokens)    // accounting (zero if unknown)
	return nil
}
```

Every provider is constructed the same way and returns an `llms.ChatClient`:

| Provider | Constructor | Notable options |
|---|---|---|
| Anthropic | `anthropic.New(...)` | `WithAPIKey`, `WithModel`, `WithMaxRetries`, `WithHTTPClient` |
| OpenAI | `openai.New(...)` | `WithAPIKey`, `WithModel`, `WithMaxRetries`, `WithBaseURL`, `WithHTTPClient` |
| Google | `google.New(...)` | `WithAPIKey`, `WithModel`, `WithMaxRetries`, `WithBaseURL`, `WithHTTPClient` |
| Ollama | `ollama.New(...)` | `WithBaseURL`, `WithModel`, `WithHTTPClient` |
| OpenAI-compatible (vLLM, LunaRoute, …) | `openaicompat.New(...)` | `WithBaseURL` (required), `WithModel` (required), `WithAPIKey` (optional — vLLM defaults to no auth), `WithHTTPClient` |

The packages with an embeddings client (`openai`, `google`) build it with
`NewEmbeddings(...)` from the same option set; an embeddings-only option such
as `WithDimensions` passed to `New` is a config error
([ADR-0035](docs/adr/0035-provider-naming.md)).

`WithMaxRetries` controls *SDK-level* retries; the toolkit defaults provider
SDK retries to 0 and expects you to use the retry middleware (below) for one
consistent policy.

#### Choosing the provider from configuration (`llms/providers`)

When configuration picks the provider, `providers.New` replaces the switch
over the provider packages
([ADR-0048](docs/adr/0048-provider-neutral-constructor.md)):

```go
import "github.com/SnapdragonPartners/maestro-llms/llms/providers"

client, err := providers.New(llms.ProviderID(cfg.Provider), providers.Options{
    Model:   cfg.Model,   // passed through unchecked
    APIKey:  cfg.APIKey,  // refused by ollama and with Vertex
    BaseURL: cfg.BaseURL, // optional; required by openaicompat (include /v1)
})
if errors.Is(err, providers.ErrUnknownProvider) { /* bad provider name */ }
```

`Options.Vertex` (`Credentials`, `Project`, `Location`) routes
`ProviderAnthropic` through `anthropicvertex` and `ProviderGoogle` to Gemini
on Vertex; other providers refuse it. `Options.HTTPClient` goes to every
provider. An option a provider can't use is a config error matching
`providers.ErrUnsupportedOption`, never silently ignored; a zero field
leaves the provider's default (or its own missing-config error, as for an
empty `Model`), and everything else is the provider package's own
validation. The provider is always explicit, never inferred from the model
name. Importing `llms/providers` links every provider SDK; for
provider-specific options (`WithMaxRetries`, `anthropic.WithRequestOptions`,
…) call the provider package directly.

### Images and documents

Image and document parts carry raw bytes and a media type, in user messages
([ADR-0040](docs/adr/0040-image-and-document-parts.md)) and in tool results
(below):

```go
resp, err := client.Complete(ctx, llms.ChatRequest{
	Messages: []llms.Message{{Role: llms.RoleUser, Content: []llms.ContentPart{
		llms.Document("application/pdf", pdfBytes),
		llms.Image("image/png", pngBytes),
		llms.Text("Summarize the contract and describe the signature page."),
	}}},
	MaxTokens: 1024,
})
```

| Provider | Images | Documents |
|---|---|---|
| Anthropic (also on Vertex) | JPEG, PNG, GIF, WebP | PDF; plain text (UTF-8) |
| OpenAI (Responses) | JPEG, PNG, GIF, WebP | PDF |
| Google (Gemini API and Vertex) | any type, sent as inline data | any type, sent as inline data |
| Ollama | any image type | not supported |
| `openaicompat` | any image type | not supported |

Anything an adapter can't map fails before the call with a `bad_request`
`*llms.ProviderError`. Whether a particular model has vision isn't
predicted: a text-only model answers with the provider's error (or, on some
servers, ignores the image).

The tool loop resends the whole transcript every turn, so a document stays
in every request. On Anthropic, mark it cacheable so later turns read it
from the prompt cache:

```go
doc := llms.Document("application/pdf", pdfBytes)
doc.CacheBreakpoint = true // everything up to and including this part may be cached
```

`compact.Summarize` never sends media to its summarizer; each image or
document in a dropped turn becomes a one-line placeholder.

#### Media in tool results

A tool can return images or documents by setting `Parts` instead of
`Content` ([ADR-0041](docs/adr/0041-tool-result-parts.md)). Parts are text,
image and document parts; setting both fields is an error.

```go
getDocument := toolloop.Tool{
	Definition: llms.ToolDefinition{Name: "get_document", InputSchema: schema},
	Execute: func(ctx context.Context, call llms.ToolCall) (toolloop.ToolResult, error) {
		doc := llms.Document("application/pdf", pdfBytes)
		doc.CacheBreakpoint = true // Anthropic: cache it for the rest of the loop
		return toolloop.ToolResult{Parts: []llms.ContentPart{llms.Text("statement.pdf"), doc}}, nil
	},
}
```

| Provider | Media in a tool result |
|---|---|
| Anthropic (also on Vertex) | same image and document types as in a user message |
| OpenAI (Responses) | same image and document types as in a user message |
| Google (Gemini API and Vertex) | any type, **Gemini 3 only** |
| Ollama, `openaicompat` | not supported (text parts only) |

Media is never moved into another message: an unsupported result fails
before the call with a `bad_request` `*llms.ProviderError`. On Gemini, use a
Gemini 3 model. Older models return a 400 on the Gemini API, and on Vertex
they accept the request but answer without seeing the media. Code that
reads `ToolResult.Content` (logging, audit) sees an empty string for such a
result and should read `Parts` too.

### Tool use

Tool calls and results are content parts; a round trip is: request with
tools → inspect `resp.ToolCalls` → send results back as a tool message.

```go
weather := llms.ToolDefinition{
	Name:        "get_weather",
	Description: "Get the current weather for a city.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
}

first, err := client.Complete(ctx, llms.ChatRequest{
	Purpose:    llms.PurposeChat,
	Messages:   []llms.Message{llms.UserText("Weather in Paris?")},
	Tools:      []llms.ToolDefinition{weather},
	ToolChoice: llms.ToolChoice{Type: llms.ToolChoiceTool, Name: "get_weather"},
	MaxTokens:  512,
})
// ... handle err ...

tc := first.ToolCalls[0] // tc.ID, tc.Name, tc.Parameters (json.RawMessage)

final, err := client.Complete(ctx, llms.ChatRequest{
	Purpose: llms.PurposeChat,
	Messages: []llms.Message{
		llms.UserText("Weather in Paris?"),
		first.Message, // the assistant turn that requested the tool
		llms.ToolResultMessage(llms.ToolResult{
			ToolCallID: tc.ID,
			Content:    `{"city":"Paris","temp_c":18,"summary":"clear"}`,
		}),
	},
	Tools:     []llms.ToolDefinition{weather},
	MaxTokens: 512,
})
// final.Text is the model's answer using the tool result
```

`ToolChoice.Type` is `ToolChoiceAuto` (default), `ToolChoiceNone`,
`ToolChoiceRequired` (model must call one of the offered tools, its pick),
or `ToolChoiceTool` (force a specific named tool). `Required` maps to
Anthropic `any` / OpenAI `required` / Gemini ANY-mode; on Ollama both
`Required` and `Tool` are best-effort (it has no `tool_choice`). A
`Required`/`Tool` choice with no tools offered is rejected up front.
Provider differences are documented in
[`docs/MAESTRO_DIVERGENCES.md`](docs/MAESTRO_DIVERGENCES.md).

#### Reasoning parts

Current Anthropic models think by default. Each `thinking` /
`redacted_thinking` block comes back in `resp.Message` as a
`ContentReasoning` part. Append `resp.Message` as-is, and the blocks go back
on the next request, which a tool loop needs. `Reasoning.Text` is for display
only and is empty unless the app asks for summarized thinking. Other providers
drop reasoning parts that aren't theirs, so a transcript can switch providers.

Anthropic binds each thinking block to the conversation before it. **If you
edit history** (drop or rewrite earlier turns, compact client-side), remove
all reasoning first with `llms.WithoutReasoning(msgs)`. Otherwise newer
Anthropic accounts reject the request with `400 ... bound to a different
conversation`. Appending is always safe, and `toolloop` only appends unless
`Config.Compact` is set: a compaction hook that drops or rewrites turns must
remove reasoning first, as both `llms/toolloop/compact` policies do
([ADR-0030](docs/adr/0030-toolloop-compaction.md)).

#### Reasoning control

```go
resp, err := client.Complete(ctx, llms.ChatRequest{
	Messages:  msgs,
	Reasoning: &llms.ReasoningConfig{Effort: llms.ReasoningEffortLow},
})
// resp.AppliedReasoning is what the adapter actually sent (nil: nothing,
// so the model default applied).
```

Each adapter maps a value to exactly one provider setting, or omits it when
the provider has no equivalent. An unsupported value never fails locally; it
runs at the model default, and `AppliedReasoning` shows that. Adapters don't
guess which values a particular model accepts, so a value the provider
supports but the model rejects comes back as the provider's error. For
example, Opus 5.5 can't disable thinking, so `ReasoningEffortNone` (sent as
`thinking: disabled`) gets a 400.

| Neutral | Anthropic | OpenAI / openaicompat | Google | Ollama |
|---|---|---|---|---|
| `None` | `thinking: disabled` | `none` | — | `think: false` |
| `Minimal` | — | `minimal` | `MINIMAL` | — |
| `Low`/`Medium`/`High` | `output_config.effort` | same | `LOW`/`MEDIUM`/`HIGH` | `think: "low"`… |
| `XHigh`/`Max` | `output_config.effort` | same | — | — |
| `BudgetTokens` | `thinking: enabled, budget_tokens` | — | `thinkingBudget` | — |

Gemini takes `thinkingLevel` on Gemini 3 and `thinkingBudget` on 2.5. Set the
field that fits your model. OpenAI-compatible servers vary: on LunaRoute,
GLM-5.3 treats effort as a soft bound and DeepSeek turns reasoning off at
`None`.

#### Provider-specific fields (`ProviderParams`)

```go
resp, err := client.Complete(ctx, llms.ChatRequest{
	Messages: msgs,
	ProviderParams: map[llms.ProviderID]map[string]any{
		llms.ProviderVLLM:   {"chat_template_kwargs": map[string]any{"enable_thinking": false}},
		llms.ProviderGoogle: {"generationConfig": map[string]any{"candidateCount": 1}},
	},
})
```

Each adapter merges only its own entry, after mapping everything else, so a
request can carry fields for several providers. Objects merge recursively,
so the Gemini entry above keeps the adapter's temperature and max tokens.
Any other value replaces what the adapter mapped. Values must marshal to
JSON, or the call fails as `bad_request`. Overrides are outside the
stability contract, and estimation and rate-limiting middleware don't see
them. If an override replaces a mapped reasoning field, that field drops out
of `AppliedReasoning`.

### Tool loop (`llms/toolloop`)

For multi-turn tool use, `llms/toolloop` wraps the round trip shown above
over a `ChatClient`: it sends the request, executes every tool call the
model emits, appends the matching tool results, and repeats until the
model returns a final answer or the loop hits a stop condition.

```go
import "github.com/SnapdragonPartners/maestro-llms/llms/toolloop"

weather := toolloop.Tool{
	Definition: llms.ToolDefinition{Name: "get_weather", InputSchema: schemaJSON},
	Execute: func(ctx context.Context, call llms.ToolCall) (toolloop.ToolResult, error) {
		// Unmarshal call.Parameters yourself. Return ToolResult{IsError: true}
		// for model-visible failures the loop should let the model recover
		// from; return a non-nil error for loop-fatal ones.
		return toolloop.ToolResult{Content: `{"city":"Paris","temp_c":18}`}, nil
	},
}

out := toolloop.Run(ctx, toolloop.Config{
	Client:  client,
	Request: llms.ChatRequest{Messages: []llms.Message{llms.UserText("Weather in Paris?")}},
	Tools:   []toolloop.Tool{weather},
})

switch out.Kind {
case toolloop.OutcomeFinalAnswer:
	fmt.Println(out.Response.Text)
case toolloop.OutcomeTerminalTool, toolloop.OutcomeEmptyResponse,
	toolloop.OutcomeMaxIterations, toolloop.OutcomeLLMError,
	toolloop.OutcomeContextExceeded, toolloop.OutcomeCompactionError,
	toolloop.OutcomeToolError, toolloop.OutcomeCanceled, toolloop.OutcomeDeadline:
	// inspect out.Err, out.Messages, out.TotalUsage
default:
	// a kind added in a later release (ADR-0032): inspect out.Err, out.Messages
}
```

`MaxIterations` bounds the number of tool-calling turns. Zero means the
default of 8. The limit-hitting turn's tools are executed and their results
appended, then the loop stops with `OutcomeMaxIterations` without another
provider call. `toolloop.NoIterationLimit` (any negative value) removes the
ceiling ([ADR-0019](docs/adr/0019-toolloop-deadline-and-no-iteration-limit.md)).

When the loop's own context reaches its deadline during a model call or a
tool, the outcome is `OutcomeDeadline` ("ran out of time"), not an LLM or
tool error; `errors.Is(out.Err, context.DeadlineExceeded)` holds. A
per-attempt deadline from the `Timeout` middleware leaves the loop's context
live, so it is still `OutcomeLLMError`. An explicit cancel is
`OutcomeCanceled`.

If the model returns no text and no tool calls, typically a reasoning
model that spent its whole output budget on reasoning, the outcome is
`OutcomeEmptyResponse` ([ADR-0020](docs/adr/0020-toolloop-empty-response.md)).
`out.Response.StopReason` and `out.TotalUsage.ReasoningTokens` show why. The
empty message is not appended, so `out.Messages` can be continued directly,
for example by appending a user message asking the model to finish, or
retried with a larger `MaxTokens`.

If the transcript outgrows the model's context window, the outcome is
`OutcomeContextExceeded` ([ADR-0026](docs/adr/0026-context-length-error-kind.md)).
`out.Messages` is the transcript that was sent, unchanged, so the app can
shorten it (`llms.WithoutReasoning`, then trim or compact the history) and
run again with it as `Request.Messages`. It relies on the provider signalling
overflow, which Ollama does not (it silently truncates to `num_ctx`); an
overflow without a recognizable signal stays `OutcomeLLMError`.

#### Compaction

Set `Config.Compact` to let the loop shorten its own transcript and keep
going ([ADR-0030](docs/adr/0030-toolloop-compaction.md)). The hook runs
before every model call, with the last response's `Usage` so it can compare
the transcript's size to the app's budget (the toolkit doesn't know the
model's window), and again when the provider reports an overflow, after
which the loop retries once with the compacted transcript. Returning nil
`Messages` means "no change". `llms/toolloop/compact` ships two policies:

```go
// Drop all but the last 4 turns once the transcript reaches 150k tokens,
// or whenever the provider reports an overflow.
keep, _ := compact.KeepLast(compact.KeepLastConfig{Turns: 4, AtTokens: 150_000})

// Or replace older turns with a summary written by a (possibly cheaper) model.
sum, _ := compact.Summarize(compact.SummarizeConfig{Client: cheap, KeepTurns: 4, AtTokens: 150_000})

out := toolloop.Run(ctx, toolloop.Config{Client: client, Request: req, Tools: tools, Compact: sum})
// out.Compactions counts compactions; out.CompactionUsage is the
// summarizer's usage, apart from out.TotalUsage.
```

Both keep the first user message (the task) and the prompt the loop is
answering (for a chat app, the new question after the history;
[ADR-0038](docs/adr/0038-compact-pins-in-flight-prompt.md)), cut only
between turns so a tool call is never separated from its result, and strip reasoning
(`llms.WithoutReasoning`). A hook error or an invalid compacted transcript
ends the run with `OutcomeCompactionError`.

The policies also work on stored history outside `Run`, for example before
a chat turn: pass `CompactInput{Reason: toolloop.CompactOverflow}` to
compact now. To keep a summary between turns, store
`compact.SummaryText(msg)` and rebuild the transcript with
`compact.SummaryMessage(text)` in its place, after the first message or as
the first message, so the next compaction rolls it
([ADR-0039](docs/adr/0039-compact-summary-message-format.md)).

#### Toolboxes

When a run offers many tools, set `Config.Toolboxes` so the model starts
with a small core set and loads the rest by name with the loop's
`get_toolbox` tool ([ADR-0047](docs/adr/0047-toolloop-toolboxes.md)).
`Config.Tools` declares every tool once; `Core` and each toolbox refer to
tools by name, and a tool may be in several toolboxes:

```go
out := toolloop.Run(ctx, toolloop.Config{
	Client:  client,
	Request: req,
	Tools:   allTools, // every tool, declared once
	Toolboxes: &toolloop.Toolboxes{
		Core: []string{"help", "search"}, // always offered, never put away
		Boxes: []toolloop.Toolbox{
			{Name: "files", Description: "Upload, list and share files.", Tools: []string{"list_files", "share_file", "search"}},
			{Name: "images", Description: "Crop, resize and caption images.", Tools: []string{"crop", "resize", "list_files"}},
		},
		Loaded:   saved.LoadedToolboxes, // from the previous run's Outcome
		MaxTools: 0,                     // 0 = DefaultMaxTools (20); toolloop.NoToolLimit = no cap
	},
})
saved.LoadedToolboxes = out.LoadedToolboxes
```

The app owns the toolbox catalog: if it removes or renames a toolbox, it
must filter the stored names against the toolboxes it still declares,
because an unknown name in `Loaded` makes `Run` reject the config.

Each turn offers `get_toolbox`, the core tools and every loaded toolbox's
tools, in `Config.Tools` order. Past the cap, loading a toolbox puts away
the least recently used other one; a tool another loaded toolbox or core
still supplies stays offered, and `get_toolbox`'s result tells the model
what arrived and what went. Every toolbox must fit within the cap with the
core tools, or `Run` rejects the config. Loading grants nothing: the loop
also executes a call to a declared tool the turn did not offer (the
`ToolCallEvent` has `Unadvertised` set), so executors validate their own
arguments and check access as always.

#### Unbounded runs

`NoIterationLimit` needs no context deadline. Two patterns suit a
long-running agent:

- **One endless `Run`.** A tool blocks until the next event arrives and
  returns it as the tool result. Each turn is appended to the transcript,
  so it grows until it reaches the model's context limit; set
  `Config.Compact` (see Compaction above) so the run can shorten it and
  continue.
- **One `Run` per event.** The app owns memory between events and builds
  each `Request` from it. Every run is bounded by its own work, and the
  transcript never outgrows what the app chooses to carry.

#### Structured output via a terminal tool

To get a schema-validated result, give the model a terminal tool and set
`ToolResult.Stop` on a valid submission ([ADR-0017](docs/adr/0017-toolloop-terminal-tools.md)).
The loop ends with `OutcomeTerminalTool` and no extra model call:

```go
submit := toolloop.Tool{
	Definition: llms.ToolDefinition{Name: "submit_findings", InputSchema: findingsSchema},
	Execute: func(ctx context.Context, call llms.ToolCall) (toolloop.ToolResult, error) {
		var f Findings
		if err := json.Unmarshal(call.Parameters, &f); err != nil || f.Validate() != nil {
			// Model-visible: the model fixes its arguments and resubmits.
			return toolloop.ToolResult{Content: "invalid findings: ...", IsError: true}, nil
		}
		return toolloop.ToolResult{Content: "accepted", Stop: true}, nil
	},
}

out := toolloop.Run(ctx, toolloop.Config{
	Client:  client,
	Request: req,
	Tools:   []toolloop.Tool{readFile, grep, submit},
	// Optional: llms.ToolChoice{Type: llms.ToolChoiceRequired} keeps the model
	// from ending with plain text instead of submitting. Not every model
	// accepts forced choice (Claude Opus 5.5 rejects "tool"/"any" with
	// bad_request); for those, rely on the system prompt instead.
})
if out.Kind == toolloop.OutcomeTerminalTool {
	var f Findings
	_ = json.Unmarshal(out.TerminalCall.Parameters, &f) // already validated
}
```

`Stop` acts like a `return` within the assistant turn. Earlier calls in the
turn have already run; later calls are not executed and receive a
synthesized "not executed" error result. `out.Messages` stays well-formed
and can be fed back into `Complete`. A terminal call on the turn that hits
`MaxIterations` is still honored. Setting `Stop` and `IsError` together is
rejected as `OutcomeToolError`.

The helper is deliberately a tool loop, not an agent loop: no agent state,
persistence, audit taxonomy, authorization, tool registries, or built-in
tool adapters. See [`docs/toolloop-proposal.md`](docs/toolloop-proposal.md)
and [ADR-0011](docs/adr/0011-toolloop-helper.md) for the full design and
binding non-goals.

### MCP server tools (`mcp/mcpclient`)

`mcpclient` turns an MCP server's tools into `toolloop.Tool` values. It
lives in a separate Go module, `github.com/SnapdragonPartners/maestro-llms/mcp`
(v0, tagged `mcp/vX.Y.Z`), so the MCP SDK reaches only the apps that import
it, and it is outside the [stability contract](#stability-contract-v1) until
its own v1 ([ADR-0049](docs/adr/0049-mcp-module-and-client.md)).

```sh
go get github.com/SnapdragonPartners/maestro-llms/mcp@latest
```

```go
import "github.com/SnapdragonPartners/maestro-llms/mcp/mcpclient"

cmd := exec.Command("my-mcp-server") // set cmd.Env for any secrets it needs
sess, err := mcpclient.Connect(ctx, mcpclient.Command(cmd), mcpclient.Options{
	// Optional: namespace the names the model sees. Execute still calls
	// the server's own name.
	Name: func(n string) string { return "files_" + n },
})
if err != nil { /* ... */ }
defer sess.Close() // stops the server process

mcpTools, err := sess.Tools(ctx)
if err != nil { /* ... */ }
out := toolloop.Run(ctx, toolloop.Config{
	Client:  client,
	Request: req,
	Tools:   append(localTools, mcpTools...),
})
```

For a remote server use `mcpclient.StreamableHTTP(url, httpClient)`; the
`http.Client` carries any credentials, since the package sources none. A
redirect to another origin isn't followed unless your client sets
`CheckRedirect` (or the process sets the MCP SDK's
`MCPGODEBUG=followallredirects=1`).

- **Names.** A name the model sees must match `^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`,
  which every provider accepts. A tool that breaks it is reported, not
  renamed: use `Options.Name` to map it, or `Options.Filter` to leave it out.
  Collisions between servers are yours to avoid (the loop rejects duplicate
  names). With `toolloop` toolboxes on, `get_toolbox` is reserved for the
  loop, so map or filter a server tool of that name (the loop's
  `ConfigError` names it).
- **Fail closed.** If any listed tool is invalid (its name, a name collision,
  a schema with a recursive or remote `$ref`, or a tool the MCP SDK itself
  drops as invalid), `Tools` returns no tools and an error with one
  `*mcpclient.InvalidToolError` per bad tool.
- **Schemas.** Local `$ref`s are inlined, because Gemini doesn't accept
  them. Nothing else is rewritten.
- **Errors.** An MCP `isError` result comes back as `IsError: true`, which
  the model sees and the loop continues. A transport or protocol failure is
  an `Execute` error, which stops the loop with `OutcomeToolError`. Every
  `Execute` error is exactly one of `mcpclient.ErrNotSent` (never sent, a
  retry is safe), `mcpclient.ErrServerError` (the server answered; a
  `*mcpclient.CallError` with the JSON-RPC code and message, or with
  `Malformed` set for a result the client can't use, such as one asking for
  more input) or
  `mcpclient.ErrOutcomeUnknown` (it may have run). When the client can't be
  sure, it says unknown, never not sent. It doesn't resend a call, but Go's
  HTTP transport can replay one, so send an idempotency key with a write
  that must not repeat
  ([ADR-0053](docs/adr/0053-mcpclient-meta-and-call-errors.md)).
- **Per-call `_meta`.** `Options.Meta` returns the `_meta` to send with each
  call, read from the `ctx` `Execute` gets (a run ID, an idempotency key).
  Keys MCP reserves are refused, and a `Meta` error fails the call as not
  sent.
- **Results.** Text, images and embedded documents map to `Content` or
  `Parts`. Audio comes back as an `IsError` result.
- **Snapshot.** `Tools` lists the tools once; call it again to pick up
  changes. A `Session` is safe for concurrent use, and you own `Close`.

### MCP server (`mcp/mcpserver`)

`mcpserver` serves `toolloop.Tool` values (the same ones `toolloop.Run`
takes) to MCP clients such as ChatGPT. It is in the same v0 module as
`mcpclient` and shares its name and result rules, so `mcpclient` can
consume what it serves, provided each schema passes the client's `$ref`
normalization ([ADR-0049 §4.4](docs/adr/0049-mcp-module-and-client.md);
a schema without `$ref`s always does) ([ADR-0050](docs/adr/0050-mcp-server.md)).

```go
import "github.com/SnapdragonPartners/maestro-llms/mcp/mcpserver"

yes := true
srv, err := mcpserver.New(tools, mcpserver.Options{
	Annotations: map[string]mcpserver.Annotations{
		"vault_get": {ReadOnly: &yes}, // clients may skip the confirmation prompt
	},
	Auth: &mcpserver.Auth{
		Resource:             "https://dot.example.com/mcp",
		AuthorizationServers: []string{"https://auth.example.com"},
		Scopes:               []string{"vault"},
		Verifier:             verifyJWT, // yours: signature, issuer, expiry
	},
	OnError: func(ctx context.Context, err error) { log.Print(err) },
})
if err != nil { /* one *mcpserver.InvalidToolError per bad tool */ }

mux := http.NewServeMux()
mux.Handle("/mcp", srv.Handler())
mux.Handle(srv.MetadataPath(), srv.MetadataHandler())
```

Inside a tool, `mcpserver.TokenInfoFromContext(ctx)` returns the verified
user (`Subject`, `Scopes`, `Extra`), and `mcpserver.MetaFromContext(ctx)`
returns the `_meta` the client sent with the call (what `mcpclient`'s
`Options.Meta` sends: a run ID, an idempotency key), without MCP's own
keys. `_meta` is unverified client input: use it as context or an
idempotency hint, never for authorization or scoping. For a local server, `srv.ServeStdio(ctx)`
serves over stdin/stdout without auth.

- **Resource server only.** The package checks tokens and publishes
  protected resource metadata (RFC 9728). Your `TokenVerifier` checks the
  token's signature, issuer and expiry; the package then requires a
  non-empty `Subject`, an `Audience` containing `Resource` (or
  `Auth.Audience`), an unexpired `Expiration` and every scope in `Scopes`,
  and answers with the RFC 6750 challenges MCP clients expect. A
  verifier's error text never reaches the client.
- **Bounding token checks.** Anyone on the internet can send a bearer
  token. If checking one costs a database or network call, wrap the check
  in `mcpserver.BoundedVerifier(lookup, mcpserver.BoundOptions{})`: it caps
  token size and lookup time, merges simultaneous lookups of one token,
  limits the rate and number of lookups for tokens it hasn't accepted
  before, and remembers rejected ones for a minute. Accepted tokens are
  looked up on every request, so a revocation takes effect at once; set
  `AcceptedTTL` to cache them for that long instead
  ([ADR-0055](docs/adr/0055-mcpserver-bounded-verifier.md)).
- **The authorization server is yours** (or your identity provider's). For
  ChatGPT it needs RFC 8414 or OIDC discovery, PKCE with `S256`, client
  registration by Client ID Metadata Documents and/or dynamic client
  registration, the RFC 9207 `iss` parameter in authorization responses,
  and the RFC 8707 `resource` copied into the token's `aud`.
- **Errors.** `IsError` results reach the model. An `Execute` error, or a
  `ToolResult` the loop would reject, reaches the client as a fixed
  `tool "<name>" failed` JSON-RPC error; the real error goes to `OnError`.
- **Validation.** `New` rejects, with one `InvalidToolError` each, a name
  that breaks the portable rule, a duplicate name, a nil `Execute`, and a
  schema that isn't an object schema the MCP SDK accepts. Schemas are
  served as given; `$ref`s are left for the client (`mcpclient` inlines
  the ones it can and fails its listing on the rest, per ADR-0049 §4.4).
- **Transport.** Stateless Streamable HTTP with JSON responses, so it runs
  on several instances behind a load balancer. CORS, rate limits and
  ChatGPT's optional mTLS are your middleware around `Handler`.
  DNS-rebinding protection checks the `Host` header: a request arriving on
  a loopback address must name a loopback host or, with `Auth`,
  `Resource`'s host, so a server on `127.0.0.1` behind a reverse proxy
  that forwards the public `Host` works as is. Set
  `Options.AllowedHosts` to accept exactly the hosts you list on every
  request instead (loopback hosts aren't implied). A request body is
  limited to 4 MiB (413) and must arrive within 10 seconds;
  `Options.MaxBodyBytes` and `Options.BodyReadTimeout` change either. The
  time limit covers only the body, not the tool call. Set
  `http.Server.ReadHeaderTimeout` yourself. A client
  that disconnects doesn't cancel a running tool, so a tool that can run
  long should bound its own work. Arguments reach `Execute` as sent, but
  over HTTP with protocol 2026-07-28 the go-sdk rejects a number outside
  float64's range (`1e1000`) before the call (an upstream limit).
- **Not yet:** per-tool scopes (ChatGPT's `securitySchemes`), resources,
  prompts, `structuredContent`.

### OpenTelemetry (`otel/llmotel`)

`llmotel` exports calls as OpenTelemetry GenAI spans and metrics. It lives in
a separate Go module, `github.com/SnapdragonPartners/maestro-llms/otel` (v0,
tagged `otel/vX.Y.Z`), so OpenTelemetry reaches only the apps that import it
([ADR-0051](docs/adr/0051-otel-module.md)). It uses only the OpenTelemetry
API: your app sets up the SDK, exporters and endpoint, and passes its
providers in.

```sh
go get github.com/SnapdragonPartners/maestro-llms/otel@latest
```

```go
import "github.com/SnapdragonPartners/maestro-llms/otel/llmotel"

tel, err := llmotel.New(llmotel.Options{TracerProvider: tp, MeterProvider: mp})
// Attempt layer innermost (spans + metrics), logical-call layer outside (span only).
chat := tel.ChatCall()(middleware.RecommendedChat(tel.Chat()(base), cfg))
out := tel.Run(ctx, toolloop.Config{
	Request: req,
	Client:  chat,
	Tools:   tel.Tools(tools),
}, llmotel.RunOptions{AgentName: "reviewer"})
```

- **What you get.** A `chat {model}` CLIENT span per provider attempt (with
  the retry attempt number), a `maestro_llms.call chat {model}` span per
  logical call, `execute_tool {tool}` and `invoke_agent` spans that nest
  under the caller's span, and the `gen_ai.client.operation.duration` and
  `gen_ai.client.token.usage` histograms. Embeddings work the same way.
- **Conventions.** It follows the GenAI semantic conventions as released in
  semconv v1.41.0. They are unstable and have since moved to their own
  repository, which hasn't released yet. When it does, a minor version of
  this module moves to it and the release notes list every renamed name.
- **Metrics come from one layer.** `Chat()` records metrics and `ChatCall()`
  doesn't. Don't wrap with `Chat()` both inside and outside a chain.
- **Provider name.** `gen_ai.provider.name` can't see the deployment, so
  Google defaults to `gcp.gen_ai`. Set `Options.ProviderName` to say
  `gcp.vertex_ai` or name an OpenAI-compatible vendor.
- **No content.** Prompts, completions, tool arguments and results, and
  error text are never exported. A failure is described by `error.type`
  only (the `llms.ErrorKind`).

[`examples/otel`](examples/otel) runs a tool loop and exports it over
OTLP/HTTP; [`otel/README.md`](otel/README.md) has the live test.

### Model listing & upgrade detection

Long-running projects pin a model ID at config time; months later a newer
snapshot in the same family may have shipped. The toolkit exposes an
optional `ModelLister` capability (v0.6 / [ADR-0012](docs/adr/0012-model-lister.md))
and a per-provider `LatestInFamily` helper so applications can surface
"Opus 4.7 is available, upgrade from 4.5?" prompts to users — the toolkit
does not auto-update.

```go
// Discover via type assertion (optional capability — see ADR-0012).
lister, ok := client.(llms.ModelLister)
if !ok {
    // This client has no list API. Every adapter in this module asserts
    // successfully; on Vertex AI the call itself fails fast (see below).
    return
}
models, err := lister.ListModels(ctx)
// ...

// Per-provider helper: returns (newer, true) only if a strictly newer
// model exists in the same family as currentID.
newer, found := anthropic.LatestInFamily(currentID, models)
if found {
    fmt.Printf("Newer model in family: %s (released %s)\n",
        newer.ID, newer.Created.Format("2006-01-02"))
}

// Or one-shot, when you don't want to cache the list:
newer, found, err = client.LatestInFamily(ctx, currentID)
```

Per-provider notes:

- **Anthropic** (`anthropic.LatestInFamily`): family = `claude-{opus|sonnet|haiku}`. Crosses generations on purpose — `claude-3-5-sonnet-…` and `claude-sonnet-4-5-…` are both `claude-sonnet`. Ordered by `CreatedAt`.
- **OpenAI** (`openai.LatestInFamily`): family = ID with trailing `-YYYY-MM-DD` stripped (`gpt-5-2026-03-15` → `gpt-5`; `gpt-5-mini-2025-12-01` → `gpt-5-mini`). Self-filtering by family means embedding/image IDs in the catalog never collide with `gpt-*` queries. Ordered by `Created` (Unix seconds).
- **Google** (`google.LatestInFamily`): family = `gemini-{pro|flash|nano|ultra}`. The genai list exposes no created date, so ordering uses parsed numeric version from the ID (`gemini-3-pro` > `gemini-2.5-pro` > `gemini-1.5-pro`). `ModelInfo.Created` is zero.
- **Ollama** (`ListModels` only — **no `LatestInFamily`**): the list is *locally pulled* models via `/api/tags`, not a provider catalog. `ModelInfo.Created` is the local pull time (`modified_at`), not provider release time. `Family` is empty: Ollama tags are community-uploaded under arbitrary names and have no canonical family convention.
- **openaicompat** (`ListModels` only — **no `LatestInFamily`**): the server's `/v1/models` list. `ModelInfo.Created` is whatever the server reports (vLLM reports when it loaded the model). `Family` is empty: served models use arbitrary HuggingFace-style names.
- **Vertex AI** (`anthropicvertex`, and `google` with `WithVertex`): the client satisfies `ModelLister`, but `ListModels` (and the one-shot `LatestInFamily`) fail fast, without a request, with a `config` `ProviderError`. Vertex's Model Garden catalog lists what exists, not what your project can call, so keep the models a Vertex project can use in your own configuration ([ADR-0037](docs/adr/0037-no-model-listing-on-vertex.md)).

Family parsing is intentionally permissive: major-version bumps stay in
the same family. Callers that want stricter pinning (e.g. "stay within
the same major version") filter the `ListModels` result themselves.

Non-goals (binding, ADR-0012): not auto-update, not toolkit-side caching,
not a stable-vs-preview filter, not a cross-provider abstraction over
model identity. Apps build those on top.

### OpenAI-compatible servers (vLLM, LunaRoute)

The `openaicompat` package speaks the OpenAI **Chat Completions** surface,
not the Responses API that the `openai` package uses. It is the client for
self-hosted GPU inference via [vLLM](https://docs.vllm.ai) and for hosted
OpenAI-compatible gateways ([ADR-0015](docs/adr/0015-vllm-provider.md)). It
was originally called `vllm`. That package remains as a permanent
deprecated alias, and the provider ID is now `"openaicompat"`
([ADR-0027](docs/adr/0027-pre-v1-api-cleanup.md)).

```go
import "github.com/SnapdragonPartners/maestro-llms/llms/providers/openaicompat"

client, err := openaicompat.New(
    openaicompat.WithBaseURL("http://my-vllm.internal:8000/v1"), // include /v1
    openaicompat.WithModel("mistralai/Ministral-3-14B-Instruct-2512"),
    // WithAPIKey is OPTIONAL: vLLM's default deployment has no auth.
    // Set it only if your operator configured VLLM_API_KEY.
)
```

Notes:

- **No-auth by default** is the distinguishing feature vs hosted
  providers — an empty `WithAPIKey` is a valid configuration, not a
  config error.
- **`ModelLister` is implemented** (`/v1/models`); **`LatestInFamily` is
  not** — HuggingFace-style names have no canonical family. Same shape
  as Ollama.
- **`ModelInfo.Created` is the load time** on the vLLM instance, not
  the upstream release date. Don't surface it as "released N days ago."
- **Tool calling** works through the standard `tools` / `tool_choice`
  request fields, but actual emission depends on the vLLM server's
  per-model `--tool-call-parser` configuration (Mistral / Hermes /
  Llama / Pythonic / etc.). The toolkit forwards; the server decides.
- **Streaming is deferred** per ADR-0003. vLLM supports SSE; consumers
  needing it should follow the streaming ADR when it lands.

#### Other OpenAI-compatible gateways (LunaRoute)

Hosted routers that speak the Chat Completions wire shape work through
`openaicompat` unchanged. Verified
live against LunaRoute with `glm-5.3` and
`deepseek-4.1-flash`, covering forced and required tool choice, parallel
tool calls, multi-turn `toolloop` runs, and reasoning usage (#54):

```go
client, err := openaicompat.New(
    openaicompat.WithBaseURL("https://gw.lunaroute.com/v1"),
    openaicompat.WithAPIKey(lunaRouteKey), // sent as Authorization: Bearer
    openaicompat.WithModel("glm-5.3"),     // IDs as listed by ListModels
)
```

- Pass the key with `WithAPIKey`. The client ignores `OPENAI_API_KEY` /
  `OPENAI_BASE_URL` from the environment (divergence X6), so the
  `export OPENAI_*` setup from LunaRoute's docs does not configure it.
- Reasoning models return reasoning in a separate `reasoning_content`
  field. `Text` is the answer only, and the reasoning is counted in
  `Usage.ReasoningTokens` / `BillableOutputTokens`.
- LunaRoute limits concurrent requests per key. Set the limiter's
  `MaxConcurrency` (`RateLimit` middleware) to match, so excess calls
  queue locally instead of being rejected upstream.

### Embeddings

```go
import "github.com/SnapdragonPartners/maestro-llms/llms/providers/openai"

emb, err := openai.NewEmbeddings(
	openai.WithAPIKey(apiKey),
	openai.WithModel("text-embedding-3-small"),
)
// ... handle err ...

out, err := emb.Embed(ctx, llms.EmbeddingRequest{
	Purpose:    llms.PurposeEmbedding,
	Dimensions: 256, // optional per-request override
	Inputs: []llms.EmbeddingInput{
		{ID: "a", Text: "the quick brown fox"},
		{ID: "b", Text: "jumps over the lazy dog"},
	},
})
// out.Vectors preserves input order/IDs; out.Vectors[i].Values is []float32
// out.Usage.EmbeddingTokens for accounting
```

Task-typed embeddings are provider-neutral and advisory: `EmbeddingRequest.Task`
(e.g. `llms.EmbeddingTaskRetrievalDocument` / `…RetrievalQuery`) and an
optional `EmbeddingInput.Title` are honored where supported (Gemini) and
ignored where not (OpenAI).

Images and documents embed through `EmbeddingInput.Parts` instead of
`Text` (the two are exclusive). One input gives one vector, whatever the
number of parts, so an image with a caption is one embedding (ADR-0045):

```go
out, err := emb.Embed(ctx, llms.EmbeddingRequest{Inputs: []llms.EmbeddingInput{
	{ID: "photo-1", Parts: []llms.ContentPart{
		llms.Text("Product photo: red running shoe"),
		llms.Image("image/jpeg", jpegBytes),
	}},
}})
```

On Gemini (a multimodal model such as `gemini-embedding-2`, on the Gemini
API or Vertex) the parts go to the provider as one content, and the model
decides which media types it accepts. OpenAI embeddings, and Vertex models
served by the predict API (such as `text-embedding-005`), are text-only: text parts are joined by a blank line and an image or
document is a `bad_request` before the call. `WithMaxInputBytes` limits
the text as sent; media bytes don't count. On Vertex, models on the
`:embedContent` API (by the SDK's routing, any model ID containing `gemini`
or `maas`, `gemini-embedding-001` included) take one input per call.

### Vertex AI (Anthropic, Gemini chat & Gemini embeddings)

For Google Vertex AI (e.g. behind Private Service Connect), auth and the
endpoint are **app-supplied** — the toolkit does no ADC discovery. Anthropic
on Vertex lives in a separate leaf package so the base `anthropic` package
stays Google-dependency-free.

Both Vertex entry points take the same credential type,
`*cloud.google.com/go/auth.Credentials`. Your app builds it once from its GCP
identity (service account / Workload Identity), for example with
`credentials.DetectDefault` ([ADR-0027](docs/adr/0027-pre-v1-api-cleanup.md)).

```go
import (
	"cloud.google.com/go/auth/credentials"

	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic/anthropicvertex"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/google"
)

creds, err := credentials.DetectDefault(&credentials.DetectOptions{
	Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
}) // or any *auth.Credentials your app builds; the toolkit never discovers them

// Claude via Vertex. For PSC also pass WithBaseURL + a WithHTTPClient whose
// transport reaches the PSC endpoint; WithCredentials authenticates it
// (ADR-0029).
chat, err := anthropicvertex.New(
	anthropicvertex.WithVertex("my-proj", "us-central1"), // same order as google.WithVertex
	anthropicvertex.WithModel("claude-sonnet-4@20250514"),
	anthropicvertex.WithCredentials(creds),
	// anthropicvertex.WithBaseURL(pscURL), anthropicvertex.WithHTTPClient(pscClient),
) // returns the same *anthropic.Client (all translation/middleware reused)

// gemini-embedding-001 via Vertex, same creds. Truncation is fail-closed:
// WithMaxInputBytes is REQUIRED unless WithAutoTruncate(true) (genai cannot
// send autoTruncate:false, so an oversized input is rejected client-side
// rather than silently truncated).
emb, err := google.NewEmbeddings(
	google.WithModel("gemini-embedding-001"),
	google.WithVertex("my-proj", "us-central1"),
	google.WithCredentials(creds),
	google.WithMaxInputBytes(8000),
	// google.WithBaseURL(pscURL), google.WithHTTPClient(pscClient),
)

// Gemini chat via Vertex, same creds and the same options (ADR-0028).
gemini, err := google.New(
	google.WithModel("gemini-3.8-flash"),
	google.WithVertex("my-proj", "global"),
	google.WithCredentials(creds),
	// google.WithBaseURL(pscURL), google.WithHTTPClient(pscClient),
)
```

For PSC, `WithHTTPClient` supplies only the network layer (dialer, CA,
proxy) on all three Vertex constructors: the toolkit authenticates a copy of
it with `WithCredentials` and never mutates your client
([ADR-0029](docs/adr/0029-vertex-injected-client-auth.md)). That matches every
direct provider, where an injected client never removes auth.

The endpoint likewise comes only from options. Without `WithBaseURL`, the
`google` clients use the backend's public endpoint (the Gemini API, or the
Vertex global / `us`/`eu` multi-region / regional endpoint for the
`WithVertex` location). They never read `GOOGLE_GEMINI_BASE_URL` /
`GOOGLE_VERTEX_BASE_URL` or a process-wide `genai.SetDefaultBaseURLs`
(divergence G6, as X6 for `OPENAI_*`), so a PSC or gateway host must be
passed as `WithBaseURL`. The API version is pinned too: `v1beta` on the
Gemini API and `v1beta1` on Vertex, never genai's default (`v1` on the
Gemini API since genai v1.78) or `GOOGLE_GENAI_API_VERSION`.

`gemini-embedding-001` is single-input, and so is every Vertex embedding model
the SDK sends to `:embedContent` (ADR-0045): a multi-input request is rejected
with a typed `bad_request` (the toolkit never fans out — the app owns
chunking). On Vertex, embedding responses report `Usage.EmbeddingTokens`.
`google.WithAPIKey` instead selects the direct Gemini API rather than Vertex;
mixing the API key with `WithVertex`/`WithCredentials` fails closed.
`google.New` (chat) and `NewEmbeddings` share one option type; an option a
constructor does not accept (`WithDimensions` on `New`, for example) is a
config error, never ignored.
PSC/DNS/VPC-SC/IAM is your infrastructure's concern, not the toolkit's.

### Middleware

Middleware is `func(Client) Client`, composed with `ChainChat` /
`ChainEmbeddings`. **The first argument is the outermost wrapper, and
composition order is semantically significant — it changes correctness, not
just performance.**

| Middleware | Purpose |
|---|---|
| `ValidationChat` / `ValidationEmbeddings` | Reject structurally invalid requests. Chat: text-only `System`, well-formed image/document parts on user messages or in tool result `Parts` only, `Content` and `Parts` not both set, tool-call↔result pairing, valid roles. Embeddings: `Text` and `Parts` not both set, and `Parts` holding only non-empty text and well-formed image/document parts (ADR-0045). |
| `RetryChat` / `RetryEmbeddings` | Retry while `llms.Retryable`, honoring `RetryAfter`; exponential backoff + optional jitter. |
| `TimeoutChat` / `TimeoutEmbeddings` | Per-attempt `context` deadline. |
| `CircuitChat` / `CircuitEmbeddings` | Three-state breaker; fast-fails with a non-retryable `*CircuitOpenError`; single-flight HalfOpen probe. |
| `RateLimitChat` / `RateLimitEmbeddings` | Reservation protocol against a `ratelimit.Limiter`. |
| `MetricsChat` / `MetricsEmbeddings` | One app-neutral `Event` per call to a narrow `Observer` (success and failure). An `Observer` that also implements `ContextObserver` gets each `Event` with the call's context; with retry outside, `AttemptFromContext` gives the attempt number (ADR-0031). |

The easy path is `RecommendedChat`, which composes the spec's recommended
order — `validation → retry → per-attempt timeout → circuit → rate limit →
metrics → provider`:

```go
import (
	"time"
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
)

c := middleware.RecommendedChat(client, middleware.RecommendedConfig{
	// Retry: nil => DefaultRetryConfig(): 5 attempts, 1s→30s, ×2, ±10% jitter
	Timeout:  30 * time.Second,                // per attempt; 0 omits it
	Circuit:  middleware.DefaultCircuitConfig(),
	Observer: myObserver,                      // optional; nil omits metrics
	// Limiter: someLimiter,                   // optional; nil omits rate limiting
})
resp, err := c.Complete(ctx, req) // same llms.ChatClient interface
```

`RecommendedConfig`'s zero value is usable (validation/retry/circuit on with
defaults, including the jittered retry policy; timeout/rate-limit/metrics
opt-in). `Retry` is a pointer so that leaving it out differs from asking for
no jitter: pass `&cfg` or `new(middleware.RetryConfig{...})` to override it,
and an explicit `Jitter: 0` keeps the backoff deterministic (ADR-0036). For a custom order or subset,
`ChainChat` is the primitive:

```go
c := middleware.ChainChat(client,
	middleware.ValidationChat(),
	middleware.RetryChat(middleware.DefaultRetryConfig()),
	middleware.TimeoutChat(30*time.Second),
)
```

Each retry attempt independently flows through timeout, circuit, and the
rate-limit reservation (retries are real provider traffic, gated like first
attempts). The tradeoffs of reordering (retry vs. reservation, total vs.
per-attempt timeout) are in `docs/specification.md` ("Recommended order").

### Rate limiting

`llms/ratelimit` ships a process-local **token-bucket + concurrency-semaphore**
limiter. You construct it and hand it to the rate-limit middleware (directly
or via `RecommendedConfig.Limiter`); the middleware does the bookkeeping.

```go
import (
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
	"github.com/SnapdragonPartners/maestro-llms/llms/ratelimit"
)

lim, err := ratelimit.NewInMemoryLimiter(ratelimit.Config{
	TokensPerMinute: 100_000, // 0 = token-unlimited
	MaxConcurrency:  8,        // 0 = concurrency-unlimited
	// MaxWait: 0 => block until ctx is done; BufferFactor defaults to 0.9
})
if err != nil { // negative, non-finite or overflowing limits (ADR-0034)
	return err
}

c := middleware.RecommendedChat(client, middleware.RecommendedConfig{
	Limiter: lim, // nil => rate-limit middleware omitted
})
// or compose just the rate-limit middleware yourself (it returns a
// ChatMiddleware, so apply it via ChainChat):
//   c := middleware.ChainChat(client,
//           middleware.RateLimitChat(lim, middleware.DefaultEstimator{}))
```

`ratelimit.Config`'s zero value is usable (a zero dimension is "unlimited").
A nil estimator passed to `RateLimitChat`/`RateLimitEmbeddings` selects
`DefaultEstimator`.
`DefaultEstimator` counts an image from its pixel dimensions and a PDF at
about 4,000 tokens per page, from provider-documented figures for current
models ([ADR-0040](docs/adr/0040-image-and-document-parts.md)), in chat
messages, tool results and embedding inputs
([ADR-0045](docs/adr/0045-embedding-media-inputs.md)). If your model
bills media differently, or you know your documents' page counts, pass your
own `TokenEstimator`.

For a hard budget, the reservation also carries an **upper bound** in
`ReservationRequest.BoundUnits` (nil when none can be established), beside
the estimate in `EstimatedUnits`
([ADR-0043](docs/adr/0043-input-bound.md)). `DefaultEstimator` bounds a
chat request on Anthropic, OpenAI or Google only when it sets `MaxTokens`.
There is no bound for a request with media or `ProviderParams`, for tools on
a provider other than Anthropic, or for any other provider. The bound covers
the request as the adapters send it, so if a client rewrites the body
(`anthropic.WithRequestOptions` with a body option, or an HTTP client or
proxy that adds content), supply your own `InputBounder` or one that returns
ok false. To bound more (image formulas for your models, say), implement the
optional `middleware.InputBounder` on your estimator.

The output half of the bound is `MaxTokens`. On Anthropic (including
Vertex), OpenAI and Gemini (API and Vertex), it caps billable output with
reasoning included, verified by live tests
([ADR-0044](docs/adr/0044-maxtokens-caps-billable-output.md)). A request
that hits the cap ends with the provider's length stop reason, possibly with
an empty reply. Ollama and `openaicompat` leave this to the backend.

The protocol the middleware runs per call is a **reservation**: `Reserve`
(estimate units up front) → run the request → `Commit` (actual `Usage`) →
`Release`. Over-use drives the bucket negative (debt repaid by future
refills) so traffic is never undercounted; `Release` always runs, even if
the request's context was canceled. `Commit` charges input
(`max(InputTokens, EmbeddingTokens)`) plus `BillableOutputTokens` (or
`OutputTokens + ReasoningTokens`), with the provider's `TotalTokens` as a
floor ([ADR-0034](docs/adr/0034-limiter-config-and-charging.md)).

A limiter that exposes the optional `LimiterStats` capability (the in-memory
one does) can be type-asserted for a point-in-time snapshot:

```go
if s, ok := any(lim).(ratelimit.LimiterStats); ok {
	snap, _ := s.Stats(ctx) // available tokens, in-flight count, ...
}
```

#### Shared limits across instances (`bucket`, Postgres)

For a multi-instance deployment (e.g. Cloud Run, or a GitHub app whose every
use shares one upstream concurrency limit), use the generic **`bucket`**
package ([ADR-0025](docs/adr/0025-bucket-distributed-limiter.md)). It is not
LLM-specific: `bucket.Limiter.Acquire(ctx, key, tokens)` blocks until the key
has room for the tokens and one concurrency slot, and returns a `Lease` you
`Adjust` and always `Release`. Backends: `bucket/memory` (process-local) and
`bucket/postgres` (shared, PostgreSQL 13+). `ratelimit.FromBucket` adapts any
of them to the same middleware:

```go
import (
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/SnapdragonPartners/maestro-llms/bucket"
	"github.com/SnapdragonPartners/maestro-llms/bucket/postgres"
	"github.com/SnapdragonPartners/maestro-llms/llms/ratelimit"
)

db := stdlib.OpenDBFromPool(pool) // any *sql.DB; the package imports no driver
bl, err := postgres.New(ctx, db, postgres.Config{}) // fails with *postgres.SchemaError if migrations are missing
// Create the bucket if missing (overwrite=false: the database stays the source of truth).
err = bl.Ensure(ctx, "lunaroute", bucket.Limits{MaxConcurrency: 2}, false)

lim := ratelimit.FromBucket(bl, func(ratelimit.ReservationRequest) string { return "lunaroute" })
c := middleware.RecommendedChat(client, middleware.RecommendedConfig{Limiter: lim})
```

- **Limits live in the database** (`bucket.bucket`), read on every acquire, so
  every instance agrees and a change applies at once. Change them only with
  `Ensure(..., overwrite=true)`, or `EnsureTx(..., overwrite=true)` in your
  own transaction (below); both settle refill under the old rate first
  (with `overwrite=false` they only create a missing bucket); a raw `UPDATE` of the limit columns applies the new rate
  retroactively. Deleting a bucket row cascades to its leases.
- **Editing limits from an admin page** in one transaction with your own
  writes (a stale-save check, an audit record): `Limits` reads the stored
  limits to draw the form; in your transaction, `LockLimits` locks and
  rereads them for the comparison and `EnsureTx(..., overwrite=true)` writes
  the change
  ([ADR-0046](docs/adr/0046-bucket-caller-transactions.md)). Both take a
  `postgres.Tx`: `postgres.SQLTx(tx)` for a `*sql.Tx`, or the two-method
  pgx adapter in its doc comment. Compare stored values with stored values,
  field by field (the stored `BufferFactor` is never 0; `bucket.Limits` is
  not promised comparable), and commit quickly: the bucket's
  `Acquire` and `Adjust` wait behind the lock.
- **Rates are tokens per minute.** Converting a per-second quota is the app's
  job, and the bucket holds a full minute's burst, so lower the rate or
  `BufferFactor` for per-second providers.
- **Concurrency slots are lease rows renewed in the background.** A crashed
  holder's slot frees within `LeaseTTL` (30s); `MaxLeaseDuration` (15m) caps
  a lease that is never released. A lease found expired closes `Lost()` and
  makes `Release` return `bucket.ErrLeaseLost`. Every operation the limiter runs
  on its own is bounded by `OpTimeout` (5s); `EnsureTx` and `LockLimits` run
  in your transaction and are bounded by your context. If Postgres is unreachable, nothing is
  admitted (fail closed).
- **A lease is one slot:** the adapter rejects reservations with
  `EstimatedUnits.Requests > 1`.
- **Waiting is polling** with backoff and jitter (no FIFO queue yet), bounded
  by `MaxWait` or ctx. An attempt that runs out of `OpTimeout` before COMMIT
  admitted nothing, so the wait polls again when the driver reports the
  expiry in a recognized shape (database/sql with pgx does; lib/pq's
  SQLSTATE 57014 is not recognized and still ends the wait); three such
  attempts in a row, a failed COMMIT (its outcome is unknown) or any other
  database error end it (ADR-0054).
- **A process without database access** (a worker that reaches your service
  only over its API) can hold leases through it
  ([ADR-0052](docs/adr/0052-bucket-detached-leases.md)). Your service exposes
  `TryAcquireDetached`, `RenewLease`, `AdjustLease` and `ReleaseLease` (one
  admission attempt, then calls by key and lease ID that any instance can
  serve; the lease row records its own TTL, cap and charge). The worker wraps
  your API in a `remote.Backend` and uses `remote.New(backend, cfg)` as its
  `bucket.Limiter`: it waits and backs off on its side, renews every TTL/3,
  closes `Lost()` when its confirmed validity runs out, and fails closed on
  any error that isn't a capacity refusal. Authorize the key in your API;
  the lease ID is a bearer secret. An adjustment that arrives after its
  lease expired leaves the estimate charged.

**Database migrations.** The package never runs DDL. Apply the files from
`postgres.Migrations()` (golang-migrate naming, in a dedicated `bucket`
Postgres schema) with your own migration tool, **before** deploying a release
that needs them. `postgres.SchemaVersion` is the version a release requires;
`postgres.New` and `postgres.CheckSchema` (for readiness probes and
integration tests) return `*postgres.SchemaError` until it is applied. Unit
tests with fakes pass without the migration, so watch the release notes: any
release that raises `SchemaVersion` opens them with **"Database migration
required"**.

#### Composing limiters

`RecommendedConfig` has one `Limiter` slot. To enforce more than one limit
(say, the host's rate limit and a per-run budget), compose them with
`ratelimit.All` ([ADR-0042](docs/adr/0042-limiter-composition-and-rollback.md)):

```go
lim, err := ratelimit.All(rateLimiter, budgetLimiter) // rate limiter first: wait before holding budget
if err != nil { // no limiters, or a nil one
	return err
}
c := middleware.RecommendedChat(client, middleware.RecommendedConfig{Limiter: lim})
```

A request is admitted only when every limiter admits it. On a refusal, the
reservations already held are rolled back in reverse order and the refusal is
returned unwrapped, so retry and the circuit treat it as they would that
limiter alone. A reservation that implements the optional
`ratelimit.Rollbacker` gets `Rollback` ("never sent") instead of `Release`
("sent, usage unknown"), so a budget can refund it instead of charging it.
The built-in limiters are released and keep their charge.

`All` returns an error, and no limiter, for an empty list or a nil limiter;
don't drop it, since a nil `Limiter` in `RecommendedConfig` means no limiting
at all. The composite exposes no other optional capability: read
`LimiterStats` from the member limiters, which you still hold.

### Text-level token estimation

For consumers that need to estimate the token count of a standalone string
— e.g. budget-aware text chunking before embedding calls — the core
package exposes a free function:

```go
n := llms.EstimateTextTokens(s) // approx token count, char-based
```

The bias is intentionally **neutral** (~4 chars/token, rune-counted), which
is different from the request-shaped middleware estimator's high bias.
Over-estimating during chunking produces smaller-than-necessary chunks and
thus more downstream API calls (waste, not safety), so neutral is the
right default for splitting; consumers add their own safety margin if they
want. The middleware estimator stays high-biased because over-reservation
is the safe error at a rate limiter. See
[ADR-0013](docs/adr/0013-text-token-estimator.md) for why the two
estimators stay separate.

### Errors

One typed model, resolvable through wrapping with `errors.As`:

```go
resp, err := c.Complete(ctx, req)
switch {
case err == nil:
	// ok
case llms.Retryable(err):
	// transient: rate_limited / timeout / unavailable / a temporary
	// local limiter rejection.
	// llms.RetryAfter(err) gives a backoff hint (0 if none).
default:
	var pe *llms.ProviderError
	if errors.As(err, &pe) {
		// pe.Kind (auth, config, bad_request, content_policy,
		// context_length, ...), pe.StatusCode, pe.RetryAfter
	}
}
```

`llms.Retryable` is the single classifier — retry and circuit middleware use
it, no second policy ([ADR-0004](docs/adr/0004-retry-circuit-reuse-llms-retryable.md)).
A `*llms.LimitError` is retryable unless it is marked `Permanent` (the
request can never fit the configured limits) or the wait was canceled. A
temporary rejection (capacity exhausted, `MaxWait` exceeded) is retried. When
a context ends the wait, `Cause` holds its error, so `errors.Is(err,
context.Canceled)` matches. A deadline stays retryable, as a provider
deadline does, because with a per-attempt `Timeout` the caller is still
waiting. The circuit breaker never counts a `LimitError`: a
limiter rejection says nothing about the provider's health
([ADR-0033](docs/adr/0033-limit-error-classification.md)).
`*CircuitOpenError` and `*ValidationError` (from middleware) are deliberately
**non-retryable** ([ADR-0005](docs/adr/0005-circuit-open-error.md),
[ADR-0006](docs/adr/0006-validation-error.md)).

`context_length` means the input does not fit the model's context window:
shorten the conversation before sending it again. Adapters report it only
for a deterministic provider signal (a structured error code, or a
documented message backed by a captured fixture) and otherwise leave the
error `bad_request`; Ollama truncates instead of erroring, so it never
reports it ([ADR-0026](docs/adr/0026-context-length-error-kind.md)).

### Testing your code (fakes)

Downstream tests should not hit the network. `llms/testllm` provides
deterministic fakes implementing `llms.ChatClient` / `llms.EmbeddingClient`:

```go
import "github.com/SnapdragonPartners/maestro-llms/llms/testllm"

fake := &testllm.FakeChatClient{Text: "canned reply"}              // fixed text
fake := &testllm.FakeChatClient{Responses: []llms.ChatResponse{…}} // scripted, in order
fake := &testllm.FakeChatClient{Err: someErr}                      // always errors
fake := &testllm.FakeChatClient{Func: func(ctx context.Context, req llms.ChatRequest) (llms.ChatResponse, error) {
	// full control: assert on req, return anything, simulate latency/errors
}}
```

The fakes are concurrency-safe and record calls, so they compose under the
same middleware as real clients.

## Development

```
make build    # lint + go build ./...
make test     # unit tests with coverage   (single: make test TESTARGS='-run TestName ./llms/...')
make lint     # gofmt + golangci-lint  (strict gate — see below)
make fix      # auto-fix import grouping
make install-hooks   # pre-push lint+test hook
```

The lint gate is strict and enforced in CI (`build-lint-test` + `CodeQL`):
`fieldalignment`, `gocritic` (`rangeValCopy`), `revive` (unused params), and
modernizers (`min`/`max`, `WaitGroup.Go`) all fail the build. Run
`make lint` before pushing.

### Live integration tests

Build-tagged (`//go:build integration`) tests exercise the real provider
APIs. They never run in normal `make test`/CI, and each **skips** unless its
credentials/host are present (so any subset works).

- **`make test-integration`** is the one correct command on every OS — it is
  OS-aware. On **macOS**, AMFI/Gatekeeper blocks freshly built *unsigned*
  test binaries (a plain `go test` wedges in `dyld`), so the target routes
  through a compile + ad-hoc codesign step; on Linux it runs `go test`
  directly. The canonical run is the *Integration (live providers)* CI
  workflow (manual `workflow_dispatch`, Linux + a runner Ollama).

| Provider | Key / host (skipped if unset) | Model override (default) |
|---|---|---|
| Anthropic | `ANTHROPIC_API_KEY`, else `MAESTRO_ANTHROPIC_API_KEY` | `ANTHROPIC_MODEL` (`claude-haiku-4-5-20251001`); reasoning tests: `ANTHROPIC_THINKING_MODEL` and `ANTHROPIC_BUDGET_MODEL` (both `claude-haiku-4-5-20251001`), `ANTHROPIC_REASONING_MODEL` (`claude-opus-5-5`) |
| OpenAI | `OPENAI_API_KEY` | `OPENAI_CHAT_MODEL` (`gpt-5.1`), `OPENAI_EMBED_MODEL` (`text-embedding-3-small`), `OPENAI_REASONING_MODEL` (`gpt-5.4-mini`), `OPENAI_SUMMARY_MODEL` (`gpt-4.1-mini`) |
| Google | `GEMINI_API_KEY`, else `GOOGLE_GENAI_API_KEY` / `GOOGLE_API_KEY` | `GOOGLE_MODEL` (`gemini-3.8-flash`), `GOOGLE_EMBEDDINGS_MODEL` (`gemini-embedding-001`), `GOOGLE_LEVEL_MODEL` (`gemini-3-flash-preview`) |
| Ollama | local daemon at `OLLAMA_HOST` (`http://localhost:11434`) | `OLLAMA_MODEL` (Makefile defaults `llama3.2:1b`); reasoning test: `OLLAMA_THINK_MODEL` (`gpt-oss:20b`); image test runs only with `OLLAMA_VISION_MODEL` (e.g. `mistral-small3.2`) |
| vLLM | `MAESTRO_VLLM` (full base URL incl. `/v1`, e.g. `http://my-vllm:8000/v1`); optional `MAESTRO_VLLM_API_KEY` | `MAESTRO_VLLM_MODEL` (defaults to first model `/v1/models` reports) |
| LunaRoute (via `openaicompat`) | `LUNAROUTE_API_KEY` | `LUNAROUTE_MODELS` (`deepseek-4.1-flash`), `LUNAROUTE_BASE_URL` (`https://gw.lunaroute.com/v1`); image test runs only with `LUNAROUTE_VISION_MODEL` (e.g. `glm-5.3-vision`) |
| Vertex AI (`anthropicvertex`, `google` with `WithVertex`) | `VERTEX_PROJECT` plus Application Default Credentials (`gcloud auth application-default login`; the tests load ADC themselves, the toolkit never does) | Claude: `VERTEX_REGION` (`global`), `VERTEX_ANTHROPIC_MODEL` (`claude-opus-4-6`), `VERTEX_ANTHROPIC_REASONING_MODEL` (`claude-opus-5-5`). Gemini: `VERTEX_GEMINI_LOCATION` (`global`), `VERTEX_GEMINI_MODEL` (`gemini-3.8-flash`), `VERTEX_GEMINI_LEVEL_MODEL` (`gemini-3-flash-preview`), `VERTEX_EMBEDDINGS_LOCATION` (`us-central1`), `VERTEX_EMBEDDINGS_MODEL` (`gemini-embedding-001`), `VERTEX_PREDICT_EMBEDDINGS_MODEL` (`text-embedding-005`). Multimodal embeddings: `VERTEX_MULTIMODAL_EMBEDDINGS_MODEL` (`gemini-embedding-2`), `VERTEX_MULTIMODAL_EMBEDDINGS_LOCATION` (`global`; on 2026-11-11 `gemini-embedding-2` was served on `global` only and `gemini-embedding-2-preview` on `us-central1` only) |

```sh
MAESTRO_ANTHROPIC_API_KEY=sk-ant-… OPENAI_API_KEY=sk-… GEMINI_API_KEY=… make test-integration
MAESTRO_VLLM=http://100.x.x.x:8000/v1 make test-integration   # vLLM live test against your own instance
VERTEX_PROJECT=my-gcp-project make test-integration      # Vertex Claude + Gemini live tests (needs ADC)
```

The `MAESTRO_ANTHROPIC_API_KEY` fallback lets you keep `ANTHROPIC_API_KEY`
unset locally so Claude Code's OAuth auth keeps working in the same shell.
Point Ollama at a **non-reasoning** model (e.g. `llama3.2:1b`): reasoning
models emit a separate `thinking` field this client does not surface.

## Contributing

Work lands via pull request; `main` is branch-protected and CI must pass.
Conventions: a PR that intentionally diverges from Maestro appends a row to
`docs/MAESTRO_DIVERGENCES.md`; a significant structural decision lands an ADR
in `docs/adr/` in the same PR. Don't relitigate decisions the spec or an ADR
already settled, and don't "fix" a deliberate limitation an ADR explains.

## Stability contract (v1)

This section is the compatibility promise, in effect since **v1.0.0**
([#84](https://github.com/SnapdragonPartners/maestro-llms/issues/84)). From
v1.0.0 on, anything this section covers changes incompatibly only in a new
major version with a `/v2` import path. Deprecated identifiers stay for the
life of v1.

**Covered: every exported identifier in the public packages**

| Packages | Notes |
|---|---|
| `llms` | Core interfaces, conversation model, errors, `Usage`, `EstimateTextTokens` |
| `llms/middleware`, `llms/ratelimit` | Middleware, chain helpers, `Recommended*`, the reservation protocol, `FromBucket` |
| `llms/toolloop`, `llms/toolloop/compact` | Loop, outcomes, compaction hook and policies, toolboxes |
| `llms/testllm` | Deterministic fakes |
| `llms/providers/anthropic`, `.../anthropic/anthropicvertex`, `.../google`, `.../ollama`, `.../openai`, `.../openaicompat` | Constructors, options and client methods |
| `llms/providers` | `New`, `Options`, `Vertex` and the two error sentinels; `Options` grows only by new fields ([ADR-0048](docs/adr/0048-provider-neutral-constructor.md)) |
| `llms/providers/vllm` | Deprecated alias of `openaicompat`, kept permanently ([ADR-0027](docs/adr/0027-pre-v1-api-cleanup.md)) |
| `bucket`, `bucket/memory`, `bucket/postgres`, `bucket/remote` | Limiter, lease, backends, `Ensure`, `EnsureTx`, `LockLimits`, `Limits`, `Tx`/`Row` (`SQLTx`), the schema-version API, detached leases (`DetachedLease`/`Validity`, `TryAcquireDetached`, `RenewLease`, `AdjustLease`, `ReleaseLease`) and the `remote` holder |

**Not covered: the `mcp` module.** `github.com/SnapdragonPartners/maestro-llms/mcp`
is a separate Go module at v0 (tags `mcp/vX.Y.Z`), so its API may change in
a minor release until its own v1
([ADR-0049](docs/adr/0049-mcp-module-and-client.md)). It exposes no MCP SDK
types.

**Not covered: the `otel` module.** `github.com/SnapdragonPartners/maestro-llms/otel`
(package `llmotel`) is likewise a separate v0 module (tags `otel/vX.Y.Z`):
its API and its attribute names may change in a minor release, notably when
it moves off semconv v1.41.0 to the GenAI conventions' own release
([ADR-0051](docs/adr/0051-otel-module.md)).

**Covered: documented semantics, not just signatures.** This includes
everything [`docs/specification.md`](docs/specification.md) and the accepted
ADRs specify, for example:

- `Usage` normalization: `InputTokens` includes cached input, with cache
  reads and writes as subsets; `ReasoningTokens` and `BillableOutputTokens`
  ([ADR-0016](docs/adr/0016-usage-reasoning-tokens.md),
  [ADR-0018](docs/adr/0018-anthropic-thinking-tokens.md),
  [ADR-0023](docs/adr/0023-usage-input-includes-cache.md)).
- Error classification: `llms.Retryable` is the single classifier, and the
  meaning of each `ErrorKind`
  ([ADR-0004](docs/adr/0004-retry-circuit-reuse-llms-retryable.md),
  [ADR-0026](docs/adr/0026-context-length-error-kind.md)).
- Middleware composition: first argument outermost, and the order of the
  `Recommended*` chains.
- The reservation protocol (`Reserve` → `Commit` → always `Release`) and
  the `bucket` lease semantics, including fail-closed behavior and `MaxWait`
  as a hard deadline ([ADR-0025](docs/adr/0025-bucket-distributed-limiter.md)).
- Tool-loop semantics: when each `OutcomeKind` is reported, terminal tools,
  and the compaction hook ([ADR-0011](docs/adr/0011-toolloop-helper.md)
  through [ADR-0030](docs/adr/0030-toolloop-compaction.md), and the
  compaction cut rule in
  [ADR-0038](docs/adr/0038-compact-pins-in-flight-prompt.md)).
- The `EstimateTextTokens` formula (rune count divided by 4, rounded up),
  because callers persist chunk boundaries built on it
  ([ADR-0013](docs/adr/0013-text-token-estimator.md)).
- The `compact.SummaryMessage` format: a message it built is recognized by
  `SummaryText` and `Summarize` in every later v1 release, because apps
  store summaries ([ADR-0039](docs/adr/0039-compact-summary-message-format.md)).

A change that makes behavior match its documentation is a bug fix, not a
break. Such fixes ship in patch or minor releases and are called out in the
release notes.

**Enum-like types grow.** New values of `llms.ErrorKind`,
`ContentPartType`, `Role`, `ToolChoiceType`, `ReasoningEffort`,
`EmbeddingTask`, `Purpose` and `ProviderID`, `ratelimit.Operation`, and
`toolloop.OutcomeKind` may be added in minor releases.
A switch over any of them needs a `default` case. A new value comes with a
documented meaning and, where it changes what a caller sees, a release-notes
entry. A new `OutcomeKind` also needs its own ADR, and it doesn't silently
take over cases that an existing value reports.
`toolloop.CompactReason` is the exception: it names the hook's two call
points (before a turn, and on overflow), which are fixed for v1, so a hook
may test `Reason == CompactOverflow` and treat everything else as
before-turn. [ADR-0032](docs/adr/0032-enum-like-types-v1.md) is the decision
of record for this list.

**Interfaces are frozen.** Adding a method to an exported interface would
break every implementation, including consumers' own fakes and wrappers.
That applies to `ChatClient`, `EmbeddingClient`, `ModelLister`, `ratelimit.Limiter`, `Reservation`, `LimiterStats`, `Rollbacker`,
`middleware.Observer`, `ContextObserver`, `TokenEstimator`, `InputBounder`,
`bucket.Limiter`, `bucket.Lease`, `postgres.Tx` and `postgres.Row`
(which apps implement as adapters), and `remote.Backend` (which apps
implement over their own API). So adding a method is a v2 change.
Capabilities grow through new optional interfaces, which callers detect with
a type assertion, as `ModelLister` and `ContextObserver` already do.
New fields on exported structs and new functional options are additive.
Don't use unkeyed struct literals for this package's types.

**Comparability is promised for a named list only:** `llms.ModelRef` (often
used as a map key) and `llms.Usage`. They stay comparable, so any field
added to them is itself comparable. No other struct is promised to be
comparable, even if it is today: a minor release may add a slice, map or
func field to it. Don't compare other structs with `==` or use them as map
keys.

**Exported function types are covered like interfaces.** The signatures of
`middleware.ChatMiddleware`, `middleware.EmbeddingMiddleware`,
`toolloop.Compactor` and each provider's `Option` don't change in v1. The
structs they take or return (for example `toolloop.CompactInput` and
`CompactResult`) may gain fields, like any other struct.

**Dependency upgrades don't break the API.** Per
[ADR-0027](docs/adr/0027-pre-v1-api-cleanup.md), an upgrade that would
change one of the escape-hatch types (listed under "Not covered" below) is a breaking change of this
module. It isn't taken in a v1 minor release. If it's unavoidable (for
example a security fix only in a new major version of the SDK), the new type
arrives through a new option next to the old one, or in `/v2`.
cloud.google.com/go/auth is still pre-1.0, so this is a real constraint on
its upgrades.

**Not covered**

- `Raw` fields (`ChatResponse.Raw`, `EmbeddingResponse.Raw`,
  `ModelInfo.Raw`): provider- and SDK-specific payloads.
- Error message text. Match on types, `ErrorKind` and `errors.As`, not
  strings. That includes the free-form diagnostic `Reason` text of
  `llms.LimitError` and `bucket.LimitError`.
- The dynamic type of an SDK error under `ProviderError.Cause` (and so
  what `errors.As` finds through `Unwrap`): it is whatever the provider's
  SDK returned, and it may change with an SDK upgrade. The `ProviderError`
  fields themselves, including `Kind`, are covered.
- `StopReason` values, which are the provider's own strings, and provider
  model IDs, model families and listing results.
- Provider-side behavior: what a model or API accepts, returns or rejects.
  `ProviderParams` keys and values pass through as the provider defines them
  ([ADR-0024](docs/adr/0024-provider-params.md)).
- What a third-party type does: the public API exposes two types from
  other modules, through three options and one struct field, as deliberate
  escape hatches. `anthropic.WithRequestOptions` takes anthropic-sdk-go's
  `option.RequestOption`; `google.WithCredentials`,
  `anthropicvertex.WithCredentials` and the `providers.Vertex.Credentials`
  field ([ADR-0048](docs/adr/0048-provider-neutral-constructor.md)) take
  cloud.google.com/go/auth's `*auth.Credentials`. The signatures are covered
  like any other. The behavior of those types belongs to their own modules.
  Nothing else in the public API exposes an SDK type.
- Exact default tuning values that aren't part of a documented semantic:
  default backoff timings, the default `TokenEstimator`'s exact numbers
  (only its bias toward over-reserving is promised), its input bound's
  margins and which requests it bounds (only that a bound it returns is an
  upper bound is promised: a margin may grow, and a request may stop being
  bounded), and the coefficients
  `testllm.FakeEmbeddingClient` derives hash vectors from, which may change
  between releases (within one version, the same input always gives the
  same vector). The names, types and documented meaning of the identifiers
  that hold these defaults stay covered.
- `bucket/postgres` table layout: the `bucket` schema's tables are internal
  to the backend. A minor release may raise `postgres.SchemaVersion` with
  new expand-only migrations. Its release notes open with **"Database
  migration required"**, and an unmigrated database gets
  `*postgres.SchemaError`, not wrong behavior.
- Streaming: `StreamingChatClient` and `StreamChunk` are forward
  declarations, not covered until streaming is designed
  ([ADR-0003](docs/adr/0003-middleware-complete-only-defer-streaming.md)).
- Anything under an `internal/` directory, and `examples/`.

**Go version policy.** The `go` directive in `go.mod` is the minimum
language version (currently Go 1.26), not a patch pin. It is raised only when
this module's code or a dependency needs a newer release, and only to a Go
release that is still supported upstream. A raise is noted in the release
notes. This module's
own CI and development builds run on a patched toolchain through the
`toolchain` line, and `govulncheck` runs on every PR. That line doesn't
apply when this module is a dependency. Consumers choose their own toolchain
and should keep it on a supported, patched release.

## Versioning & license

Semantic versioning from v1.0.0: the promise is the
[stability contract](#stability-contract-v1) above. Before v1, v0.x minor
versions could break. Shipped lines: **v0.1.0** (core +
Anthropic chat + OpenAI embeddings), **v0.2.0** (OpenAI/Google/Ollama chat +
error classifier), **v0.3.0** (full middleware set + `Recommended*`),
**v0.4.0** (Anthropic-on-Vertex + Gemini/Vertex embeddings, PSC
endpoint/transport injection, task-typed embeddings — see
[ADR-0009](docs/adr/0009-vertex-backend-psc-and-gemini-embeddings.md)),
**v0.4.1** (OpenAI `incomplete_details.reason` surfaced as `StopReason`),
**v0.4.2** (Gemini `thought_signature` round-trip via
`ToolCall.ProviderSignature` — see
[ADR-0010](docs/adr/0010-toolcall-provider-signature.md)),
**v0.5.0** (`llms/toolloop` synchronous tool-loop helper — see
[ADR-0011](docs/adr/0011-toolloop-helper.md)),
**v0.6.0** (model listing + per-family upgrade detection, text token
estimator — see [ADR-0012](docs/adr/0012-model-lister.md),
[ADR-0013](docs/adr/0013-text-token-estimator.md)),
**v0.7.0** (self-hosted vLLM provider — see
[ADR-0015](docs/adr/0015-vllm-provider.md)),
**v0.7.1** (`Usage.ReasoningTokens` / `BillableOutputTokens` normalization —
see [ADR-0016](docs/adr/0016-usage-reasoning-tokens.md)),
**v0.8.0** (toolloop terminal tools + executed `MaxIterations` limit turn —
see [ADR-0017](docs/adr/0017-toolloop-terminal-tools.md); anthropic-sdk-go
v1.82 / genai v1.75 with the Anthropic client no longer reading SDK
environment defaults; live toolloop and Vertex integration tests),
**v0.8.1** (`openai`/`vllm` ignore `OPENAI_*` environment variables;
`vllm` verified against the LunaRoute gateway; `WithBaseURL` includes
`/v1`), **v0.9.0** (openai-go v3; Anthropic thinking tokens reported
as `ReasoningTokens` — see
[ADR-0018](docs/adr/0018-anthropic-thinking-tokens.md); toolloop
preallocation no longer scales with `MaxIterations`), **v0.10.0**
(toolloop `OutcomeDeadline` and `NoIterationLimit` — see
[ADR-0019](docs/adr/0019-toolloop-deadline-and-no-iteration-limit.md);
`OutcomeEmptyResponse` — see
[ADR-0020](docs/adr/0020-toolloop-empty-response.md); adapters omit
`tool_choice` when no tools are offered), **v0.11.0** (Anthropic
thinking blocks round-trip as `ContentReasoning` parts, plus a typed
`llms.ProviderID` — see
[ADR-0021](docs/adr/0021-reasoning-content-part.md); reasoning control via
`ChatRequest.Reasoning` and `ChatResponse.AppliedReasoning` — see
[ADR-0022](docs/adr/0022-reasoning-effort.md); `InputTokens` includes
cached input on every provider — see
[ADR-0023](docs/adr/0023-usage-input-includes-cache.md); per-request
`ProviderParams` — see [ADR-0024](docs/adr/0024-provider-params.md)), and
**v0.12.0** (the generic `bucket` token/concurrency limiter with
`bucket/memory` and shared `bucket/postgres` backends, adapted to the
middleware by `ratelimit.FromBucket` — see
[ADR-0025](docs/adr/0025-bucket-distributed-limiter.md); `bucket/postgres`
needs its schema v1 migration applied before deploying), **v0.13.0**
(`ErrorKindContextLength` for context-window overflow, plus toolloop
`OutcomeContextExceeded` — see
[ADR-0026](docs/adr/0026-context-length-error-kind.md); pre-v1 API cleanup:
the `vllm` package is renamed `openaicompat` (with `vllm` kept as a
permanent alias), `*auth.Credentials` on both Vertex entry points, and one
`google.Option` for chat and embeddings — see
[ADR-0027](docs/adr/0027-pre-v1-api-cleanup.md); Gemini chat on Vertex AI
— see [ADR-0028](docs/adr/0028-gemini-chat-on-vertex.md); on Vertex,
`WithCredentials` authenticates an injected `WithHTTPClient` — see
[ADR-0029](docs/adr/0029-vertex-injected-client-auth.md)), **v0.14.0**
(toolloop compaction: one `Config.Compact` hook, run before each turn and
once on overflow, plus `OutcomeCompactionError` and the `KeepLast`/
`Summarize` policies in `llms/toolloop/compact` — see
[ADR-0030](docs/adr/0030-toolloop-compaction.md); per-attempt correlation
for observers: an optional `middleware.ContextObserver` gets each `Event`
with its context, and `AttemptFromContext` reports the retry attempt
number — see [ADR-0031](docs/adr/0031-attempt-context-observer.md)),
**v0.15.0**, the last breaking cleanup before v1 (the
[stability contract](#stability-contract-v1) and its enum-type rules — see
[ADR-0032](docs/adr/0032-enum-like-types-v1.md); limiter rejections are
neutral to the circuit, and `Permanent` or canceled ones aren't retried;
`llms.LimitError` and `bucket.LimitError` gain `Permanent` and a wrapped
`Cause`, so comparing their values with `==` can panic (match with
`errors.As`) — see [ADR-0033](docs/adr/0033-limit-error-classification.md);
`NewInMemoryLimiter` returns an error, limits are validated, and usage is
charged from the normalized fields — see
[ADR-0034](docs/adr/0034-limiter-config-and-charging.md); `openai.New` is
the chat constructor and `NewEmbeddings` the embeddings one, and
`anthropicvertex` takes `WithVertex`/`WithBaseURL` — see
[ADR-0035](docs/adr/0035-provider-naming.md); `RecommendedConfig.Retry` is
a pointer and nil selects the jittered default — see
[ADR-0036](docs/adr/0036-recommended-retry-pointer.md); contract
corrections: comparability is promised only for `ModelRef` and `Usage`,
and Google tool-call integers beyond 2^53 round in the genai SDK —
[#129](https://github.com/SnapdragonPartners/maestro-llms/pull/129),
divergence G5), **v1.0.0**, the first stable line: the
[stability contract](#stability-contract-v1) takes effect, with no API
change from v0.15.0 and two behavioral fixes. `google.New` and
`NewEmbeddings` no longer read `GOOGLE_GEMINI_BASE_URL`,
`GOOGLE_VERTEX_BASE_URL` or `genai.SetDefaultBaseURLs`; pass `WithBaseURL`
to redirect Google traffic
([#132](https://github.com/SnapdragonPartners/maestro-llms/issues/132),
divergence G6). On Vertex AI, `ListModels` and `LatestInFamily` fail fast
with a `config` error instead of a 404 or the Model Garden catalog — see
[ADR-0037](docs/adr/0037-no-model-listing-on-vertex.md). Then
**v1.1.0** (compaction fixes for chat transcripts and stored history:
`KeepLast` and `Summarize` keep the in-flight prompt, so a chat app's new
question survives compaction — see
[ADR-0038](docs/adr/0038-compact-pins-in-flight-prompt.md); the summary
message is exported as `compact.SummaryMessage` / `SummaryText`, so an app
can store a summary and put it back to keep it rolling, its format is fixed
for v1, and `Summarize` rolls a leading summary in place — see
[ADR-0039](docs/adr/0039-compact-summary-message-format.md); openai-go
v3.90 and genai v1.77), **v1.2.0** (image and document content: user
messages take `ContentImage` / `ContentDocument` parts with inline bytes,
mapped per provider and rejected before the call where a provider can't
take them, and `DefaultEstimator` counts them; code that switches on
`ContentPartType` (audit, content classification) now sees `image` and
`document` parts and needs its `default` case (ADR-0032) — see
[ADR-0040](docs/adr/0040-image-and-document-parts.md); a tool result can
return text, image and document parts in the new `ToolResult.Parts`, so a
tool can hand the model a PDF or a screenshot as its answer (Ollama and
`openaicompat` reject media there before the call; Gemini needs a Gemini 3
model, and on Vertex an older model ignores the media without an error) — see
[ADR-0041](docs/adr/0041-tool-result-parts.md); `llms.ToolResult` and
`toolloop.ToolResult` are no longer comparable with `==`,
`toolloop.Outcome.TerminalResult` moved position (unkeyed literals only),
and `ToolResult.Content` is empty for a result that uses `Parts`),
**v1.3.0** (hard per-run budgets: `ratelimit.All` composes a budget limiter
with your rate limiter in the one `RecommendedConfig.Limiter` slot,
all-or-nothing, and a reservation can implement the optional
`ratelimit.Rollbacker` to tell "never sent" from "sent and failed" — see
[ADR-0042](docs/adr/0042-limiter-composition-and-rollback.md); a
reservation request now carries `ReservationRequest.BoundUnits`, an upper
bound on usage beside the estimate, nil when no bound was established:
`DefaultEstimator` bounds text requests without `ProviderParams` on
Anthropic, OpenAI and Gemini (and requests with tools on Anthropic) when
`MaxTokens` is set, an estimator that embeds it inherits the bound, and an app
supplies its own through `middleware.InputBounder` — see
[ADR-0043](docs/adr/0043-input-bound.md); on Anthropic (including Vertex),
OpenAI and Gemini (API and Vertex), `MaxTokens` caps billable output with
reasoning included, verified by live tests — see
[ADR-0044](docs/adr/0044-maxtokens-caps-billable-output.md); existing
limiters ignore the new field), **v1.4.0** (image and document inputs for
embeddings: `EmbeddingInput.Parts` takes text, image and document parts,
exclusive with `Text`, one vector per input; Gemini API and Vertex
`:embedContent` models (such as `gemini-embedding-2`, served on Vertex
`global`) take the parts 1:1, while Vertex predict models (such as
`text-embedding-005`) and OpenAI join text parts and reject media before the
call; Vertex models on the `:embedContent` route take one input per call, so
a multi-input request is a `bad_request`; the new `ValidationEmbeddings`
middleware runs first in `RecommendedEmbeddings`; `MaxInputBytes` measures
the text as sent; `DefaultEstimator` counts the parts; and Vertex embeddings
now report usage, which a limiter commits — see
[ADR-0045](docs/adr/0045-embedding-media-inputs.md); code that reads
`EmbeddingInput.Text` must also read `Parts`, `EmbeddingInput` is no longer
comparable with `==`, and unkeyed `middleware.ValidationError` literals no
longer compile), **v1.5.0** (bucket limit changes in your own
transaction: `postgres.Limiter` gains `EnsureTx`, `LockLimits` and an
unlocked `Limits` read, so an admin page can lock a bucket's limits, compare
them with the values its form was drawn from, write the change with
`EnsureTx(..., overwrite=true)` and record its own audit event in one
transaction; they take a driver-neutral `postgres.Tx` (`postgres.SQLTx` for
a `*sql.Tx`, a two-method pgx adapter in the GoDoc); while that transaction
holds the row lock the bucket's `Acquire` and `Adjust` wait, so commit
quickly — see [ADR-0046](docs/adr/0046-bucket-caller-transactions.md); no
schema change and no migration; nothing changes for existing callers),
**v1.6.0** (toolloop toolboxes: set `Config.Toolboxes` and the model starts
with a small core set of tools and loads named toolboxes with the loop's
`get_toolbox` tool; `Config.Tools` still declares every tool once, toolboxes
refer to tools by name and may share them, and past the cap (`MaxTools`,
default 20) loading a toolbox puts away the least recently used other one;
store `Outcome.LoadedToolboxes` and pass it back as `Toolboxes.Loaded`,
dropping names of toolboxes you have since removed, which `Run` rejects; a
call to a declared tool the turn did not offer is still executed and flagged
`ToolCallEvent.Unadvertised`, so executors check their own arguments and
access — see [ADR-0047](docs/adr/0047-toolloop-toolboxes.md); `Config`,
`Outcome` and `ToolCallEvent` each gain a field, so unkeyed literals of them
no longer compile (use keyed literals; `Outcome`'s fields after `Messages`
moved), and nothing changes when `Toolboxes` is nil), **v1.7.0**
(provider-neutral chat constructor: `providers.New(id, providers.Options{...})`
in the new `llms/providers` package builds the chat client for any
`llms.ProviderID` from `Model`, `APIKey`, `BaseURL`, `HTTPClient` and, for
anthropic and google, `Vertex` (credentials, project, location), so
configuration can pick the provider without your own switch; only non-zero
fields are passed on, an option the provider can't use is a config error
matching `providers.ErrUnsupportedOption` and an unknown ID one matching
`providers.ErrUnknownProvider`; on Vertex, `BaseURL` is the Private Service
Connect root without `/v1`; importing `llms/providers` links every provider
SDK — see [ADR-0048](docs/adr/0048-provider-neutral-constructor.md); purely
additive, nothing changes for existing callers), **v1.8.0**
(**database migration required for `bucket/postgres` users**: apply
`000002_detached_leases.up.sql` from `postgres.Migrations()` before deploying, or
`postgres.New` fails with `*postgres.SchemaError` (required v2, found v1);
users without `bucket/postgres` have nothing to do. Leases held through
another process: a process without database access holds `bucket/postgres`
leases through a service that has it. The service exposes
`TryAcquireDetached` (one admission attempt) and `RenewLease`,
`AdjustLease` and `ReleaseLease` by key and lease ID, which any instance can
serve because the lease row records its own TTL, hard cap and charge; the
holder uses `bucket/remote`, a `bucket.Limiter` over the app's own
`remote.Backend` that waits and renews on its side and fails closed; a
detached adjustment applies only while the lease is live; an acquire whose
outcome is unknown (a lost COMMIT acknowledgement or remote response) is
never reported as a refusal, which in-process `Acquire` now shares — see
[ADR-0052](docs/adr/0052-bucket-detached-leases.md); otherwise additive),
and **v1.8.1** (a `bucket/postgres` `Acquire` no longer fails on one attempt
that hits `OpTimeout` before its COMMIT, when the timeout comes back in a
form the package recognizes (lib/pq's SQLSTATE `57014` still ends the wait):
nothing was admitted, so it backs off and tries again, and three such
attempts in a row end the wait with the last error; so a database that
always times out, or a long-held bucket row lock, can now take about three
`OpTimeout`s plus backoff to fail, not one, unless `MaxWait` or the
caller's context ends the wait sooner; a
COMMIT is no longer sent once the attempt's context has ended, and one that
is sent and fails is still an unknown outcome, never retried — see
[ADR-0054](docs/adr/0054-bucket-transient-attempt-timeouts.md); dependency
bumps: `cloud.google.com/go/auth` v0.24.8, `openai-go` v3.111.0 and `genai`
v1.83.0; indirect `golang.org/x/net` v0.65.0 clears GO-2026-7051 and
GO-2026-7052 in that module, but the standard library has both and
GO-2026-7049, and upgrading this module does not fix those: build your app
with Go 1.26.12, or 1.27.5 on the 1.27 line, because this module's `toolchain`
line covers only its own builds; no API or schema change).

The separate `mcp` module has its own v0 line, tagged `mcp/vX.Y.Z` and outside
the stability contract: **mcp/v0.1.0** (`mcpclient` runs an MCP server's
tools in the tool loop as `toolloop.Tool` values over stdio or Streamable
HTTP, with names checked never rewritten, local `$ref`s inlined and a
fail-closed listing — see [ADR-0049](docs/adr/0049-mcp-module-and-client.md);
`mcpserver` serves `toolloop.Tool` values to MCP clients such as ChatGPT over
stateless Streamable HTTP or stdio, optionally as an OAuth resource server
with package-enforced audience, expiry and scope checks and RFC 9728
metadata, and the authorization server left to the app — see
[ADR-0050](docs/adr/0050-mcp-server.md); built on go-sdk v1.8.0 and
requires the root module at v1.7.0; nothing changes for root-module users).
**mcp/v0.2.0** (`mcpserver` gains `Options.AllowedHosts`, and with `Auth`
set, its default Host check also accepts `Resource`'s host on a loopback
connection, for serving behind a reverse proxy — amending
[ADR-0050](docs/adr/0050-mcp-server.md); `mcpclient` gains `Options.Meta`
for a per-call `_meta`, and every `Execute` error is exactly one of
`ErrNotSent`, `ErrServerError` (`*CallError`) or `ErrOutcomeUnknown`, with
unknown reported whenever the client can't be sure — see
[ADR-0053](docs/adr/0053-mcpclient-meta-and-call-errors.md); `Execute`
error messages now name their class; `mcpserver` didn't yet pass a
received `_meta` to `Execute`; still go-sdk v1.8.0 and root v1.7.0).
**mcp/v0.3.0** (`mcpserver.MetaFromContext` gives a tool the `_meta` the
client sent with the call, without MCP's own keys, so what `mcpclient`'s
`Options.Meta` sends now reaches tools served by `mcpserver`; the two share
one reserved-key rule — see the
[ADR-0050](docs/adr/0050-mcp-server.md) amendment for #200; additive;
still go-sdk v1.8.0 and root v1.7.0).
**mcp/v0.4.0** (`mcpserver` bounds request bodies itself: `MaxBodyBytes`,
4 MiB by default (413 beyond it), and `BodyReadTimeout`, 10 seconds by
default for the body to arrive (a slower body now gets a 400), around
`Handler` and `MetadataHandler`, given a `ResponseWriter` that supports
deadlines (middleware must provide `Unwrap`) — see the
[ADR-0050](docs/adr/0050-mcp-server.md) amendment for #215;
`mcpserver.BoundedVerifier` wraps an app's token lookup in limits on what
made-up bearer tokens can cost (token size, lookup time, shared lookups, a
rate and concurrency limit that tokens accepted before skip, a one-minute
cache of rejected tokens), by default without caching accepted tokens, so a revocation takes effect
on the next lookup (a request that joins one already in flight shares its
answer) — see
[ADR-0055](docs/adr/0055-mcpserver-bounded-verifier.md); built on go-sdk
v1.9.1, where `mcpclient` turns off the SDK's own resends so `Execute`
never makes it send a `tools/call` twice, a result asking for more input is
a `*CallError` with `Malformed` unless it has `isError`, the client no longer advertises roots,
redirects to another origin aren't followed by default (an `http.Client`
with its own `CheckRedirect` decides), most failed HTTP requests no
longer end a 2026-07-28 session (see the
[ADR-0053](docs/adr/0053-mcpclient-meta-and-call-errors.md) amendment), and
numbers in `structuredContent` arrive exactly, as
[ADR-0049 §4.7](docs/adr/0049-mcp-module-and-client.md) records; still root
v1.7.0).

The separate `otel` module has its own v0 line, tagged `otel/vX.Y.Z` and
outside the stability contract: **otel/v0.1.0** (`llmotel` exports chat,
embedding, tool and tool-loop calls as OpenTelemetry GenAI spans, and chat
and embedding calls as duration and token-usage metrics, under semantic conventions v1.41.0, with per-attempt and span-only
logical-call decorators so metrics come from one layer, and no prompt,
completion, tool content or error text exported — see
[ADR-0051](docs/adr/0051-otel-module.md); depends only on the OpenTelemetry
Go API v1.47.0 and requires the root module at v1.7.0; nothing changes for
root-module users).

MIT — see [`LICENSE`](LICENSE).
