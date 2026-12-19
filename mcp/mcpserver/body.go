package mcpserver

import (
	"errors"
	"io"
	"net/http"
	"os"
	"time"
)

// Defaults for Options.MaxBodyBytes and Options.BodyReadTimeout.
const (
	defaultMaxBodyBytes    = 4 << 20
	defaultBodyReadTimeout = 10 * time.Second
)

// errBodyTimeout replaces the network's deadline error, whose text names the
// connection's addresses and which the go-sdk echoes in its 400.
var errBodyTimeout = errors.New("request body did not arrive in time")

// bodyBounds limits a request body's size and how long it may take to
// arrive (ADR-0050, amended for #215). A negative value is no bound;
// newBodyBounds has replaced an Options zero with the default.
type bodyBounds struct {
	maxBytes int64
	timeout  time.Duration
}

func newBodyBounds(opts *Options) bodyBounds {
	b := bodyBounds{maxBytes: opts.MaxBodyBytes, timeout: opts.BodyReadTimeout}
	if b.maxBytes == 0 {
		b.maxBytes = defaultMaxBodyBytes
	}
	if b.timeout == 0 {
		b.timeout = defaultBodyReadTimeout
	}
	return b
}

// wrap puts the bounds in front of next. It must be outermost: net/http
// reads what is left of a body before it writes a response, so every answer
// given without reading the body, a 403 or 401 included, needs the deadline.
func (b bodyBounds) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body := r.Body
		if b.timeout > 0 {
			rc := http.NewResponseController(w)
			// An error means w has no deadlines (a test recorder): serve
			// without one.
			if err := rc.SetReadDeadline(time.Now().Add(b.timeout)); err == nil {
				body = &deadlineBody{ReadCloser: body, rc: rc, timeout: b.timeout}
			}
		}
		if b.maxBytes > 0 {
			body = http.MaxBytesReader(w, body, b.maxBytes)
		}
		r2 := *r // the caller's request keeps its own Body
		r2.Body = body
		next.ServeHTTP(w, &r2)
	})
}

// deadlineBody manages the read deadline set when its request started. The
// first Read restarts it, so time spent verifying the token doesn't count
// against the client (who, with Expect: 100-continue, sends nothing until
// then). The end of the body clears it, so it can't reach a tool call that
// runs longer; net/http's own ResponseWriters already behave that way, but
// http.ResponseController doesn't promise it. A body never read keeps the
// first deadline, and net/http sets its own before the connection's next
// request.
type deadlineBody struct {
	io.ReadCloser
	rc            *http.ResponseController
	timeout       time.Duration
	started, done bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	if !b.started {
		b.started = true
		_ = b.rc.SetReadDeadline(time.Now().Add(b.timeout))
	}
	n, err := b.ReadCloser.Read(p)
	switch {
	case errors.Is(err, io.EOF):
		if !b.done {
			b.done = true
			_ = b.rc.SetReadDeadline(time.Time{})
		}
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = errBodyTimeout
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF must reach the caller unwrapped
}
