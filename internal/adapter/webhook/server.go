package webhook

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"roboluked/internal/core"
)

const maxWebhookBodyBytes = 1 << 20 // 1 MiB

var ErrWebhookTokenRequired = errors.New("webhook token must not be empty")

// EventEmitter is the narrow CoreAPI port needed by the Webhook adapter.
type EventEmitter interface {
	EmitEvent(ctx context.Context, eventName string, payload any) ([]string, error)
}

// Server exposes POST /events/{name} and GET /healthz to feed external events into Core.
type Server struct {
	addr    string
	token   string
	emitter EventEmitter
	httpSrv *http.Server
}

// NewServer constructs a Webhook HTTP server.
// A non-empty token is required; requests to /events/{name} must present it via
// "Authorization: Bearer <token>" or "X-Webhook-Token: <token>".
func NewServer(addr, token string, emitter EventEmitter) (*Server, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrWebhookTokenRequired
	}
	s := &Server{
		addr:    addr,
		token:   token,
		emitter: emitter,
	}
	s.httpSrv = &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

// Handler returns the HTTP handler for mounting or httptest usage.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("POST /events/{name}", s.handleEvent)
	return mux
}

// Listen binds the configured TCP address synchronously so startup can fail fast on port conflicts.
func (s *Server) Listen() (net.Listener, error) {
	return net.Listen("tcp", s.addr)
}

// Serve accepts connections on ln until Shutdown is called.
func (s *Server) Serve(ln net.Listener) error {
	err := s.httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ListenAndServe binds and serves HTTP traffic until Shutdown is called.
func (s *Server) ListenAndServe() error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleEvent(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "event name is required"})
		return
	}

	var payload any
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read body"})
			return
		}
		if len(body) > maxWebhookBodyBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
			return
		}
		if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
			if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON payload"})
				return
			}
		}
	}

	triggered, err := s.emitter.EmitEvent(r.Context(), name, payload)
	if err != nil {
		switch {
		case errors.Is(err, core.ErrReservedEventName):
			writeJSON(w, http.StatusForbidden, map[string]any{
				"status": "reserved_event_name",
				"event":  name,
				"error":  "system.* event names are reserved for internal engine events",
			})
		case errors.Is(err, core.ErrEndpointEventForbidden):
			writeJSON(w, http.StatusForbidden, map[string]any{
				"status": "forbidden_event_name",
				"event":  name,
				"error":  "core.* and adapter.* event names are restricted to internal Agent and authorized jobs/tools",
			})
		case errors.Is(err, core.ErrEventDebounced):
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"status": "debounced",
				"event":  name,
			})
		case errors.Is(err, core.ErrMaxEventDepthExceeded):
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"status": "max_depth_exceeded",
				"event":  name,
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": err.Error(),
			})
		}
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":         "accepted",
		"event":          name,
		"triggered_jobs": triggered,
	})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return false
	}
	var candidate string
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		candidate = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	} else if hdr := r.Header.Get("X-Webhook-Token"); hdr != "" {
		candidate = strings.TrimSpace(hdr)
	}
	if len(candidate) != len(s.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
