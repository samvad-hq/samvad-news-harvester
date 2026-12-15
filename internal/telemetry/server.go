package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	readyCheckTimeout = 2 * time.Second
	readHeaderTimeout = 5 * time.Second
	writeTimeout      = 5 * time.Second
	idleTimeout       = 30 * time.Second
)

// ReadyChecker verifies that required runtime dependencies (such as the state
// store) can serve requests.
type ReadyChecker interface {
	Ready(ctx context.Context) error
}

// Server serves /healthz, /readyz, and /metrics over HTTP.
type Server struct {
	addr    string
	ready   ReadyChecker
	metrics *Metrics
	log     *slog.Logger
	mux     *http.ServeMux
}

// NewServer builds an admin HTTP server bound to addr. When ready is nil,
// /readyz reports ready unconditionally.
func NewServer(addr string, ready ReadyChecker, metrics *Metrics, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}

	s := &Server{
		addr:    addr,
		ready:   ready,
		metrics: metrics,
		log:     log,
		mux:     http.NewServeMux(),
	}
	s.registerRoutes()

	return s
}

// Handler returns the configured HTTP handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	if _, err := w.Write([]byte(`{"status":"ok"}` + "\n")); err != nil {
		s.log.DebugContext(r.Context(), "write healthz response failed", "err", err)
	}
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.ready != nil {
		checkCtx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
		defer cancel()

		if err := s.ready.Ready(checkCtx); err != nil {
			// Log full internal cause while returning an opaque status body so
			// internal addresses or credentials never reach callers.
			s.log.WarnContext(r.Context(), "readiness check failed", "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			if _, werr := w.Write([]byte(`{"status":"unavailable"}` + "\n")); werr != nil {
				s.log.DebugContext(r.Context(), "write readyz response failed", "err", werr)
			}
			return
		}
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(`{"status":"ready"}` + "\n")); err != nil {
		s.log.DebugContext(r.Context(), "write readyz response failed", "err", err)
	}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	if err := s.metrics.WritePrometheus(w); err != nil {
		s.log.DebugContext(r.Context(), "write metrics response failed", "err", err)
	}
}

// Run binds the configured TCP address and serves until ctx cancels, then
// shuts down gracefully within shutdownTimeout.
func (s *Server) Run(ctx context.Context, shutdownTimeout time.Duration) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("telemetry: listen %s: %w", s.addr, err)
	}

	return s.Serve(ctx, ln, shutdownTimeout)
}

// Serve accepts connections on ln until ctx cancels, then shuts down within
// shutdownTimeout.
func (s *Server) Serve(ctx context.Context, ln net.Listener, shutdownTimeout time.Duration) error {
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})

	g.Go(func() error {
		<-gctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()

		return srv.Shutdown(sctx)
	})

	return g.Wait()
}
