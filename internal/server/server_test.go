package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/app"
	"github.com/verkstaddev/trellis/internal/config"
	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/provider"
	"github.com/verkstaddev/trellis/internal/security"
	"github.com/verkstaddev/trellis/internal/skills"
	"github.com/verkstaddev/trellis/internal/store"
)

func testApp(t *testing.T) *app.App {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "home")
	cfg.Workspace = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow}
	cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 1}
	cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 100}
	cfg.Model = "status-model"
	p := provider.NewMock()
	p.Enqueue(provider.Text("hello from the status test"))
	a, err := app.OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func seed(t *testing.T, a *app.App) {
	t.Helper()
	ctx := context.Background()
	if _, err := a.Runner.RunTurn(ctx, "s1", "first status session", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	_, _ = a.Store.AddMessage("s1", llm.Message{Role: llm.RoleTool, Content: strings.Repeat("x", 700) + "TAIL", Name: "shell"})
	_, _ = a.Skills.Save(skills.Skill{Name: "demo-skill", Description: "Demo", Keywords: []string{"demo"}, Body: "# Steps\n1. Do it."}, "")
	_, _ = a.Memory.Add("user", "editor", "Neovim")
	_ = a.Store.AddCronJob(store.CronJob{ID: "job-1", Schedule: "0 9 * * *", Prompt: "morning check", Deliver: "local", Enabled: true, NextRun: time.Now().Add(time.Hour)})
	_ = a.Store.RecordCronRun("job-1", time.Now().Add(-time.Minute), time.Now(), true, "all good")
}

func get(h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestNew(t *testing.T) {
	if _, err := New(nil, "tok"); err == nil {
		t.Error("nil app should fail")
	}
	a := testApp(t)
	s, err := New(a, "  my-token  ")
	if err != nil {
		t.Fatal(err)
	}
	if s.Token() != "my-token" {
		t.Errorf("token = %q", s.Token())
	}
	gen, err := New(a, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(gen.Token()) != 48 || strings.ContainsAny(gen.Token(), " -") {
		t.Errorf("generated token = %q", gen.Token())
	}
	gen2, _ := New(a, "")
	if gen2.Token() == gen.Token() {
		t.Error("two generated tokens should differ")
	}
	if s.Handler() == nil {
		t.Error("Handler is nil")
	}
}

func TestIndexAndSecurityHeaders(t *testing.T) {
	s, _ := New(testApp(t), "tok")
	h := s.Handler()
	rec := get(h, "GET", "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(strings.ToLower(body), "<!doctype html>") || !strings.Contains(body, "trellis") {
		t.Errorf("index page = %q", body[:min(len(body), 200)])
	}
	if !strings.Contains(body, "viewport") {
		t.Error("index page should set a viewport for phone widths")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
		"Cache-Control":          "no-store",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if rec := get(h, "GET", "/index.html", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /index.html = %d", rec.Code)
	}
	if rec := get(h, "HEAD", "/", nil); rec.Code != http.StatusOK {
		t.Errorf("HEAD / = %d", rec.Code)
	}
	if rec := get(h, "POST", "/", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / = %d", rec.Code)
	}
	if rec := get(h, "GET", "/nope", nil); rec.Code != http.StatusNotFound {
		t.Errorf("GET /nope = %d", rec.Code)
	}
}

func TestHealth(t *testing.T) {
	s, _ := New(testApp(t), "tok")
	h := s.Handler()
	rec := get(h, "GET", "/api/healthz", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` {
		t.Errorf("healthz = %d %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
}

func TestAuth(t *testing.T) {
	s, _ := New(testApp(t), "secret-token")
	h := s.Handler()
	// Missing token.
	rec := get(h, "GET", "/api/state", nil)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "unauthorized") {
		t.Fatalf("no token = %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Bearer") {
		t.Errorf("WWW-Authenticate = %q", got)
	}
	// Wrong token.
	if rec := get(h, "GET", "/api/state", map[string]string{"Authorization": "Bearer wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong bearer = %d", rec.Code)
	}
	if rec := get(h, "GET", "/api/state", map[string]string{"X-Trellis-Token": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token header = %d", rec.Code)
	}
	if rec := get(h, "GET", "/api/state?token=wrong", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong query token = %d", rec.Code)
	}
	// Three accepted forms.
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"bearer":       get(h, "GET", "/api/state", map[string]string{"Authorization": "Bearer secret-token"}),
		"lower bearer": get(h, "GET", "/api/state", map[string]string{"Authorization": "bearer secret-token"}),
		"header":       get(h, "GET", "/api/state", map[string]string{"X-Trellis-Token": "secret-token"}),
		"query":        get(h, "GET", "/api/state?token=secret-token", nil),
	} {
		if rec.Code != http.StatusOK {
			t.Errorf("%s auth = %d %s", name, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s cache control = %q", name, cc)
		}
	}
	// Non-GET methods are refused even with a valid token.
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		rec := get(h, method, "/api/state", map[string]string{"Authorization": "Bearer secret-token"})
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/state = %d", method, rec.Code)
		}
	}
	// A bearer prefix without a token does not fall through to other headers.
	rec = get(h, "GET", "/api/state", map[string]string{"Authorization": "Bearer ", "X-Trellis-Token": "secret-token"})
	if rec.Code != http.StatusOK {
		t.Errorf("empty bearer with header token = %d", rec.Code)
	}
}

func TestState(t *testing.T) {
	a := testApp(t)
	seed(t, a)
	s, _ := New(a, "tok")
	h := s.Handler()
	rec := get(h, "GET", "/api/state", map[string]string{"Authorization": "Bearer tok"})
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	var st State
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Model != "status-model" || st.Provider != "mock" || st.Workspace != a.Sandbox.Workspace() || st.Version == "" {
		t.Errorf("state header fields = %+v", st)
	}
	if st.UptimeSec < 0 {
		t.Errorf("uptime = %d", st.UptimeSec)
	}
	if len(st.Insights.Skills) != 1 || st.Insights.Skills[0].Name != "demo-skill" {
		t.Errorf("skills = %+v", st.Insights.Skills)
	}
	if len(st.Insights.Memories) != 1 || len(st.Insights.Sessions) != 1 || st.Insights.Sessions[0].ID != "s1" {
		t.Errorf("insights = %+v", st.Insights)
	}
	if st.Insights.Totals.Calls != 1 || st.Insights.Totals.TotalTokens == 0 {
		t.Errorf("totals = %+v", st.Insights.Totals)
	}
	if len(st.CronJobs) != 1 || st.CronJobs[0].ID != "job-1" || len(st.CronRuns) != 1 || st.CronRuns[0].Output != "all good" {
		t.Errorf("cron = %+v / %+v", st.CronJobs, st.CronRuns)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
}

func TestSessionEndpoint(t *testing.T) {
	a := testApp(t)
	seed(t, a)
	s, _ := New(a, "tok")
	h := s.Handler()
	auth := map[string]string{"Authorization": "Bearer tok"}
	if rec := get(h, "GET", "/api/sessions/s1", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated session = %d", rec.Code)
	}
	rec := get(h, "GET", "/api/sessions/s1", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("session = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Session  store.Session `json:"session"`
		Messages []struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
			Name    string `json:"name"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Session.ID != "s1" || len(body.Messages) != 3 {
		t.Fatalf("session payload = %+v", body)
	}
	if body.Messages[0].Role != "user" || body.Messages[1].Role != "assistant" || body.Messages[2].Role != "tool" || body.Messages[2].Name != "shell" {
		t.Errorf("messages = %+v", body.Messages)
	}
	toolContent := body.Messages[2].Content
	if len(toolContent) != 603 || !strings.HasSuffix(toolContent, "...") {
		t.Errorf("tool content should be trimmed to 600 chars + ..., len=%d", len(toolContent))
	}
	// Unknown sessions and malformed paths.
	if rec := get(h, "GET", "/api/sessions/nope", auth); rec.Code != http.StatusNotFound {
		t.Errorf("missing session = %d", rec.Code)
	}
	if rec := get(h, "GET", "/api/sessions/", auth); rec.Code != http.StatusNotFound {
		t.Errorf("empty session id = %d", rec.Code)
	}
	if rec := get(h, "GET", "/api/sessions/a/b", auth); rec.Code != http.StatusNotFound {
		t.Errorf("nested path = %d", rec.Code)
	}
	if rec := get(h, "POST", "/api/sessions/s1", auth); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST session = %d", rec.Code)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8787":   true,
		"127.0.0.2:5":      true,
		"localhost:8787":   true,
		"[::1]:8787":       true,
		"0.0.0.0:8787":     false,
		":8787":            false,
		"192.168.1.10:80":  false,
		"10.0.0.1:8787":    false,
		"example.com:443":  false,
		"not-an-address":   false,
		"127.0.0.1":        false,
		"[::]:8787":        false,
		"localhost:0":      true,
		"127.0.0.1:8787/x": false,
	}
	for addr, want := range cases {
		if got := IsLoopbackAddr(addr); got != want {
			t.Errorf("IsLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestRunRefusesNonLoopback(t *testing.T) {
	s, _ := New(testApp(t), "tok")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.50:8787"} {
		err := s.Run(ctx, addr, false)
		if err == nil || !strings.Contains(err.Error(), "non-loopback") {
			t.Errorf("Run(%q) error = %v", addr, err)
		}
	}
}

func TestRunAndServe(t *testing.T) {
	s, _ := New(testApp(t), "tok")
	// Run with port 0 binds an ephemeral port; a stopped run should return
	// cleanly. Then use a known free port for real HTTP checks.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, "127.0.0.1:0", false) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot allocate a local port: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- s.Run(ctx2, addr, false) }()
	deadline := time.Now().Add(3 * time.Second)
	var resp *http.Response
	for {
		resp, err = http.Get("http://" + addr + "/api/healthz")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start on %s: %v", addr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Errorf("healthz over HTTP = %d %q", resp.StatusCode, body)
	}
	// The API needs the token over real HTTP too.
	r2, err := http.Get("http://" + addr + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Errorf("state without token = %d", r2.StatusCode)
	}
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer tok")
	r3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusOK {
		t.Errorf("state with token = %d", r3.StatusCode)
	}
	cancel2()
	select {
	case err := <-done2:
		if err != nil {
			t.Errorf("Run returned %v after cancel", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not shut down")
	}
}
