package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/protocol"
)

// MaxWait caps one long-poll.
const MaxWait = 60 * time.Second

type ctxKey struct{}

// Server is the HTTP API. It has no route that approves, denies, edits or
// lists requests: approving exists only in the TUI.
type Server struct {
	engine *Engine
	cfg    *config.Config
	srv    *http.Server
}

// NewServer wires the routes.
func NewServer(e *Engine, cfg *config.Config) *Server {
	s := &Server{engine: e, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/requests", s.submit)
	mux.HandleFunc("GET /v1/requests/{id}", s.get)
	mux.HandleFunc("DELETE /v1/requests/{id}", s.cancel)
	mux.HandleFunc("GET /v1/tools", s.tools)
	s.srv = &http.Server{
		Handler:           s.allowlist(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      MaxWait + 15*time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          nil,
	}
	return s
}

// Serve serves on l until Shutdown.
func (s *Server) Serve(l net.Listener) error {
	err := s.srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting connections and waits for open ones.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

// allowlist admits only the configured tailnet IPs. Over the tailnet, a
// source address is bound to its node's WireGuard key.
func (s *Server) allowlist(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		host := ""
		if err == nil {
			host = s.cfg.HostFor(ap.Addr())
		}
		if host == "" {
			s.engine.reject(r.RemoteAddr)
			writeJSON(w, http.StatusForbidden, protocol.ErrorBody{Error: "this address is not on the broker's allowlist"})
			return
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, [2]string{ap.Addr().String(), host})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	who, ok := r.Context().Value(ctxKey{}).([2]string)
	if !ok {
		writeJSON(w, http.StatusForbidden, protocol.ErrorBody{Error: "unknown caller"})
		return
	}
	limit := int64(s.cfg.Requests.MaxBodyBytes)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge,
				protocol.ErrorBody{Error: fmt.Sprintf("the request is larger than %d bytes", limit)})
			return
		}
		writeJSON(w, http.StatusBadRequest, protocol.ErrorBody{Error: "reading the request: " + err.Error()})
		return
	}
	resp, status := s.engine.Submit(r.Context(), raw, who[0], who[1])
	writeJSON(w, status, resp)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	wait := time.Duration(0)
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, protocol.ErrorBody{Error: "wait must be a number of seconds"})
			return
		}
		wait = min(time.Duration(n)*time.Second, MaxWait)
	}
	resp, err := s.engine.Wait(r.Context(), r.PathValue("id"), wait)
	if err != nil {
		writeJSON(w, http.StatusNotFound, protocol.ErrorBody{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	resp, status := s.engine.Cancel(r.Context(), r.PathValue("id"))
	if status == http.StatusNotFound {
		writeJSON(w, status, protocol.ErrorBody{Error: ErrNotFound.Error()})
		return
	}
	writeJSON(w, status, resp)
}

func (s *Server) tools(w http.ResponseWriter, _ *http.Request) {
	m := s.engine.Manifest()
	switch {
	case m.Built != nil:
		writeJSON(w, http.StatusOK, m.Built.Manifest)
	case m.Err != "":
		writeJSON(w, http.StatusServiceUnavailable, protocol.ErrorBody{Error: "the tool manifest failed to build: " + m.Err})
	default:
		writeJSON(
			w,
			http.StatusServiceUnavailable,
			protocol.ErrorBody{Error: "the tool manifest is still being built; try again shortly"},
		)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) //nolint:errcheck // the client went away
}
