package mcpserver

import (
	"context"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/service"
)

// EnsureServiceFunc overrides service.EnsureServiceMode for deterministic testing.
type EnsureServiceFunc func(cfg *config.Config, start bool) (service.ServiceStatus, error)

type serverOpts struct {
	ensureServiceFn EnsureServiceFunc
	httpClient      *http.Client
	streamableOpts  *mcp.StreamableHTTPOptions
}

// Option customizes NewServer.
type Option func(*serverOpts)

// WithEnsureServiceFunc injects a custom ensure_service backend (for testing).
func WithEnsureServiceFunc(fn EnsureServiceFunc) Option {
	return func(o *serverOpts) { o.ensureServiceFn = fn }
}

// WithHTTPClient injects the *http.Client used by refresh_index when talking to
// a running local sessiondex daemon.
func WithHTTPClient(c *http.Client) Option {
	return func(o *serverOpts) { o.httpClient = c }
}

// WithStreamableHTTPOptions customizes the StreamableHTTPHandler returned by HTTPHandler().
func WithStreamableHTTPOptions(opts *mcp.StreamableHTTPOptions) Option {
	return func(o *serverOpts) { o.streamableOpts = opts }
}

// Server wraps the official Go MCP SDK server configured with all sessiondex tools.
type Server struct {
	cfg       *config.Config
	mcpServer *mcp.Server
	opts      serverOpts
}

// NewServer creates a fully configured sessiondex MCP server.
// If cfg is nil, config.Load() is used (falling back to an empty Config on error).
func NewServer(cfg *config.Config, opts ...Option) *Server {
	if cfg == nil {
		loaded, err := config.Load()
		if err == nil {
			cfg = loaded
		} else {
			cfg = &config.Config{}
		}
	}
	var o serverOpts
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.httpClient == nil {
		o.httpClient = &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy: nil, // never route localhost daemon calls through HTTP_PROXY
			},
		}
	}

	mcpSrv := mcp.NewServer(
		&mcp.Implementation{
			Name:    "sessiondex",
			Version: model.Version,
		},
		&mcp.ServerOptions{
			Instructions: Instructions,
		},
	)

	// Receiving middleware transparently routes hidden legacy aliases
	// ("export_session", "get_session_messages") to "read_session" on tools/call
	// without advertising them in tools/list.
	mcpSrv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq != nil && callReq.Params != nil {
					if target, aliased := HiddenAliases[callReq.Params.Name]; aliased {
						callReq.Params.Name = target
					}
				}
			}
			return next(ctx, method, req)
		}
	})

	srv := &Server{
		cfg:       cfg,
		mcpServer: mcpSrv,
		opts:      o,
	}
	srv.registerTools()
	return srv
}

// MCPServer returns the underlying *mcp.Server (useful for in-memory testing).
func (s *Server) MCPServer() *mcp.Server {
	return s.mcpServer
}

// RunStdio runs the MCP server over stdin/stdout until ctx is canceled or EOF.
func (s *Server) RunStdio(ctx context.Context) error {
	return s.mcpServer.Run(ctx, &mcp.StdioTransport{})
}

// HTTPHandler returns a Streamable HTTP http.Handler ready to mount at `/mcp`.
func (s *Server) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return s.mcpServer
	}, s.opts.streamableOpts)
}

// RunStdio loads the default configuration and serves MCP over stdio.
func RunStdio(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return NewServer(cfg).RunStdio(ctx)
}
