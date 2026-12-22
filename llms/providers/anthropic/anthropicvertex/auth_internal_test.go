package anthropicvertex

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
		c, err := authClient(tc.hc, creds)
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
