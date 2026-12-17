// Package httpserver serves the HTTP side: health checks, the web pages, the
// OAuth endpoints and the MCP endpoint.
package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/nicklasos/telegram-mcp/config"
)

// OAuth serves the OAuth endpoints and guards the MCP endpoint (oauth.Server).
type OAuth interface {
	Routes(mux *http.ServeMux)
	Protect(h http.Handler) http.Handler
}

// MCPPath is where the MCP endpoint lives.
const MCPPath = "/mcp"

// New returns the HTTP handler. pages serves everything that is not health,
// OAuth or MCP. oauth and mcp may be nil (tests).
func New(conn *sql.DB, pages http.Handler, oauth OAuth, mcp http.Handler, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	if pages != nil {
		mux.Handle("/", pages)
	}
	if oauth != nil {
		oauth.Routes(mux)
		if mcp != nil {
			mux.Handle(MCPPath, oauth.Protect(mcp))
		}
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		status, code := "ok", http.StatusOK
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := conn.PingContext(ctx); err != nil {
			log.Error("health check: database", "error", err)
			status, code = "database unavailable", http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "version": config.AppVersion})
	})
	return mux
}

// Run serves h on addr until ctx is cancelled, then shuts down gracefully.
func Run(ctx context.Context, addr string, h http.Handler, log *slog.Logger) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
