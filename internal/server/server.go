// Package server is the read-only status page. It listens on loopback only
// (unless explicitly allowed), requires a bearer token for every API call,
// and serves one embedded single-page UI that works at phone width.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/verkstaddev/trellis/internal/app"
	"github.com/verkstaddev/trellis/internal/store"
)

//go:embed ui/index.html
var uiFS embed.FS

// Server serves the status page and its JSON API.
type Server struct {
	app   *app.App
	token string
	mux   *http.ServeMux
	start time.Time
}

// State is the payload of GET /api/state.
type State struct {
	Insights  app.Insights    `json:"insights"`
	CronJobs  []store.CronJob `json:"cron_jobs"`
	CronRuns  []store.CronRun `json:"cron_runs"`
	Model     string          `json:"model"`
	Provider  string          `json:"provider"`
	Workspace string          `json:"workspace"`
	MCPTools  []string        `json:"mcp_tools,omitempty"`
	UptimeSec int64           `json:"uptime_sec"`
	Version   string          `json:"version"`
}

// Version is reported by the status page. It is a variable so release builds
// can override it with -ldflags.
var Version = "1.0.0"

// New creates a Server. An empty token generates a random one.
func New(a *app.App, token string) (*Server, error) {
	if a == nil {
		return nil, errors.New("server: app is required")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		var b [24]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, fmt.Errorf("server: generate token: %w", err)
		}
		token = hex.EncodeToString(b[:])
	}
	s := &Server{app: a, token: token, mux: http.NewServeMux(), start: time.Now()}
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/api/healthz", s.handleHealth)
	s.mux.HandleFunc("/api/state", s.auth(s.handleState))
	s.mux.HandleFunc("/api/sessions/", s.auth(s.handleSession))
	return s, nil
}

// Token returns the active API token.
func (s *Server) Token() string { return s.token }

// Handler returns the HTTP handler (with security headers).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	page, err := uiFS.ReadFile("ui/index.html")
	if err != nil {
		http.Error(w, "ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(page)
}

// auth checks the bearer token from the Authorization header, X-Trellis-Token
// header or the token query parameter (the UI exchanges the query token for a
// header after load).
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		got := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(h), "bearer ") {
			got = strings.TrimSpace(h[7:])
		}
		if got == "" {
			got = r.Header.Get("X-Trellis-Token")
		}
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="trellis"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (s *Server) buildState() (State, error) {
	in, err := s.app.Insights()
	if err != nil {
		return State{}, err
	}
	jobs, err := s.app.Store.ListCronJobs()
	if err != nil {
		return State{}, err
	}
	runs, err := s.app.Store.ListCronRuns("", 20)
	if err != nil {
		return State{}, err
	}
	return State{
		Insights:  in,
		CronJobs:  jobs,
		CronRuns:  runs,
		Model:     s.app.Runner.Model(),
		Provider:  s.app.Runner.ProviderName(),
		Workspace: s.app.Sandbox.Workspace(),
		MCPTools:  in.MCPTools,
		UptimeSec: int64(time.Since(s.start).Seconds()),
		Version:   Version,
	}, nil
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	st, err := s.buildState()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	sess, err := s.app.Store.GetSession(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	recs, err := s.app.Store.ListMessages(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type msg struct {
		ID      int64  `json:"id"`
		Role    string `json:"role"`
		Content string `json:"content"`
		Name    string `json:"name,omitempty"`
	}
	msgs := make([]msg, 0, len(recs))
	for _, rec := range recs {
		if rec.Message.Role == "tool" && len(rec.Message.Content) > 600 {
			// Tool output is trimmed in the browser view.
			content := rec.Message.Content
			if r := []rune(content); len(r) > 600 {
				content = string(r[:600]) + "..."
			}
			msgs = append(msgs, msg{ID: rec.ID, Role: string(rec.Message.Role), Content: content, Name: rec.Message.Name})
			continue
		}
		msgs = append(msgs, msg{ID: rec.ID, Role: string(rec.Message.Role), Content: rec.Message.Content, Name: rec.Message.Name})
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess, "messages": msgs})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// IsLoopbackAddr reports whether addr refers only to loopback. An empty host
// (":8787") listens on all interfaces and is not loopback.
func IsLoopbackAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Run listens on addr and serves until ctx is cancelled. Non-loopback
// addresses are refused unless allowRemote is true.
func (s *Server) Run(ctx context.Context, addr string, allowRemote bool) error {
	if !allowRemote && !IsLoopbackAddr(addr) {
		return fmt.Errorf("refusing to listen on non-loopback address %q without --allow-remote", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		return nil
	case err := <-errCh:
		return err
	}
}
