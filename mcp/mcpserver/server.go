// Package mcpserver serves toolloop.Tool values to MCP clients such as
// ChatGPT (ADR-0050): over Streamable HTTP as an http.Handler, optionally
// behind OAuth, and over stdio.
//
// With Options.Auth the HTTP endpoint is an OAuth resource server: it checks
// bearer tokens through the application's TokenVerifier, enforces audience,
// expiry and scopes itself, and publishes protected resource metadata
// (RFC 9728). It issues no tokens and registers no clients; the
// authorization server is the application's or its identity provider's.
//
// The module is v0 and outside the root module's v1 stability contract; no
// go-sdk type appears in its API.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/toolloop"
	"github.com/SnapdragonPartners/maestro-llms/mcp/internal/convert"
)

// defaultName is the server's name in initialize when Options.Name is empty.
const defaultName = "maestro-llms-mcp"

const modulePath = "github.com/SnapdragonPartners/maestro-llms/mcp"

// Options configure a server. The zero value serves the tools over HTTP
// without auth.
type Options struct {
	// Annotations holds behavior hints by tool name. A name that isn't one
	// of the tools is an error from New.
	Annotations map[string]Annotations
	// Auth protects the HTTP endpoint. Nil serves it without auth.
	Auth *Auth
	// OnError receives errors the client is not shown in full: an Execute
	// error, an invalid ToolResult, and a verifier's internal error. It may
	// be called concurrently. Optional.
	OnError func(ctx context.Context, err error)
	// Name and Version identify the server in initialize. An empty Name is
	// "maestro-llms-mcp"; an empty Version is this module's version.
	Name, Version string
	// Instructions is sent in the initialize result. Optional.
	Instructions string
	// AllowedHosts are the Host header values Handler answers to (DNS
	// rebinding protection): host names or IP addresses, matched without
	// the port and case-insensitively; anything else gets 403. Set it when
	// the server listens on loopback behind a reverse proxy that forwards
	// the public Host. Loopback hosts are not implied; list them too if
	// local clients connect directly. Empty keeps the default: with Auth, a
	// request arriving on a loopback address must name a loopback host or
	// Auth.Resource's host; without Auth, the MCP SDK's check (a loopback
	// host only). Neither default checks requests arriving on other
	// addresses. An entry with a port, scheme, path or wildcard is an error
	// from New.
	AllowedHosts []string
	// MaxBodyBytes bounds how much of a request body is read, for Handler
	// and MetadataHandler (which reads none itself); a longer body sent to
	// Handler gets 413. Zero is 4 MiB. Negative is no bound, for an app that
	// bounds bodies itself.
	MaxBodyBytes int64
	// BodyReadTimeout bounds how long a request body may take to arrive,
	// for Handler and MetadataHandler. It does not bound the tool call:
	// once the body has been read, the deadline is cleared. It replaces
	// http.Server.ReadTimeout for these requests; the app still sets
	// ReadHeaderTimeout itself. Middleware that wraps the ResponseWriter
	// needs an Unwrap method (see http.ResponseController), or no deadline
	// is set. Zero is 10 seconds. Negative sets no deadline and leaves the
	// server's own.
	BodyReadTimeout time.Duration
}

// Annotations are a tool's behavior hints for clients, which may use them
// to decide, for example, whether to ask the user before a call. Nil keeps
// MCP's default: false for ReadOnly and Idempotent, true for Destructive
// and OpenWorld.
type Annotations struct {
	ReadOnly    *bool
	Destructive *bool
	Idempotent  *bool
	OpenWorld   *bool
	Title       string
}

// InvalidToolError reports a tool New can't serve: its name breaks the
// portable rule or repeats another tool's, its Execute is nil, or its input
// schema is not an object schema the MCP SDK accepts.
type InvalidToolError struct {
	Err  error
	Tool string
}

func (e *InvalidToolError) Error() string {
	return fmt.Sprintf("mcpserver: tool %q: %v", e.Tool, e.Err)
}

func (e *InvalidToolError) Unwrap() error { return e.Err }

// Server serves a fixed set of tools. It is safe for concurrent use.
type Server struct {
	srv      *mcp.Server
	auth     *authConfig // nil without Auth
	hosts    *hostCheck  // nil: the go-sdk's loopback check
	onError  func(context.Context, error)
	metaPath string
	body     bodyBounds
}

// New checks every tool and builds a server. It returns an error joining one
// *InvalidToolError per bad tool (use errors.As), or an error for invalid
// Options. A valid tool has a name matching ^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$
// that no other tool has, a non-nil Execute, and an input schema that is
// empty (served as {"type":"object"}) or a JSON object with top-level type
// "object" that the MCP SDK registers without complaint.
func New(tools []toolloop.Tool, opts Options) (*Server, error) {
	s := &Server{onError: opts.OnError, body: newBodyBounds(&opts)}
	if opts.Auth != nil {
		ac, err := newAuthConfig(opts.Auth)
		if err != nil {
			return nil, err
		}
		s.auth = ac
		s.metaPath = ac.metadataPath
	}
	if err := s.setHosts(opts.AllowedHosts); err != nil {
		return nil, err
	}

	names := make(map[string]int, len(tools))
	for i := range tools {
		names[tools[i].Definition.Name]++
	}
	for name := range opts.Annotations {
		if names[name] == 0 {
			return nil, fmt.Errorf("mcpserver: Options.Annotations names %q, which is not one of the tools", name)
		}
	}

	version := opts.Version
	if version == "" {
		version = moduleVersion()
	}
	name := opts.Name
	if name == "" {
		name = defaultName
	}
	impl := &mcp.Implementation{Name: name, Version: version}
	s.srv = mcp.NewServer(impl, &mcp.ServerOptions{Instructions: opts.Instructions, Logger: discardLogger()})

	var errs []error
	for i := range tools {
		t := tools[i] // a copy: replacing or clearing the caller's element later changes nothing here
		mt, invalid := mcpTool(&t, names, opts.Annotations)
		if invalid == nil {
			if err := registers(impl, mt); err != nil {
				invalid = &InvalidToolError{Tool: t.Definition.Name, Err: err}
			}
		}
		if invalid != nil {
			errs = append(errs, invalid)
			continue
		}
		s.srv.AddTool(mt, s.handler(t.Definition.Name, t.Execute))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("mcpserver: %d of the tools can't be served: %w", len(errs), errors.Join(errs...))
	}
	return s, nil
}

// mcpTool checks t and builds its MCP definition.
func mcpTool(t *toolloop.Tool, names map[string]int, ann map[string]Annotations) (*mcp.Tool, *InvalidToolError) {
	name := t.Definition.Name
	invalid := func(err error) *InvalidToolError { return &InvalidToolError{Tool: name, Err: err} }
	if err := convert.CheckName(name); err != nil {
		return nil, invalid(err)
	}
	if n := names[name]; n > 1 {
		return nil, invalid(fmt.Errorf("name is shared by %d tools", n))
	}
	if t.Execute == nil {
		return nil, invalid(errors.New("nil Execute"))
	}
	schema, err := convert.ServerSchema(t.Definition.InputSchema)
	if err != nil {
		return nil, invalid(err)
	}
	mt := &mcp.Tool{Name: name, Description: t.Definition.Description, InputSchema: schema}
	if a, ok := ann[name]; ok {
		mt.Annotations = &mcp.ToolAnnotations{
			DestructiveHint: a.Destructive,
			OpenWorldHint:   a.OpenWorld,
			Title:           a.Title,
		}
		if a.ReadOnly != nil {
			mt.Annotations.ReadOnlyHint = *a.ReadOnly
		}
		if a.Idempotent != nil {
			mt.Annotations.IdempotentHint = *a.Idempotent
		}
	}
	return mt, nil
}

// registers reports whether the MCP SDK accepts mt, by adding it to a
// throwaway server. The SDK's AddTool panics on a schema it rejects (one
// that doesn't decode into a map, an invalid x-mcp-header annotation, and
// whatever a later release adds); this is the one place such a panic
// becomes an error, so New never panics on a tool (ADR-0050 §2).
func registers(impl *mcp.Implementation, mt *mcp.Tool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the MCP SDK rejects it: %v", r)
		}
	}()
	probe := mcp.NewServer(impl, &mcp.ServerOptions{Logger: discardLogger()})
	probe.AddTool(mt, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("probe")
	})
	return nil
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// handler runs execute for a tools/call request (ADR-0050 §3-§5). It holds
// the executor by value, so the caller's tools slice can be reused.
func (s *Server) handler(name string, execute func(context.Context, llms.ToolCall) (toolloop.ToolResult, error)) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := arguments(req.Params.Arguments)
		if err != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("tool %q: %v", name, err)}
		}
		if req.Extra != nil {
			if info, ok := infoFromSDK(req.Extra.TokenInfo); ok {
				ctx = context.WithValue(ctx, tokenInfoKey{}, info)
			}
		}
		ctx = withMeta(ctx, req.Params.Meta)
		res, err := execute(ctx, llms.ToolCall{Name: name, Parameters: args})
		if err != nil {
			return nil, s.failed(ctx, name, fmt.Errorf("mcpserver: tool %q: %w", name, err))
		}
		out, err := convert.ToMCP(&res)
		if err != nil {
			return nil, s.failed(ctx, name, fmt.Errorf("mcpserver: tool %q: %w", name, err))
		}
		return out, nil
	}
}

// arguments returns a call's arguments as a JSON object: {} when absent or
// null, an error when they are anything but an object.
func arguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case len(trimmed) == 0 || string(trimmed) == "null":
		return json.RawMessage("{}"), nil
	case !json.Valid(trimmed):
		return nil, errors.New("arguments are not valid JSON")
	case trimmed[0] != '{':
		return nil, errors.New("arguments must be a JSON object")
	}
	// Checked by shape only: decoding would turn numbers into float64 and
	// reject valid ones beyond its range (1e1000). Execute gets the bytes.
	return raw, nil
}

// failed reports err to OnError and returns the fixed-message JSON-RPC error
// the client sees: the error's text may name internal hosts or paths, and
// the client can't act on it (ADR-0050 §5).
func (s *Server) failed(ctx context.Context, name string, err error) error {
	s.report(ctx, err)
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("tool %q failed", name)}
}

func (s *Server) report(ctx context.Context, err error) {
	if s.onError != nil {
		s.onError(ctx, err)
	}
}

// Handler is the Streamable HTTP endpoint (stateless, JSON responses),
// behind the body bounds (Options.MaxBodyBytes, Options.BodyReadTimeout),
// the Host check (Options.AllowedHosts) and, when Options.Auth is set, the
// bearer-token checks. The app mounts it at the path of
// Auth.Resource.
func (s *Server) Handler() http.Handler {
	h := http.Handler(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s.srv },
		&mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			// This package's check replaces the SDK's, which can't be
			// given extra hosts.
			DisableLocalhostProtection: s.hosts != nil,
			// s.body applies the limit, or the app turned it off.
			MaxRequestBodyBytes: -1,
		},
	))
	if s.auth != nil {
		h = s.requireToken(h)
	}
	if s.hosts != nil {
		h = s.hosts.wrap(h) // before auth: a wrong Host never reaches the verifier
	}
	return s.body.wrap(h)
}

// ServeStdio serves over the process's stdin and stdout until ctx ends or
// the client closes the connection. Options.Auth does not apply: MCP has a
// stdio server take its credentials from its environment.
func (s *Server) ServeStdio(ctx context.Context) error {
	return s.serve(ctx, &mcp.StdioTransport{})
}

func (s *Server) serve(ctx context.Context, t mcp.Transport) error {
	if err := s.srv.Run(ctx, t); err != nil {
		return fmt.Errorf("mcpserver: %w", err)
	}
	return nil
}

// moduleVersion is this module's version from the build info.
func moduleVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if bi.Main.Path == modulePath && bi.Main.Version != "" {
			return bi.Main.Version
		}
		for _, d := range bi.Deps {
			if d.Path == modulePath {
				return d.Version
			}
		}
	}
	return "(devel)"
}
