package anthropicvertex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/auth"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type fixedToken struct{}

func (fixedToken) Token(context.Context) (*auth.Token, error) { return &auth.Token{Value: "t"}, nil }

// The default client keeps the Google transport the SDK's client had under
// its authentication: Google's OpenTelemetry layer propagates the request's
// trace context. Tested on the client itself, because the Anthropic SDK's
// own telemetry would propagate it through New's client either way (Codex
// round 2). An injected client's transport is used as given, as before.
func TestDefaultClientKeepsGoogleTransport(t *testing.T) {
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })

	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Traceparent") + "|" + r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)

	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true,
	}))
	creds := auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: fixedToken{}})

	for _, tc := range []struct {
		name      string
		hc        *http.Client
		wantTrace bool
	}{
		{"default client", nil, true},
		{"injected client", &http.Client{Transport: http.DefaultTransport}, false},
	} {
		c, err := authClient(tc.hc, creds, defaultUniverse)
		if err != nil {
			t.Fatalf("%s: authClient: %v", tc.name, err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, http.NoBody)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		g, _ := got.Load().(string)
		if !strings.HasSuffix(g, "|Bearer t") {
			t.Fatalf("%s: Authorization missing: %q", tc.name, g)
		}
		if has := strings.Contains(g, "0af7651916cd43dd8448eb211c80319c"); has != tc.wantTrace {
			t.Fatalf("%s: traceparent %q, want propagated=%v", tc.name, g, tc.wantTrace)
		}
	}
}

// Redirect origins compare scheme, host name and effective port, so a
// same-origin redirect written another way is allowed (Codex round 3), and
// anything not certainly the same host is refused (Codex round 4: Unicode
// case folding, trailing dots, alternative IP spellings; round 5: IPv6
// zones, which name case-sensitive interfaces).
func TestSameOriginURL(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		same     bool
	}{
		{"https://proxy.example/a", "https://proxy.example/b", true},
		{"https://proxy.example:443/a", "https://proxy.example/b", true},
		{"https://PROXY.example/a", "https://proxy.example/b", true},
		{"https://proxy.example./a", "https://proxy.example/b", false},
		{"https://api.example/a", "https://ap\u0130.example/b", false},
		{"https://\u00c4pi.example/a", "https://\u00e4pi.example/b", false},
		{"https://\u00e4pi.example/a", "https://\u00e4pi.example/b", true},
		{"https://127.0.0.1/a", "https://127.1/b", false},
		{"https://proxy.example:0443/a", "https://proxy.example/b", false},
		{"https://[::A]/a", "https://[::a]/b", true},
		{"https://[fe80::1%25lan]/a", "https://[fe80::1%25lan]/b", true},
		{"https://[fe80::1%25lan]/a", "https://[fe80::1%25LAN]/b", false},
		{"https://[FE80::1%25lan]/a", "https://[fe80::1%25lan]/b", false},
		{"https://[fe80::1%25lan]/a", "https://[fe80::1]/b", false},
		{"http://proxy.example:80/a", "http://proxy.example/b", true},
		{"HTTPS://proxy.example/a", "https://proxy.example/b", true},
		{"https://[::1]:443/a", "https://[::1]/b", true},
		{"https://proxy.example/a", "http://proxy.example/b", false},
		{"https://proxy.example/a", "https://other.example/b", false},
		{"https://proxy.example/a", "https://proxy.example:8443/b", false},
		{"http://proxy.example/a", "http://proxy.example:443/b", false},
		{"https://proxy.example/a", "https://proxy.example.evil/b", false},
	} {
		from, err := url.Parse(tc.from)
		if err != nil {
			t.Fatal(err)
		}
		to, err := url.Parse(tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameOriginURL(from, to); got != tc.same {
			t.Errorf("%s -> %s: same = %v, want %v", tc.from, tc.to, got, tc.same)
		}
		// Through the redirect policy: a same-origin redirect reaches the
		// caller's policy, a cross-origin one is refused before it.
		var called bool
		policy := sameOrigin(func(*http.Request, []*http.Request) error { called = true; return nil })
		err = policy(&http.Request{URL: to}, []*http.Request{{URL: from}})
		if tc.same && (err != nil || !called) {
			t.Errorf("%s -> %s: policy err %v, caller's policy called %v", tc.from, tc.to, err, called)
		}
		if !tc.same && (!errors.Is(err, errCrossOriginRedirect) || called) {
			t.Errorf("%s -> %s: policy err %v, caller's policy called %v; want the refusal first", tc.from, tc.to, err, called)
		}
	}
}

// authClient checks credentials against the universe it is given, New's
// single reading, not a fresh one: a change to GOOGLE_CLOUD_UNIVERSE_DOMAIN
// after New can't make the transport accept another universe's credentials
// on an endpoint New approved for googleapis.com (Codex round 5).
func TestAuthClientUsesGivenUniverse(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "other.test")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	creds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider:          fixedToken{},
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) { return "other.test", nil }),
	})
	c, err := authClient(nil, creds, defaultUniverse)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	if resp, err := c.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("credentials from other.test were accepted for googleapis.com")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("server received %d requests, want none", n)
	}
}
