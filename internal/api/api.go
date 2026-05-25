// Package api exposes a small REST surface over HTTP for JetKVM control
// from agents and curl scripts. It runs as a goroutine inside the "app"
// subcomponent of jetkvm_app, listening on its own port (default :9080,
// separate from the WebRTC UI on :80).
//
// Most operations write directly to device files (the process runs as
// root and the HID/serial/configfs paths accept concurrent writers).
// The snapshot endpoint is the only thing that crosses subprocess
// boundaries: it signals the native subprocess via SIGUSR1 and waits
// for the resulting JPEG to land at /userdata/jetkvm/snapshots/latest.jpg.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/rs/zerolog"
)

const (
	// DefaultListenAddr is the bind address used when callers pass empty.
	DefaultListenAddr = ":9080"
)

// Config bundles everything the API server needs from its host package
// (currently package `kvm`) — version info that the api package can't
// pull directly without a circular import.
type Config struct {
	ListenAddr string
	Version    string // app version (e.g. "0.5.9-dev...")
}

// Server holds runtime state for the API HTTP listener.
type Server struct {
	cfg       Config
	logger    zerolog.Logger
	startedAt time.Time
}

// RunServer starts the API HTTP server and blocks until ctx is cancelled.
// Intended to be called as `go api.RunServer(ctx, cfg, logger)` from
// the "app" subcomponent.
func RunServer(ctx context.Context, cfg Config, logger zerolog.Logger) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = DefaultListenAddr
	}
	s := &Server{cfg: cfg, logger: logger, startedAt: time.Now()}
	if err := s.run(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error().Err(err).Msg("api server exited")
	}
}

func (s *Server) run(ctx context.Context) error {
	mux := http.NewServeMux()
	s.registerRoutes(mux)

	srv := &http.Server{
		Addr:              s.cfg.ListenAddr,
		Handler:           s.withLogging(mux),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	s.logger.Info().Str("addr", s.cfg.ListenAddr).Str("version", s.cfg.Version).Msg("api server listening")
	return srv.ListenAndServe()
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/health", s.handleGetHealth)
	mux.HandleFunc("GET /api/v1/version", s.handleGetVersion)
	mux.HandleFunc("GET /api/v1/state", s.handleGetState)

	mux.HandleFunc("POST /api/v1/snapshot", s.handlePostSnapshot)

	mux.HandleFunc("POST /api/v1/key", s.handlePostKey)
	mux.HandleFunc("POST /api/v1/key-sequence", s.handlePostKeySequence)
	mux.HandleFunc("POST /api/v1/text", s.handlePostText)

	mux.HandleFunc("GET /api/v1/power", s.handleGetPower)
	mux.HandleFunc("POST /api/v1/power", s.handlePostPower)

	mux.HandleFunc("GET /api/v1/images", s.handleGetImages)
	mux.HandleFunc("POST /api/v1/images", s.handlePostImages)
	mux.HandleFunc("DELETE /api/v1/images/{name}", s.handleDeleteImage)
	mux.HandleFunc("POST /api/v1/mount", s.handlePostMount)
	mux.HandleFunc("POST /api/v1/unmount", s.handlePostUnmount)
}

// withLogging is a tiny middleware that records method, path, status, and
// duration for every request. Status capture wraps ResponseWriter.
func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.logger.Info().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", rec.status).
			Dur("dur", time.Since(start)).
			Msg("api")
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// ---------- shared response helpers ---------------------------------------

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeNoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}
