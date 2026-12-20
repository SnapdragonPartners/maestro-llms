package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/toolloop"
)

// These tests pin what the go-sdk does on a 2026-07-28 session over HTTP,
// where each request stands alone (ADR-0053, amendment for go-sdk v1.9.1).

// onCall answers a tools/call instead of the server: it reports whether it
// wrote the response. n counts tools/call requests from 1.
type onCall func(w http.ResponseWriter, n int32, id json.RawMessage) bool

// statelessServer serves the server get returns, statelessly. intercept sees
// every tools/call first; calls counts them.
func statelessServer(t *testing.T, get func() *mcp.Server, intercept onCall) (ts *httptest.Server, calls *atomic.Int32) {
	t.Helper()
	calls = new(atomic.Int32)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return get() },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Method == "tools/call" && intercept(w, calls.Add(1), msg.ID) {
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts, calls
}

// newProtocol fails the test unless sess negotiated 2026-07-28, the protocol
// these tests are about.
func newProtocol(t *testing.T, sess *Session) {
	t.Helper()
	if v := sess.cs.InitializeResult().ProtocolVersion; v != "2026-07-28" {
		t.Fatalf("negotiated %s, want 2026-07-28", v)
	}
}

// TestFailedRequestKeepsSession: a call whose HTTP request or response fails
// is unknown, and only that call fails. One already waiting still gets its
// answer, and the session takes the next one.
func TestFailedRequestKeepsSession(t *testing.T) {
	reply := func(status int, body string) onCall {
		return func(w http.ResponseWriter, _ int32, _ json.RawMessage) bool {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return true
		}
	}
	for name, broken := range map[string]onCall{
		"500":                    reply(http.StatusInternalServerError, ""),
		"404":                    reply(http.StatusNotFound, ""),
		"JSON-RPC error in 400":  reply(http.StatusBadRequest, `{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"bad"}}`),
		"undecodable response":   reply(http.StatusOK, `{"jsonrpc":`),
		"dropped in the headers": func(http.ResponseWriter, int32, json.RawMessage) bool { panic(http.ErrAbortHandler) },
		"dropped in the body": func(w http.ResponseWriter, _ int32, _ json.RawMessage) bool {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, `{"jsonrpc":`)
			_ = http.NewResponseController(w).Flush() // or the client sees no headers either
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			waiting, release := make(chan struct{}), make(chan struct{})
			server := newServer(nil)
			ts, _ := statelessServer(t, func() *mcp.Server { return server }, func(w http.ResponseWriter, n int32, id json.RawMessage) bool {
				switch n {
				case 1: // waits for its answer while the second call fails
					close(waiting)
					<-release
				case 2:
					return broken(w, n, id)
				}
				return false
			})
			ctx := context.Background()
			sess, echo := httpEcho(ctx, t, ts)
			newProtocol(t, sess)
			call := llms.ToolCall{ID: "1", Name: "echo", Parameters: raw(`{"msg":"x"}`)}

			var first toolloop.ToolResult
			var firstErr error
			var wg sync.WaitGroup
			wg.Go(func() { first, firstErr = echo.Execute(ctx, call) })
			<-waiting
			_, err := echo.Execute(ctx, call)
			close(release)
			wg.Wait()

			wantClass(t, err, ErrOutcomeUnknown)
			if firstErr != nil || first.Content != "echo: x" {
				t.Errorf("the waiting call got %+v, %v", first, firstErr)
			}
			if res, err := echo.Execute(ctx, call); err != nil || res.Content != "echo: x" {
				t.Errorf("the next call got %+v, %v", res, err)
			}
		})
	}
}

// TestHeaderMismatchNotResent: a call is sent once, even when the server
// answers with the code on which the go-sdk lists the tools again and
// resends. The SDK would do so here: the tool's header annotations have
// changed since they were listed.
func TestHeaderMismatchNotResent(t *testing.T) {
	for name, wrongID := range map[string]bool{"this call's ID": false, "another ID": true} {
		t.Run(name, func(t *testing.T) {
			var ran, lists atomic.Int32
			server := func(schema string) *mcp.Server {
				s := mcp.NewServer(&mcp.Implementation{Name: "s", Version: "v0"}, nil)
				s.AddTool(&mcp.Tool{Name: "t", InputSchema: raw(schema)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					ran.Add(1)
					return textResult("ran"), nil
				})
				s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
					return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
						if method == "tools/list" {
							lists.Add(1)
						}
						return next(ctx, method, req)
					}
				})
				return s
			}
			var current atomic.Pointer[mcp.Server]
			current.Store(server(`{"type":"object","properties":{"region":{"type":"string"}}}`))
			ts, calls := statelessServer(t, current.Load, func(w http.ResponseWriter, n int32, id json.RawMessage) bool {
				if n > 1 {
					return false
				}
				current.Store(server(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`))
				if wrongID {
					id = raw("99999")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"header mismatch"}}`, id, mcp.CodeHeaderMismatch)
				return true
			})
			ctx := context.Background()
			sess, err := Connect(ctx, StreamableHTTP(ts.URL, ts.Client()), Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			newProtocol(t, sess)
			tools, err := sess.Tools(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = byName(t, tools, "t").Execute(ctx, llms.ToolCall{ID: "1", Name: "t", Parameters: raw(`{"region":"us"}`)})
			wantClass(t, err, ErrOutcomeUnknown)
			if calls.Load() != 1 || lists.Load() != 1 || ran.Load() != 0 {
				t.Errorf("%d calls, %d listings, ran %d times; want 1, 1 (from Tools) and 0", calls.Load(), lists.Load(), ran.Load())
			}
			var rpc *jsonrpc.Error
			if !errors.As(err, &rpc) || rpc.Code != mcp.CodeHeaderMismatch {
				t.Errorf("error %q doesn't wrap the server's error", err)
			}
		})
	}
}

// TestUnexpectedContentTypeEndsSession: not every bad response is kept to
// its call. The SDK treats one it can't read at all as a broken connection.
func TestUnexpectedContentTypeEndsSession(t *testing.T) {
	server := newServer(nil)
	ts, calls := statelessServer(t, func() *mcp.Server { return server }, func(w http.ResponseWriter, _ int32, _ json.RawMessage) bool {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "hello")
		return true
	})
	ctx := context.Background()
	sess, echo := httpEcho(ctx, t, ts)
	newProtocol(t, sess)
	call := llms.ToolCall{ID: "1", Name: "echo", Parameters: raw(`{"msg":"x"}`)}
	_, err := echo.Execute(ctx, call)
	wantClass(t, err, ErrOutcomeUnknown)
	_, err = echo.Execute(ctx, call)
	if got := class(t, err); errors.Is(got, ErrServerError) {
		t.Errorf("error %q is %v", err, got)
	}
	if calls.Load() != 1 {
		t.Errorf("%d calls reached the server, want 1", calls.Load())
	}
}

// TestRedirects: a redirect to another origin isn't followed, so a call and
// the app's credentials don't go there, unless the app's client decides
// redirects itself.
func TestRedirects(t *testing.T) {
	for name, follow := range map[string]bool{"default": false, "the app's CheckRedirect": true} {
		t.Run(name, func(t *testing.T) {
			target, reached := statelessServer(t, func() *mcp.Server { return newServer(nil) },
				func(http.ResponseWriter, int32, json.RawMessage) bool { return false })
			server := newServer(nil)
			ts, _ := statelessServer(t, func() *mcp.Server { return server }, func(w http.ResponseWriter, _ int32, _ json.RawMessage) bool {
				w.Header().Set("Location", target.URL)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return true
			})
			if follow {
				ts.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
			}
			ctx := context.Background()
			_, echo := httpEcho(ctx, t, ts)
			res, err := echo.Execute(ctx, llms.ToolCall{ID: "1", Name: "echo", Parameters: raw(`{"msg":"x"}`)})
			if follow {
				if err != nil || res.Content != "echo: x" {
					t.Fatalf("Execute = %+v, %v", res, err)
				}
				return
			}
			wantClass(t, err, ErrOutcomeUnknown)
			if reached.Load() != 0 {
				t.Error("the call reached the other origin")
			}
		})
	}
}

// TestStructuredContentExact: numbers in a structuredContent-only result
// reach the model as the server wrote them.
func TestStructuredContentExact(t *testing.T) {
	for _, want := range []string{`{"n":12345678901234567890}`, `{"n":0.10000000000000000001}`, `{"n":1e1000}`, `null`} {
		tool := rawCallTool(t, func(json.RawMessage) string { return `"result":{"content":[],"structuredContent":` + want + `}` })
		res, err := tool.Execute(context.Background(), llms.ToolCall{ID: "1", Name: "t"})
		if err != nil || res.Content != want {
			t.Errorf("structuredContent %s: got %q, %v", want, res.Content, err)
		}
	}
}

// TestReadFailureIsUnknown: an error that ends the connection reaches every
// waiting call inside the SDK's connection-closed error, never as the call's
// own answer, even if its cause is a JSON-RPC error.
func TestReadFailureIsUnknown(t *testing.T) {
	err := fmt.Errorf("%w: calling %q: %w", mcp.ErrConnectionClosed, "tools/call", &jsonrpc.Error{Code: -32602, Message: "m"})
	wantClass(t, classify("t", err), ErrOutcomeUnknown)

	tool := rawCallTool(t, func(json.RawMessage) string { return rawCloseConn })
	_, err = tool.Execute(context.Background(), llms.ToolCall{ID: "1", Name: "t"})
	wantClass(t, err, ErrOutcomeUnknown)
	if !errors.Is(err, mcp.ErrConnectionClosed) {
		t.Errorf("error %q: want the SDK's connection-closed error (the path under test)", err)
	}
}
