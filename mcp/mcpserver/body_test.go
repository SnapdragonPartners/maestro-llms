package mcpserver

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	mcpHeaders = "Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"
	authHeader = "Authorization: Bearer good\r\n"
)

// bodyServer serves the test tools behind the token "good".
func bodyServer(t *testing.T, opts Options) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	resource := "http://" + ts.Listener.Addr().String() + "/mcp"
	opts.Auth = &Auth{
		Verifier: func(_ context.Context, token string, _ *http.Request) (TokenInfo, error) {
			if token != "good" {
				return TokenInfo{}, ErrInvalidToken
			}
			return TokenInfo{Subject: "u", Audience: []string{resource}, Expiration: time.Now().Add(time.Hour)}, nil
		},
		Resource:             resource,
		AuthorizationServers: []string{"https://as.example.com"},
	}
	s, err := New(testTools(), opts)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.Handler())
	mux.Handle(s.MetadataPath(), s.MetadataHandler())
	ts.Config.Handler = mux
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// rawRequest writes head and body on a fresh connection, keeps it open, and
// returns the response. A server that waits for more body fails the test.
func rawRequest(t *testing.T, ts *httptest.Server, head, body string) (int, string) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err = io.WriteString(conn, head+"\r\n"+body); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestWithheldBody: a client that announces a body and never sends it gets
// an answer on every path, whether or not the handler reads the body.
func TestWithheldBody(t *testing.T) {
	ts := bodyServer(t, Options{BodyReadTimeout: 150 * time.Millisecond})
	const withheld = "Content-Length: 1000\r\n"
	for _, tt := range []struct {
		name, head, body string
		status           int
	}{
		{"wrong host", "POST /mcp HTTP/1.1\r\nHost: evil.example\r\n" + withheld, "", http.StatusForbidden},
		{"no token", "POST /mcp HTTP/1.1\r\nHost: localhost\r\n" + withheld, "", http.StatusUnauthorized},
		{"metadata", "POST /.well-known/oauth-protected-resource/mcp HTTP/1.1\r\nHost: localhost\r\n" + withheld, "", http.StatusMethodNotAllowed},
		{"wrong method", "PUT /mcp HTTP/1.1\r\nHost: localhost\r\n" + authHeader + withheld, "", http.StatusMethodNotAllowed},
		{"body read", "POST /mcp HTTP/1.1\r\nHost: localhost\r\n" + authHeader + mcpHeaders + withheld, "", http.StatusBadRequest},
		{"partial body", "POST /mcp HTTP/1.1\r\nHost: localhost\r\n" + authHeader + mcpHeaders + withheld, `{"json`, http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status, body := rawRequest(t, ts, tt.head, tt.body)
			if status != tt.status {
				t.Errorf("status %d (%s), want %d", status, body, tt.status)
			}
			if strings.Contains(body, "127.0.0.1") {
				t.Errorf("body names the connection's addresses: %s", body)
			}
			if tt.status == http.StatusBadRequest && !strings.Contains(body, errBodyTimeout.Error()) {
				t.Errorf("body %q, want the timeout named", body)
			}
		})
	}
}

// TestBodyDeadlineTiming drives the wrapper itself over a real connection: a
// handler that works before it reads the body (verifying a token) leaves the
// client its full time, and one that works after (a tool call) keeps its
// context. The go-sdk detaches a call's context from the request's, so a
// tool call alone wouldn't show the second.
func TestBodyDeadlineTiming(t *testing.T) {
	const timeout = 200 * time.Millisecond
	for _, tt := range []struct {
		name          string
		before, after time.Duration
		http2         bool
	}{
		{name: "slow before the body", before: 2 * timeout},
		{name: "slow after the body", after: 2 * timeout},
		{name: "slow after the body, HTTP/2", after: 2 * timeout, http2: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewUnstartedServer(bodyBounds{maxBytes: 100, timeout: timeout}.wrap(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(tt.before)
					if _, err := io.ReadAll(r.Body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					select {
					case <-r.Context().Done():
						http.Error(w, "context ended", http.StatusInternalServerError)
					case <-time.After(tt.after):
						_, _ = io.WriteString(w, "finished")
					}
				})))
			ts.EnableHTTP2 = tt.http2
			if tt.http2 {
				ts.StartTLS()
			} else {
				ts.Start()
			}
			defer ts.Close()
			for range 2 { // the second request reuses the connection
				// The body leaves after the headers, so the server can't
				// have buffered it with them.
				pr, pw := io.Pipe()
				go func() {
					time.Sleep(tt.before / 10)
					_, _ = io.WriteString(pw, "body")
					_ = pw.Close()
				}()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, pr)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if string(b) != "finished" || (resp.ProtoMajor == 2) != tt.http2 {
					t.Fatalf("%s %d %s, want finished", resp.Proto, resp.StatusCode, b)
				}
			}
		})
	}
}

// TestTrickledBody: the deadline is for the whole body, so a client that
// keeps sending a little at a time doesn't extend it.
func TestTrickledBody(t *testing.T) {
	const timeout = 200 * time.Millisecond
	ts := bodyServer(t, Options{BodyReadTimeout: timeout})
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err = io.WriteString(conn, "POST /mcp HTTP/1.1\r\nHost: localhost\r\n"+authHeader+mcpHeaders+"Content-Length: 1000\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	go func() {
		for { // until the test closes the connection
			if _, werr := io.WriteString(conn, " "); werr != nil {
				return
			}
			time.Sleep(timeout / 10)
		}
	}()
	_ = conn.SetReadDeadline(time.Now().Add(10 * timeout)) // the whole body would take 100
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response while the body trickles in: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), errBodyTimeout.Error()) {
		t.Errorf("%d %s, want 400 naming the timeout", resp.StatusCode, b)
	}
}

func TestMaxBodyBytes(t *testing.T) {
	// padded is initialize, padded with spaces to n bytes.
	padded := func(n int) string { return initializeBody + strings.Repeat(" ", n-len(initializeBody)) }
	for _, tt := range []struct {
		name   string
		max    int64
		size   int
		status int
	}{
		{"at the limit", 1000, 1000, http.StatusOK},
		{"over the limit", 1000, 1001, http.StatusRequestEntityTooLarge},
		{"at the default", 0, defaultMaxBodyBytes, http.StatusOK},
		{"over the default", 0, defaultMaxBodyBytes + 1, http.StatusRequestEntityTooLarge},
		{"no bound", -1, defaultMaxBodyBytes + 1, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(testTools(), Options{MaxBodyBytes: tt.max})
			if err != nil {
				t.Fatal(err)
			}
			// The recorder has no deadlines, so this also covers a
			// ResponseWriter the timeout can't apply to.
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(padded(tt.size)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Errorf("status %d (%s), want %d", rec.Code, rec.Body, tt.status)
			}
		})
	}
}

// deadlineRecorder is a ResponseWriter that records read deadlines.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	set []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(at time.Time) error {
	d.set = append(d.set, at)
	return nil
}

// TestBodyDeadlineSet: the deadline is set, and cleared once the body is
// read. A request without a body, and a negative BodyReadTimeout, leave the
// connection's deadline alone.
func TestBodyDeadlineSet(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    io.Reader
		timeout time.Duration
		want    bool
	}{
		{"no body", http.NoBody, 0, false},
		{"turned off", strings.NewReader(initializeBody), -1, false},
		{"default", strings.NewReader(initializeBody), 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(testTools(), Options{BodyReadTimeout: tt.timeout})
			if err != nil {
				t.Fatal(err)
			}
			rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", tt.body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			s.Handler().ServeHTTP(rec, req)
			switch {
			case !tt.want && len(rec.set) > 0:
				t.Errorf("deadlines %v, want none", rec.set)
			case tt.want && (len(rec.set) < 2 || rec.set[0].IsZero() || !rec.set[len(rec.set)-1].IsZero()):
				t.Errorf("deadlines %v, want one set and then cleared", rec.set)
			}
		})
	}
}
