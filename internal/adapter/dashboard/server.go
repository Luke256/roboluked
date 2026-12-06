package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"roboluked/internal/core"
)

const maxJSONBodyBytes = 1 << 20 // 1 MiB

// Server serves the roboluked admin dashboard JSON API and built web assets from staticDir.
type Server struct {
	addr      string
	staticDir string
	engine    *core.Engine
	httpSrv   *http.Server
}

// NewServer constructs a Dashboard HTTP server bound to addr, backed by engine,
// and serving compiled SPA files from staticDir when present.
func NewServer(addr, staticDir string, eng *core.Engine) (*Server, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = ":8081"
	}
	if eng == nil {
		return nil, errors.New("dashboard engine must not be nil")
	}
	s := &Server{
		addr:      addr,
		staticDir: strings.TrimSpace(staticDir),
		engine:    eng,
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

	// Observability & read APIs
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/traces", s.handleListTraces)
	mux.HandleFunc("GET /api/traces/{id}", s.handleGetTrace)
	mux.HandleFunc("GET /api/timeline", s.handleTimeline)
	mux.HandleFunc("GET /api/job-runs", s.handleListJobRuns)
	mux.HandleFunc("GET /api/attachments", s.handleListAttachments)

	// Jobs management
	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("POST /api/jobs/{id}/run", s.handleRunJob)
	mux.HandleFunc("POST /api/jobs/{id}/pause", s.handlePauseJob)
	mux.HandleFunc("POST /api/jobs/{id}/resume", s.handleResumeJob)
	mux.HandleFunc("POST /api/jobs/{id}/archive", s.handleArchiveJob)
	mux.HandleFunc("POST /api/jobs/{id}/rollback", s.handleRollbackJob)
	mux.HandleFunc("POST /api/jobs/{id}/discard-draft", s.handleDiscardJobDraft)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.handleDeleteJob)

	// Custom tools management
	mux.HandleFunc("GET /api/tools", s.handleListTools)
	mux.HandleFunc("GET /api/tools/{id}", s.handleGetTool)
	mux.HandleFunc("POST /api/tools/{id}/enable", s.handleEnableTool)
	mux.HandleFunc("POST /api/tools/{id}/disable", s.handleDisableTool)
	mux.HandleFunc("POST /api/tools/{id}/rollback", s.handleRollbackTool)
	mux.HandleFunc("POST /api/tools/{id}/discard-draft", s.handleDiscardToolDraft)
	mux.HandleFunc("DELETE /api/tools/{id}", s.handleDeleteTool)

	// Approvals
	mux.HandleFunc("GET /api/approvals", s.handleListApprovals)
	mux.HandleFunc("POST /api/approvals/{request_id}/approve", s.handleApprove)
	mux.HandleFunc("POST /api/approvals/{request_id}/reject", s.handleReject)

	// Memories
	mux.HandleFunc("GET /api/memories", s.handleListMemories)
	mux.HandleFunc("POST /api/memories", s.handleCreateMemory)
	mux.HandleFunc("PUT /api/memories/{id}", s.handleUpdateMemory)
	mux.HandleFunc("DELETE /api/memories/{id}", s.handleDeleteMemory)

	// Reminders
	mux.HandleFunc("GET /api/reminders", s.handleListReminders)
	mux.HandleFunc("POST /api/reminders", s.handleCreateReminder)
	mux.HandleFunc("POST /api/reminders/{id}/cancel", s.handleCancelReminder)

	// Static SPA assets from configured staticDir (e.g. ./web/dist or /app/web/dist)
	mux.HandleFunc("GET /", s.handleStatic)

	csrf := http.NewCrossOriginProtection()
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
	}))

	return csrf.Handler(mux)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "api endpoint not found")
		return
	}
	if s.staticDir == "" {
		s.serveMissingUI(w)
		return
	}
	indexPath := filepath.Join(s.staticDir, "index.html")
	if info, err := os.Stat(indexPath); err != nil || info.IsDir() {
		s.serveMissingUI(w)
		return
	}

	dirFS := os.DirFS(s.staticDir)
	cleanURL := path.Clean("/" + r.URL.Path)
	relPath := strings.TrimPrefix(cleanURL, "/")
	if relPath != "" && relPath != "index.html" {
		if info, err := fs.Stat(dirFS, relPath); err == nil && !info.IsDir() {
			if strings.HasPrefix(relPath, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			http.FileServer(http.FS(dirFS)).ServeHTTP(w, r)
			return
		}
	}

	data, err := os.ReadFile(indexPath)
	if err != nil {
		http.Error(w, "failed to read dashboard index.html", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveMissingUI(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html lang="ja"><head><meta charset="utf-8"><title>roboluked Dashboard API</title></head><body style="font-family:system-ui,sans-serif;max-width:640px;margin:48px auto;padding:0 16px;line-height:1.6;"><h1>roboluked Dashboard API は稼働中です</h1><p>静的 UI ビルド（<code>%s</code>）が見つかりません。</p><p>開発時は <code>cd web &amp;&amp; vp dev</code> を起動するか、本番配信用に <code>cd web &amp;&amp; vp build</code> を実行してください。</p><p>API ヘルスチェック: <a href="/healthz">/healthz</a> · <a href="/api/overview">/api/overview</a></p></body></html>`, s.staticDir)
}

// Listen binds the configured TCP address synchronously so port conflicts fail startup immediately.
func (s *Server) Listen() (net.Listener, error) {
	return net.Listen("tcp", s.addr)
}

// Serve accepts HTTP connections on ln until Shutdown is called.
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

func (s *Server) loc() *time.Location {
	if s.engine != nil && s.engine.Location() != nil {
		return s.engine.Location()
	}
	return time.UTC
}

func (s *Server) formatTime(t time.Time) string {
	return t.In(s.loc()).Format(time.RFC3339)
}

func (s *Server) formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	str := s.formatTime(*t)
	return &str
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if len(data) > maxJSONBodyBytes {
		return errors.New("request body too large")
	}
	if strings.TrimSpace(string(data)) == "" {
		return errors.New("request body is empty")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func parseIntQuery(r *http.Request, key string, def int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid integer parameter %q: %s", key, raw)
	}
	return v, nil
}

func parseInt64Query(r *http.Request, key string, def int64) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer parameter %q: %s", key, raw)
	}
	return v, nil
}

func parseBoolQuery(r *http.Request, key string) (*bool, error) {
	raw := strings.TrimSpace(strings.ToLower(r.URL.Query().Get(key)))
	if raw == "" {
		return nil, nil
	}
	switch raw {
	case "1", "true", "yes":
		v := true
		return &v, nil
	case "0", "false", "no":
		v := false
		return &v, nil
	default:
		return nil, fmt.Errorf("invalid boolean parameter %q: %s", key, raw)
	}
}

func parseTimeBound(raw string, now time.Time, loc *time.Location, isUpper bool) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if loc == nil {
		loc = time.UTC
	}
	// Support relative shorthand like "6h", "24h", "7d", "30d", "2w".
	if d, ok := parseRelativeDuration(raw); ok {
		t := now.Add(-d).UTC()
		return &t, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, raw, loc); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, loc); err == nil {
		if isUpper {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		u := t.UTC()
		return &u, nil
	}
	return nil, fmt.Errorf("unsupported time format %q", raw)
}

func parseRelativeDuration(raw string) (time.Duration, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) < 2 {
		return 0, false
	}
	last := s[len(s)-1]
	if last == 'd' || last == 'w' {
		n, err := strconv.Atoi(s[:len(s)-1])
		if err != nil || n <= 0 {
			return 0, false
		}
		if last == 'd' {
			return time.Duration(n) * 24 * time.Hour, true
		}
		return time.Duration(n) * 7 * 24 * time.Hour, true
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
