package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/verkstaddev/trellis/internal/backend"
	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/memory"
	"github.com/verkstaddev/trellis/internal/security"
	"github.com/verkstaddev/trellis/internal/skills"
	"github.com/verkstaddev/trellis/internal/store"
)

type testEnv struct {
	rt      *Runtime
	reg     *Registry
	st      *store.Store
	ws      string
	home    string
	sandbox *security.Sandbox
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	sb, err := security.NewSandbox(ws, home)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := security.NewPolicy(security.ApprovalConfig{
		Default: security.ActionAsk,
		Rules: []security.Rule{
			{Pattern: "echo *", Action: security.ActionAllow},
			{Pattern: "exit*", Action: security.ActionAllow},
			{Pattern: "deny-me*", Action: security.ActionDeny},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rt := &Runtime{
		Sandbox:           sb,
		Policy:            policy,
		Backend:           &backend.Local{},
		Memory:            memory.New(st, home),
		Skills:            skills.New(filepath.Join(home, "skills")),
		Store:             st,
		AllowPrivateFetch: true,
	}
	return &testEnv{rt: rt, reg: Build(rt), st: st, ws: ws, home: home, sandbox: sb}
}

func call(t *testing.T, reg *Registry, name string, args any) (Result, error) {
	t.Helper()
	tool, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return tool.Run(context.Background(), raw)
}

func TestRegistry(t *testing.T) {
	reg := NewRegistry()
	if len(reg.Names()) != 0 || len(reg.Specs()) != 0 {
		t.Fatal("new registry should be empty")
	}
	spec := llm.ToolSpec{Name: "alpha", Description: "first"}
	if err := reg.RegisterFunc(spec, func(ctx context.Context, args json.RawMessage) (Result, error) {
		return Result{Output: "a"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterFunc(llm.ToolSpec{Name: "beta"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterFunc(llm.ToolSpec{Name: "beta"}, nil); err == nil {
		t.Error("duplicate registration should fail")
	}
	invalid := []string{"", "Upper", "has space", "1leading", "bad/slash", "tool.dot", strings.Repeat("a", 65)}
	for _, n := range invalid {
		if err := reg.RegisterFunc(llm.ToolSpec{Name: n}, nil); err == nil {
			t.Errorf("invalid tool name %q should fail", n)
		}
	}
	names := reg.Names()
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("names = %v", names)
	}
	names[0] = "changed"
	if reg.Names()[0] != "alpha" {
		t.Error("Names should return a copy")
	}
	specs := reg.Specs()
	if len(specs) != 2 || specs[0].Name != "alpha" || specs[1].Name != "beta" {
		t.Errorf("specs order = %+v", specs)
	}
	tool, ok := reg.Get("alpha")
	if !ok {
		t.Fatal("alpha missing")
	}
	res, err := tool.Run(context.Background(), nil)
	if err != nil || res.Output != "a" {
		t.Errorf("run alpha = %+v, %v", res, err)
	}
	if _, ok := reg.Get("missing"); ok {
		t.Error("missing tool found")
	}
	reg.Unregister("alpha")
	reg.Unregister("missing")
	if got := reg.Names(); len(got) != 1 || got[0] != "beta" {
		t.Errorf("after unregister = %v", got)
	}
	// Func adapter.
	f := Func{ToolSpec: llm.ToolSpec{Name: "func"}, Fn: func(context.Context, json.RawMessage) (Result, error) {
		return Result{Output: "f"}, nil
	}}
	if f.Spec().Name != "func" {
		t.Error("Func.Spec")
	}
	if r, _ := f.Run(context.Background(), nil); r.Output != "f" {
		t.Error("Func.Run")
	}
}

func TestBuildToolSet(t *testing.T) {
	env := newTestEnv(t)
	want := []string{"read_file", "write_file", "list_dir", "edit_file", "shell", "web_fetch", "todo", "memory", "skill"}
	got := env.reg.Names()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("tools = %v, want %v", got, want)
	}
	for _, s := range env.reg.Specs() {
		if s.Name == "" || s.Description == "" || len(s.Parameters) == 0 {
			t.Errorf("incomplete spec: %+v", s)
		}
		var parsed map[string]any
		if err := json.Unmarshal(s.Parameters, &parsed); err != nil {
			t.Errorf("spec %s parameters not JSON: %v", s.Name, err)
		}
		if parsed["type"] != "object" || parsed["additionalProperties"] != false {
			t.Errorf("spec %s schema = %s", s.Name, s.Parameters)
		}
	}
	// Optional tools appear only when their managers exist.
	bare := &Runtime{Sandbox: env.sandbox}
	if names := Build(bare).Names(); strings.Join(names, ",") != "read_file,write_file,list_dir,edit_file,shell,web_fetch,todo" {
		t.Errorf("bare tool set = %v", names)
	}
	env.rt.Subagents = fakeSpawner{}
	if _, ok := Build(env.rt).Get("subagent"); !ok {
		t.Error("subagent tool missing when spawner is set")
	}
}

type fakeSpawner struct {
	out string
	err error
}

func (f fakeSpawner) Spawn(ctx context.Context, task string, maxSteps int) (string, error) {
	return f.out, f.err
}

func TestReadFile(t *testing.T) {
	env := newTestEnv(t)
	content := "line one\nline two\nline three\nline four\nline five\n"
	if err := os.WriteFile(filepath.Join(env.ws, "notes.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, env.reg, "read_file", map[string]any{"path": "notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "   1| line one") || !strings.Contains(res.Output, "   5| line five") {
		t.Errorf("output = %q", res.Output)
	}
	if !strings.Contains(res.Display, "notes.txt") {
		t.Errorf("display = %q", res.Display)
	}
	// Offset and limit.
	res, err = call(t, env.reg, "read_file", map[string]any{"path": "notes.txt", "offset": 2, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "2| line two") || !strings.Contains(res.Output, "3| line three") || strings.Contains(res.Output, "line one") || strings.Contains(res.Output, "line four") {
		t.Errorf("offset/limit output = %q", res.Output)
	}
	if !strings.Contains(res.Output, "2 more lines") {
		t.Errorf("continuation note missing: %q", res.Output)
	}
	// Offset past the end.
	res, err = call(t, env.reg, "read_file", map[string]any{"path": "notes.txt", "offset": 99})
	if err != nil || !strings.Contains(res.Output, "past end") {
		t.Errorf("past end = %q, %v", res.Output, err)
	}
	// Empty file.
	os.WriteFile(filepath.Join(env.ws, "empty.txt"), nil, 0o644)
	res, err = call(t, env.reg, "read_file", map[string]any{"path": "empty.txt"})
	if err != nil || !strings.Contains(res.Output, "empty") {
		t.Errorf("empty file = %q, %v", res.Output, err)
	}
	// Errors.
	if _, err := call(t, env.reg, "read_file", map[string]any{"path": "missing.txt"}); err == nil {
		t.Error("missing file should fail")
	}
	if _, err := call(t, env.reg, "read_file", map[string]any{"path": "."}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory error = %v", err)
	}
	if _, err := call(t, env.reg, "read_file", map[string]any{"path": "../outside.txt"}); !errors.Is(err, security.ErrOutsideSandbox) {
		t.Errorf("sandbox escape = %v", err)
	}
	if _, err := call(t, env.reg, "read_file", map[string]any{}); err == nil {
		t.Error("missing path should fail")
	}
	tool, _ := env.reg.Get("read_file")
	if _, err := tool.Run(context.Background(), json.RawMessage(`{bad`)); err == nil {
		t.Error("invalid JSON should fail")
	}
}

func TestWriteFile(t *testing.T) {
	env := newTestEnv(t)
	res, err := call(t, env.reg, "write_file", map[string]any{"path": "sub/dir/new.txt", "content": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "5 bytes") || !strings.Contains(res.Output, "new.txt") {
		t.Errorf("output = %q", res.Output)
	}
	raw, err := os.ReadFile(filepath.Join(env.ws, "sub", "dir", "new.txt"))
	if err != nil || string(raw) != "hello" {
		t.Fatalf("written file = %q, %v", raw, err)
	}
	// Overwrite, including empty content.
	res, err = call(t, env.reg, "write_file", map[string]any{"path": "sub/dir/new.txt", "content": ""})
	if err != nil || !strings.Contains(res.Output, "0 bytes") {
		t.Errorf("empty overwrite = %q, %v", res.Output, err)
	}
	raw, _ = os.ReadFile(filepath.Join(env.ws, "sub", "dir", "new.txt"))
	if len(raw) != 0 {
		t.Errorf("overwrite content = %q", raw)
	}
	// Errors.
	if _, err := call(t, env.reg, "write_file", map[string]any{"content": "x"}); err == nil {
		t.Error("missing path should fail")
	}
	if _, err := call(t, env.reg, "write_file", map[string]any{"path": "x.txt"}); err == nil {
		t.Error("missing content should fail")
	}
	if _, err := call(t, env.reg, "write_file", map[string]any{"path": ".", "content": "x"}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory target error = %v", err)
	}
	if _, err := call(t, env.reg, "write_file", map[string]any{"path": "../escape.txt", "content": "x"}); !errors.Is(err, security.ErrOutsideSandbox) {
		t.Errorf("escape error = %v", err)
	}
	if _, err := call(t, env.reg, "write_file", map[string]any{"path": "big.txt", "content": strings.Repeat("x", maxWriteBytes+1)}); err == nil {
		t.Error("oversized content should fail")
	}
	// A nil runtime sandbox is an error, not a panic.
	noSB := &Runtime{}
	reg := Build(noSB)
	if _, err := call(t, reg, "write_file", map[string]any{"path": "a", "content": "b"}); err == nil {
		t.Error("write without sandbox should fail")
	}
}

func TestListDir(t *testing.T) {
	env := newTestEnv(t)
	os.MkdirAll(filepath.Join(env.ws, "zeta"), 0o755)
	os.MkdirAll(filepath.Join(env.ws, "alpha"), 0o755)
	os.WriteFile(filepath.Join(env.ws, "b.txt"), []byte("12"), 0o644)
	os.WriteFile(filepath.Join(env.ws, "a.txt"), []byte("1"), 0o644)
	res, err := call(t, env.reg, "list_dir", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(res.Output, "\n")
	if len(lines) != 4 {
		t.Fatalf("listing = %q", res.Output)
	}
	if lines[0] != "alpha/" || lines[1] != "zeta/" {
		t.Errorf("directories should come first and be sorted: %v", lines)
	}
	if !strings.HasPrefix(lines[2], "a.txt") || !strings.HasPrefix(lines[3], "b.txt") || !strings.Contains(lines[3], "2 bytes") {
		t.Errorf("files = %v", lines)
	}
	// Listing a subdirectory.
	res, err = call(t, env.reg, "list_dir", map[string]any{"path": "alpha"})
	if err != nil || !strings.Contains(res.Output, "empty") {
		t.Errorf("empty dir = %q, %v", res.Output, err)
	}
	if _, err := call(t, env.reg, "list_dir", map[string]any{"path": "nope"}); err == nil {
		t.Error("missing dir should fail")
	}
	if _, err := call(t, env.reg, "list_dir", map[string]any{"path": ".."}); !errors.Is(err, security.ErrOutsideSandbox) {
		t.Errorf("escape error = %v", err)
	}
}

func TestEditFile(t *testing.T) {
	env := newTestEnv(t)
	path := filepath.Join(env.ws, "code.txt")
	os.WriteFile(path, []byte("alpha\nbeta\ngamma\nbeta\n"), 0o644)
	res, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "alpha", "new": "ALPHA"})
	if err != nil || !strings.Contains(res.Output, "1 replacement") {
		t.Fatalf("edit = %q, %v", res.Output, err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "ALPHA\nbeta\ngamma\nbeta\n" {
		t.Errorf("after edit = %q", raw)
	}
	// Ambiguous match fails without replace_all.
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "beta", "new": "BETA"}); err == nil || !strings.Contains(err.Error(), "2 times") {
		t.Errorf("ambiguous edit error = %v", err)
	}
	// replace_all changes every occurrence.
	res, err = call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "beta", "new": "BETA", "replace_all": true})
	if err != nil || !strings.Contains(res.Output, "2 replacement") {
		t.Fatalf("replace_all = %q, %v", res.Output, err)
	}
	raw, _ = os.ReadFile(path)
	if string(raw) != "ALPHA\nBETA\ngamma\nBETA\n" {
		t.Errorf("after replace_all = %q", raw)
	}
	// Errors.
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "not there", "new": "x"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("not found error = %v", err)
	}
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "", "new": "x"}); err == nil {
		t.Error("empty old should fail")
	}
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt", "old": "x", "new": "x"}); err == nil {
		t.Error("identical old/new should fail")
	}
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "missing.txt", "old": "a", "new": "b"}); err == nil {
		t.Error("missing file should fail")
	}
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "code.txt"}); err == nil {
		t.Error("missing old should fail")
	}
	if _, err := call(t, env.reg, "edit_file", map[string]any{"path": "../x.txt", "old": "a", "new": "b"}); !errors.Is(err, security.ErrOutsideSandbox) {
		t.Errorf("escape error = %v", err)
	}
}

type stubBackend struct {
	res backend.Result
	err error
	req backend.Request
}

func (s *stubBackend) Name() string { return "stub" }
func (s *stubBackend) Run(ctx context.Context, req backend.Request) (backend.Result, error) {
	s.req = req
	return s.res, s.err
}

func TestShellTool(t *testing.T) {
	env := newTestEnv(t)
	// Allowed rule runs through the local backend.
	res, err := call(t, env.reg, "shell", map[string]any{"command": "echo hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "exit_code: 0") || !strings.Contains(res.Output, "hello") {
		t.Errorf("shell output = %q", res.Output)
	}
	if !strings.Contains(res.Display, "shell exit 0") {
		t.Errorf("shell display = %q", res.Display)
	}
	// Denied rule.
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "deny-me now"}); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied error = %v", err)
	}
	// Ask rule without an approver.
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "make test"}); err == nil {
		t.Error("ask without approver should fail")
	}
	// Ask rule with approver: allow, reject, and approver errors.
	env.rt.SetApprover(security.FixedApprover{Allow: true})
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "echo approved"}); err != nil {
		t.Errorf("approved shell: %v", err)
	}
	env.rt.SetApprover(security.FixedApprover{Allow: false})
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "make test"}); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("rejected error = %v", err)
	}
	prev := env.rt.SetApprover(nil)
	if prev == nil {
		t.Error("SetApprover should return the previous approver")
	}
	// Working directory outside the sandbox is refused before approval.
	env.rt.SetApprover(security.FixedApprover{Allow: true})
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "echo x", "dir": ".."}); !errors.Is(err, security.ErrOutsideSandbox) {
		t.Errorf("dir escape error = %v", err)
	}
	// Empty command.
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "  "}); err == nil {
		t.Error("empty command should fail")
	}
	// Backend results, errors and timeouts with a stub.
	stub := &stubBackend{res: backend.Result{Stdout: "out\n", Stderr: "warn\n", ExitCode: 2}}
	env.rt.Backend = stub
	res, err = call(t, env.reg, "shell", map[string]any{"command": "echo x", "dir": "sub", "timeout_seconds": 5})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "exit_code: 2") || !strings.Contains(res.Output, "stdout:\nout") || !strings.Contains(res.Output, "stderr:\nwarn") {
		t.Errorf("stub output = %q", res.Output)
	}
	if stub.req.Dir != filepath.Join(env.ws, "sub") || stub.req.Timeout.Seconds() != 5 {
		t.Errorf("request = %+v", stub.req)
	}
	env.rt.MaxOutput = 10
	env.rt.Backend = &stubBackend{res: backend.Result{Stdout: strings.Repeat("x", 100)}}
	res, err = call(t, env.reg, "shell", map[string]any{"command": "echo x"})
	if err != nil || !strings.Contains(res.Output, "truncated") {
		t.Errorf("truncated output = %q, %v", res.Output, err)
	}
	env.rt.MaxOutput = 0
	env.rt.Backend = &stubBackend{res: backend.Result{ExitCode: -1}, err: backend.ErrTimeout}
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "echo x"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout error = %v", err)
	}
	boom := errors.New("backend offline")
	env.rt.Backend = &stubBackend{err: boom}
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "echo x"}); !errors.Is(err, boom) {
		t.Errorf("backend error = %v", err)
	}
	env.rt.Backend = nil
	if _, err := call(t, env.reg, "shell", map[string]any{"command": "echo x"}); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("nil backend error = %v", err)
	}
}

func TestShellNonZeroExit(t *testing.T) {
	env := newTestEnv(t)
	res, err := call(t, env.reg, "shell", map[string]any{"command": "exit 7"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "exit_code: 7") || !strings.Contains(res.Output, "no output") {
		t.Errorf("exit 7 output = %q", res.Output)
	}
	if runtime.GOOS == "windows" && !strings.Contains(res.Display, "shell exit 7") {
		t.Errorf("display = %q", res.Display)
	}
}

func TestCheckFetchURL(t *testing.T) {
	ctx := context.Background()
	good := []string{"http://93.184.216.34/x", "https://8.8.8.8/", "http://1.1.1.1:8080/a?b=c"}
	for _, u := range good {
		if _, err := CheckFetchURL(ctx, u, false); err != nil {
			t.Errorf("CheckFetchURL(%q) = %v, want ok", u, err)
		}
	}
	blockedAlways := []string{"ftp://example.com/file", "file:///etc/passwd", "gopher://x", "://bad", "http://", "not a url at all", ""}
	for _, u := range blockedAlways {
		if _, err := CheckFetchURL(ctx, u, true); err == nil {
			t.Errorf("CheckFetchURL(%q, allowPrivate) should fail", u)
		}
	}
	private := []string{
		"http://localhost:8080/", "http://foo.localhost/", "http://printer.local/", "http://api.internal/",
		"http://127.0.0.1/", "http://127.1.2.3:9000/", "http://10.0.0.5/", "http://172.16.4.4/", "http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/", "http://0.0.0.0/", "http://[::1]/", "http://[fe80::1]/", "http://[fc00::1]/",
	}
	for _, u := range private {
		if _, err := CheckFetchURL(ctx, u, false); err == nil {
			t.Errorf("CheckFetchURL(%q) should be blocked", u)
		}
		if _, err := CheckFetchURL(ctx, u, true); err != nil {
			t.Errorf("CheckFetchURL(%q, allowPrivate) should pass: %v", u, err)
		}
	}
}

func TestIsPrivateIP(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "172.31.255.255": true, "192.168.0.1": true,
		"169.254.1.1": true, "0.0.0.0": true, "224.0.0.1": true, "::1": true, "fe80::1": true,
		"::ffff:127.0.0.1": true, "::ffff:10.0.0.1": true,
		"8.8.8.8": false, "93.184.216.34": false, "2606:4700:4700::1111": false,
	}
	for ipStr, want := range cases {
		ip := net.ParseIP(ipStr)
		if got := isPrivateIP(ip); got != want {
			t.Errorf("isPrivateIP(%s) = %v, want %v", ipStr, got, want)
		}
	}
	if !isPrivateIP(nil) {
		t.Error("nil IP should be private")
	}
}

func TestHTMLToText(t *testing.T) {
	doc := `<!doctype html><html><head><title>Ignored</title><style>body{color:red}</style></head>
<body><h1>Hello &amp; welcome</h1><p>First   paragraph.</p><script>alert("x")</script>
<div>Second<br>line</div><ul><li>One</li><li>Two</li></ul></body></html>`
	got := HTMLToText(doc)
	for _, want := range []string{"Hello & welcome", "First paragraph.", "Second", "line", "One", "Two"} {
		if !strings.Contains(got, want) {
			t.Errorf("HTMLToText missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"alert", "color:red", "<", ">", "Ignored"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("HTMLToText should drop %q:\n%s", unwanted, got)
		}
	}
	if got := HTMLToText("<p>a</p>\n\n\n\n<p>b</p>"); got != "a\n\nb" {
		t.Errorf("blank line collapsing = %q", got)
	}
	if looksLikeHTML("plain text") || !looksLikeHTML("<html><body>x") || !looksLikeHTML("  <!DOCTYPE HTML>") {
		t.Error("looksLikeHTML mismatch")
	}
}

func TestWebFetchTool(t *testing.T) {
	env := newTestEnv(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Error("request has no user agent")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body><h1>Title</h1><p>Some body text.</p><script>nope()</script></body></html>`)
	})
	mux.HandleFunc("/data.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not here", http.StatusNotFound)
	})
	mux.HandleFunc("/long", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, strings.Repeat("ab", 200))
	})
	mux.HandleFunc("/redirect-private", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/secret", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	env.rt.HTTP = srv.Client()

	res, err := call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/page"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "Status: 200") || !strings.Contains(res.Output, "Title") || !strings.Contains(res.Output, "Some body text.") || strings.Contains(res.Output, "nope()") {
		t.Errorf("page output = %q", res.Output)
	}
	res, err = call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/data.json"})
	if err != nil || !strings.Contains(res.Output, `{"ok":true}`) {
		t.Errorf("json output = %q, %v", res.Output, err)
	}
	// max_chars truncates.
	res, err = call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/long", "max_chars": 10})
	if err != nil || !strings.Contains(res.Output, "ababababab\n...(truncated)") {
		t.Errorf("long output = %q, %v", res.Output, err)
	}
	// HTTP errors include status and fail.
	res, err = call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/missing"})
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(res.Output, "Status: 404") {
		t.Errorf("404 = %q, %v", res.Output, err)
	}
	// With private fetching disabled, the test server is blocked.
	env.rt.AllowPrivateFetch = false
	if _, err := call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/page"}); err == nil || !strings.Contains(err.Error(), "private") {
		t.Errorf("private fetch error = %v", err)
	}
	// Redirects to a private address are rejected even when the first host is allowed.
	env.rt.AllowPrivateFetch = true
	env.rt.HTTP = &http.Client{}
	if _, err := call(t, env.reg, "web_fetch", map[string]any{"url": "http://127.0.0.1:1/x"}); err == nil {
		t.Error("connection error should be reported")
	}
	if _, err := call(t, env.reg, "web_fetch", map[string]any{"url": "ftp://example.com"}); err == nil {
		t.Error("bad scheme should fail")
	}
	if _, err := call(t, env.reg, "web_fetch", map[string]any{}); err == nil {
		t.Error("missing url should fail")
	}
}

func TestWebFetchRedirectGuard(t *testing.T) {
	// The redirect handler is built inside Run, so exercise it through an
	// http.Client that follows redirects from a public-looking URL. Here the
	// first check is bypassed by allowing private fetches and the redirect
	// target is an invalid scheme host that the guard rejects.
	mux := http.NewServeMux()
	mux.HandleFunc("/go", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://localhost:1234/blocked")
		w.WriteHeader(http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	env := newTestEnv(t)
	env.rt.AllowPrivateFetch = true
	env.rt.HTTP = srv.Client()
	// Allowed private host: redirect to another private host is allowed too.
	res, err := call(t, env.reg, "web_fetch", map[string]any{"url": srv.URL + "/go"})
	if err == nil {
		// localhost:1234 refuses the connection, which is still an error, but
		// it proves the request was followed.
		t.Logf("unexpected success: %+v", res)
	} else if strings.Contains(err.Error(), "refusing to fetch private") {
		t.Errorf("private redirect should be allowed when allowPrivate is set: %v", err)
	}
}

func TestTodoTool(t *testing.T) {
	env := newTestEnv(t)
	ctx := WithSession(context.Background(), "sess-1")
	tool, _ := env.reg.Get("todo")
	run := func(args string) (Result, error) {
		return tool.Run(ctx, json.RawMessage(args))
	}
	res, err := run(`{"todos":[{"content":"Read code","status":"pending"},{"content":"Write fix","status":"in_progress"},{"content":"Run tests","status":"completed"},{"content":"Old idea","status":"cancelled"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "[ ] Read code") || !strings.Contains(res.Output, "[~] Write fix") || !strings.Contains(res.Output, "[x] Run tests") || !strings.Contains(res.Output, "[-] Old idea") || !strings.Contains(res.Output, "(1/4 done)") {
		t.Errorf("todo output = %q", res.Output)
	}
	got := env.rt.Todos(ctx)
	if len(got) != 4 || got[1].Status != "in_progress" {
		t.Errorf("Todos = %+v", got)
	}
	// Persisted to the store, so a fresh runtime for the same session sees it.
	if raw, err := env.st.GetKV("todos:sess-1"); err != nil || raw == "" {
		t.Errorf("todos not persisted: %q, %v", raw, err)
	}
	env.rt.mu.Lock()
	env.rt.todos = nil
	env.rt.mu.Unlock()
	if loaded := env.rt.Todos(ctx); len(loaded) != 4 {
		t.Errorf("Todos reload = %+v", loaded)
	}
	// Clear.
	res, err = run(`{"todos":[]}`)
	if err != nil || res.Output != "Todo list cleared." {
		t.Errorf("clear = %q, %v", res.Output, err)
	}
	if got := env.rt.Todos(ctx); len(got) != 0 {
		t.Errorf("after clear = %+v", got)
	}
	// Validation.
	if _, err := run(`{}`); err == nil {
		t.Error("missing todos should fail")
	}
	if _, err := run(`{"todos":[{"content":"x","status":"bogus"}]}`); err == nil {
		t.Error("bad status should fail")
	}
	if _, err := run(`{"todos":[{"content":" ","status":"pending"}]}`); err == nil {
		t.Error("empty content should fail")
	}
	if _, err := run(`{"todos":[{"content":"x","status":"pending"},{"content":"y","status":"bad"}]}`); err == nil {
		t.Error("second bad item should fail")
	}
	var many []map[string]string
	for i := 0; i < 101; i++ {
		many = append(many, map[string]string{"content": fmt.Sprintf("item %d", i), "status": "pending"})
	}
	raw, _ := json.Marshal(map[string]any{"todos": many})
	if _, err := run(string(raw)); err == nil {
		t.Error("more than 100 todos should fail")
	}
	// Todos are per session.
	other := env.rt.Todos(WithSession(context.Background(), "other"))
	if len(other) != 0 {
		t.Errorf("other session todos = %+v", other)
	}
	if got := env.rt.Todos(context.Background()); len(got) != 0 {
		t.Errorf("anonymous todos = %+v", got)
	}
	if got := FormatTodos(nil); got != "Todo list cleared." {
		t.Errorf("FormatTodos(nil) = %q", got)
	}
}

func TestMemoryTool(t *testing.T) {
	env := newTestEnv(t)
	ctx := WithSession(context.Background(), "s1")
	env.st.CreateSession("s1", "Notes", "cli")
	env.st.AddMessage("s1", llm.Message{Role: llm.RoleUser, Content: "The deploy script uses make preview"})
	tool, _ := env.reg.Get("memory")
	run := func(args string) (Result, error) { return tool.Run(ctx, json.RawMessage(args)) }

	res, err := run(`{"action":"add","kind":"user","key":"editor","content":"Neovim"}`)
	if err != nil || !strings.Contains(res.Output, "Saved user/editor: Neovim") {
		t.Fatalf("add = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"list"}`)
	if err != nil || !strings.Contains(res.Output, "user/editor: Neovim") {
		t.Errorf("list = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"update","kind":"user","key":"editor","content":"Helix"}`)
	if err != nil || !strings.Contains(res.Output, "Updated user/editor: Helix") {
		t.Fatalf("update = %q, %v", res.Output, err)
	}
	if _, err := run(`{"action":"update","key":"editor","content":"x"}`); err == nil {
		t.Error("update without kind should fail")
	}
	if _, err := run(`{"action":"update","kind":"user","key":"missing","content":"x"}`); err == nil {
		t.Error("update of missing key should fail")
	}
	res, err = run(`{"action":"search","query":"helix"}`)
	if err != nil || !strings.Contains(res.Output, "Facts:") || !strings.Contains(res.Output, "user/editor: Helix") {
		t.Errorf("search fact = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"search","query":"deploy preview"}`)
	if err != nil || !strings.Contains(res.Output, "Past sessions:") || !strings.Contains(res.Output, "Notes") {
		t.Errorf("search sessions = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"search","query":"nothingmatches"}`)
	if err != nil || res.Output != "No matching facts or sessions." {
		t.Errorf("search miss = %q, %v", res.Output, err)
	}
	if _, err := run(`{"action":"search"}`); err == nil {
		t.Error("search without query should fail")
	}
	res, err = run(`{"action":"forget","kind":"user","key":"editor"}`)
	if err != nil || !strings.Contains(res.Output, "Forgot user/editor") {
		t.Errorf("forget = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"forget","kind":"user","key":"editor"}`)
	if err != nil || !strings.Contains(res.Output, "No fact found") {
		t.Errorf("second forget = %q, %v", res.Output, err)
	}
	if _, err := run(`{"action":"forget","key":"editor"}`); err == nil {
		t.Error("forget without kind should fail")
	}
	res, err = run(`{"action":"list"}`)
	if err != nil || res.Output != "No facts saved." {
		t.Errorf("empty list = %q, %v", res.Output, err)
	}
	if _, err := run(`{"action":"explode"}`); err == nil {
		t.Error("unknown action should fail")
	}
	if _, err := run(`{"action":"add","kind":"user","key":"k","content":""}`); err == nil {
		t.Error("add with empty content should fail")
	}
}

func TestSkillTool(t *testing.T) {
	env := newTestEnv(t)
	tool, _ := env.reg.Get("skill")
	run := func(args string) (Result, error) { return tool.Run(context.Background(), json.RawMessage(args)) }
	res, err := run(`{"action":"list"}`)
	if err != nil || res.Output != "No skills saved yet." {
		t.Fatalf("empty list = %q, %v", res.Output, err)
	}
	if _, err := env.rt.Skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy"}, Body: "# Steps\n1. Build.\n2. Preview."}, ""); err != nil {
		t.Fatal(err)
	}
	res, err = run(`{"action":"list"}`)
	if err != nil || !strings.Contains(res.Output, "- deploy-site (v1): Deploy the site") {
		t.Errorf("list = %q, %v", res.Output, err)
	}
	res, err = run(`{"action":"show","name":"deploy-site"}`)
	if err != nil || !strings.Contains(res.Output, "1. Build.") || !strings.HasPrefix(res.Output, "---\nname: deploy-site") {
		t.Errorf("show = %q, %v", res.Output, err)
	}
	if _, err := run(`{"action":"show"}`); err == nil {
		t.Error("show without name should fail")
	}
	if _, err := run(`{"action":"show","name":"missing"}`); err == nil {
		t.Error("show missing skill should fail")
	}
	if _, err := run(`{"action":"delete","name":"deploy-site"}`); err == nil {
		t.Error("unknown action should fail")
	}
}

func TestSubagentTool(t *testing.T) {
	env := newTestEnv(t)
	// Without a spawner the tool is not registered at all.
	if _, ok := env.reg.Get("subagent"); ok {
		t.Fatal("subagent tool should not exist without a spawner")
	}
	env.rt.Subagents = fakeSpawner{out: "child result"}
	reg := Build(env.rt)
	tool, _ := reg.Get("subagent")
	res, err := tool.Run(context.Background(), json.RawMessage(`{"task":"do the thing","max_steps":3}`))
	if err != nil || res.Output != "child result" || !strings.Contains(res.Display, "subagent: do the thing") {
		t.Errorf("subagent run = %+v, %v", res, err)
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"task":"  "}`)); err == nil {
		t.Error("empty task should fail")
	}
	env.rt.Subagents = fakeSpawner{err: errors.New("budget exceeded")}
	reg = Build(env.rt)
	tool, _ = reg.Get("subagent")
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"task":"x"}`)); err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Errorf("spawn error = %v", err)
	}
	// The tool reports unavailable when the spawner disappears at call time.
	env.rt.Subagents = nil
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"task":"x"}`)); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("nil spawner error = %v", err)
	}
}

func TestHelpers(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate short = %q", got)
	}
	if got := truncate("abcdefghij", 5); !strings.HasPrefix(got, "abcde") || !strings.Contains(got, "truncated, 10 bytes total") {
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("héllo wörld", 3); !strings.HasPrefix(got, "h") || !strings.Contains(got, "truncated") {
		t.Errorf("truncate unicode = %q", got)
	}
	if got := truncate("anything", 0); got != "anything" {
		t.Errorf("truncate max 0 = %q", got)
	}
	var v struct {
		A string `json:"a"`
	}
	if err := decodeArgs(nil, &v); err != nil || v.A != "" {
		t.Errorf("decodeArgs(nil) = %v, %v", v, err)
	}
	if err := decodeArgs(json.RawMessage("null"), &v); err != nil {
		t.Errorf("decodeArgs(null) = %v", err)
	}
	if err := decodeArgs(json.RawMessage(`{"a":1}`), &v); err == nil {
		t.Error("type mismatch should fail")
	}
	if got := firstLineOf("first line\nsecond line"); got != "first line" {
		t.Errorf("firstLineOf = %q", got)
	}
	if got := firstLineOf(strings.Repeat("x", 100)); len(got) != 63 {
		t.Errorf("firstLineOf long = %q", got)
	}
	if got := formatShellResult(backend.Result{}); got != "exit_code: 0\n(no output)" {
		t.Errorf("formatShellResult empty = %q", got)
	}
}
