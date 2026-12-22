package anthropicvertex_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloud.google.com/go/auth"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic/anthropicvertex"
)

const msgRespJSON = `{"id":"msg_1","type":"message","role":"assistant",` +
	`"model":"claude-x","content":[{"type":"text","text":"hi"}],` +
	`"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

// markerRT records that the caller's transport was the one actually used.
type markerRT struct {
	used *bool
	base http.RoundTripper
}

func (m markerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	*m.used = true
	return m.base.RoundTrip(r)
}

type staticToken struct{}

func (staticToken) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: "test-token"}, nil
}

func staticCreds() *auth.Credentials {
	return auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: staticToken{}})
}

// Covers the required properties in one round trip:
//  1. request path is rewritten to the Vertex rawPredict shape,
//  2. anthropic_version is injected,
//  3. the final base URL is the caller's PSC endpoint,
//  4. the final transport is the caller's PSC transport,
//  5. WithCredentials authenticates the PSC client, which carries no auth
//     of its own, without mutating it (ADR-0029).
func TestVertexPSCPrecedenceAndMiddleware(t *testing.T) {
	var (
		gotPath string
		gotAuth string
		gotBody map[string]any
		used    bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, msgRespJSON)
	}))
	defer srv.Close()

	pscTransport := markerRT{used: &used, base: http.DefaultTransport}
	pscClient := &http.Client{Transport: pscTransport}

	c, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(staticCreds()),
		anthropicvertex.WithBaseURL(srv.URL), // applied AFTER the Vertex option
		anthropicvertex.WithHTTPClient(pscClient),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	resp, err := c.Complete(context.Background(), llms.ChatRequest{
		Messages: []llms.Message{llms.UserText("hi")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Text != "hi" {
		t.Fatalf("response not parsed through the base provider: %q", resp.Text)
	}

	// (1) Vertex path rewrite (middleware survived the client override).
	wantPath := "/v1/projects/proj-1/locations/us-central1/publishers/anthropic/models/claude-x:rawPredict"
	if gotPath != wantPath {
		t.Fatalf("path not rewritten to Vertex shape:\n got  %s\n want %s", gotPath, wantPath)
	}
	// (2) anthropic_version injected by the Vertex middleware.
	if _, ok := gotBody["anthropic_version"]; !ok {
		t.Fatalf("anthropic_version not injected: %v", gotBody)
	}
	// (3) base URL = caller's PSC endpoint (request reached srv at all; the
	// Vertex default would be https://us-central1-aiplatform.googleapis.com).
	// (4) caller's PSC client/transport was used, not Vertex's self-built one.
	if !used {
		t.Fatal("caller's PSC HTTP client/transport was not used (Vertex's won)")
	}
	// (5) WithCredentials signs requests sent through the PSC client.
	if gotAuth != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want the WithCredentials token on the PSC client", gotAuth)
	}
	if rt, ok := pscClient.Transport.(markerRT); !ok || rt != pscTransport {
		t.Fatal("the caller's PSC client was mutated")
	}
}

func TestNewConfigValidation(t *testing.T) {
	base := []anthropicvertex.Option{
		anthropicvertex.WithVertex("p", "us-central1"),
		anthropicvertex.WithModel("m"),
		anthropicvertex.WithCredentials(staticCreds()),
	}
	drop := func(i int) []anthropicvertex.Option {
		out := make([]anthropicvertex.Option, 0, len(base)-1)
		out = append(out, base[:i]...)
		return append(out, base[i+1:]...)
	}
	for i, name := range []string{"vertex", "model", "credentials"} {
		_, err := anthropicvertex.New(drop(i)...)
		var pe *llms.ProviderError
		if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindConfig {
			t.Fatalf("missing %s: want a config *ProviderError, got %v", name, err)
		}
	}
	// WithVertex needs both halves, as google.WithVertex does (ADR-0035).
	for name, v := range map[string]anthropicvertex.Option{
		"empty project":  anthropicvertex.WithVertex("", "us-central1"),
		"empty location": anthropicvertex.WithVertex("p", ""),
	} {
		_, err := anthropicvertex.New(v, anthropicvertex.WithModel("m"), anthropicvertex.WithCredentials(staticCreds()))
		var pe *llms.ProviderError
		if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindConfig {
			t.Fatalf("%s: want a config *ProviderError, got %v", name, err)
		}
	}

	// Non-nil Credentials with a nil TokenProvider must be rejected: they
	// cannot mint tokens, and must never fall back to ambient ADC.
	_, err := anthropicvertex.New(
		anthropicvertex.WithVertex("p", "us-central1"),
		anthropicvertex.WithModel("m"),
		anthropicvertex.WithCredentials(&auth.Credentials{}),
	)
	var pe *llms.ProviderError
	if !errors.As(err, &pe) || pe.Kind != llms.ErrorKindConfig {
		t.Fatalf("empty credentials (nil TokenProvider): want a config *ProviderError, got %v", err)
	}
}

// The app-supplied *auth.Credentials must be what signs requests (ADR-0027):
// with no PSC client, the package's own client sends the caller's token, and
// the caller's credentials are not mutated (ADR-0029, #214).
func TestAuthCredentialsSignRequests(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, msgRespJSON)
	}))
	defer srv.Close()

	creds := staticCreds()
	c, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(creds),
		anthropicvertex.WithBaseURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Complete(context.Background(), llms.ChatRequest{
		Messages: []llms.Message{llms.UserText("hi")},
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if gotAuth != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want the caller's token", gotAuth)
	}
	if _, ok := creds.TokenProvider.(staticToken); !ok {
		t.Fatalf("the caller's credentials were mutated: TokenProvider is now %T", creds.TokenProvider)
	}
}

// An app may configure http.DefaultClient as its PSC client and inject it.
// The SDK treats that pointer as "no client" and would substitute its own,
// so the adapter passes a copy: the app's transport must still be used, and
// authenticated (ADR-0029). The credentials are not mutated either.
func TestInjectedDefaultClientHonored(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, msgRespJSON)
	}))
	defer srv.Close()

	var used bool
	orig := http.DefaultClient.Transport
	http.DefaultClient.Transport = markerRT{used: &used, base: http.DefaultTransport}
	defer func() { http.DefaultClient.Transport = orig }()

	creds := staticCreds()
	c, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "us-central1"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(creds),
		anthropicvertex.WithBaseURL(srv.URL),
		anthropicvertex.WithHTTPClient(http.DefaultClient),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Complete(context.Background(), llms.ChatRequest{
		Messages: []llms.Message{llms.UserText("hi")},
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !used {
		t.Fatal("the injected http.DefaultClient's transport was not used")
	}
	if gotAuth != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want the WithCredentials token", gotAuth)
	}
	if _, ok := http.DefaultClient.Transport.(markerRT); !ok {
		t.Fatal("http.DefaultClient was mutated")
	}
	if _, ok := creds.TokenProvider.(staticToken); !ok {
		t.Fatalf("the caller's credentials were mutated: TokenProvider is now %T", creds.TokenProvider)
	}
}

// ADR-0037: on Vertex, ListModels (and the LatestInFamily one-shot) fail
// fast with a config error and send no request.
func TestListModelsFailsFastOnVertex(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c, err := anthropicvertex.New(
		anthropicvertex.WithVertex("proj-1", "global"),
		anthropicvertex.WithModel("claude-x"),
		anthropicvertex.WithCredentials(staticCreds()),
		anthropicvertex.WithBaseURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var lister llms.ModelLister = c
	_, listErr := lister.ListModels(context.Background())
	_, _, latestErr := c.LatestInFamily(context.Background(), "claude-x")
	for name, err := range map[string]error{"ListModels": listErr, "LatestInFamily": latestErr} {
		var pe *llms.ProviderError
		if !errors.As(err, &pe) {
			t.Fatalf("%s: want *llms.ProviderError, got %T: %v", name, err, err)
		}
		if pe.Kind != llms.ErrorKindConfig || pe.Provider != llms.ProviderAnthropic || pe.Model != "claude-x" {
			t.Errorf("%s: got %+v, want kind config, provider anthropic, model claude-x", name, pe)
		}
		if pe.Message != "model listing is not supported on Vertex AI" {
			t.Errorf("%s: message %q", name, pe.Message)
		}
	}
	if hits != 0 {
		t.Fatalf("server received %d requests, want none", hits)
	}
}
