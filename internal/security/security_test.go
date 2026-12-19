package security

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	cases := []struct {
		name, in, want, notWant string
	}{
		{"openai key", "key is sk-abcdefghijklmnop1234", "key is [REDACTED]", "sk-abc"},
		{"github token", "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", "[REDACTED]", "ghp_"},
		{"github pat", "github_pat_11ABCDEFG0123456789_abcdefghijklmnop", "[REDACTED]", "github_pat"},
		{"gitlab token", "glpat-abcdefghijklmnopqrst", "[REDACTED]", "glpat"},
		{"slack token", "xoxb-123456789012-abcdefghijkl", "[REDACTED]", "xoxb"},
		{"aws key", "AKIAIOSFODNN7EXAMPLE", "[REDACTED]", "AKIA"},
		{"google key", "AIzaSyA1234567890abcdefghijklmnopqrstuvw", "[REDACTED]", "AIza"},
		{"telegram token", "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw", "[REDACTED]", "AAHdq"},
		{"bearer", "Authorization: Bearer abcdefghijklmnop.qrstuv", "Bearer [REDACTED]", "abcdefghijklmnop"},
		{"api key param", "https://x.test/?api_key=supersecretvalue&x=1", "api_key= [REDACTED]", "supersecretvalue"},
		{"password", `password: "hunter2secret"`, "password: [REDACTED]", "hunter2secret"},
		{"token equals", "token=abcdef123456", "token= [REDACTED]", "abcdef123456"},
		{"url credentials", "postgres://user:s3cretpass@db.local/app", "postgres://[REDACTED]@", "s3cretpass"},
		{"plain text", "nothing secret here, just words", "nothing secret here, just words", ""},
		{"empty", "", "", ""},
		{"short sk word", "task-runner works fine", "task-runner works fine", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.in)
			if tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("Redact(%q) = %q, want it to contain %q", tc.in, got, tc.want)
			}
			if tc.notWant != "" && strings.Contains(got, tc.notWant) {
				t.Fatalf("Redact(%q) = %q, must not contain %q", tc.in, got, tc.notWant)
			}
			if tc.in == "" && got != "" {
				t.Fatalf("Redact(\"\") = %q", got)
			}
		})
	}
}

func TestRedactBytes(t *testing.T) {
	if got := RedactBytes([]byte("Bearer abcdefghijklmnopqrst")); strings.Contains(got, "abcdefghijklmnopqrst") {
		t.Fatalf("token leaked: %q", got)
	}
}

func TestSandboxResolve(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	other := filepath.Join(root, "other")
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(root, "extra")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	sb, err := NewSandbox(ws, extra)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Workspace() != ws {
		t.Fatalf("workspace = %q, want %q", sb.Workspace(), ws)
	}

	if p, err := sb.Resolve("a.txt"); err != nil || p != filepath.Join(ws, "a.txt") {
		t.Fatalf("relative resolve = %q, %v", p, err)
	}
	if p, err := sb.Resolve("new/deep/file.txt"); err != nil || p != filepath.Join(ws, "new", "deep", "file.txt") {
		t.Fatalf("nested resolve = %q, %v", p, err)
	}
	if _, err := sb.Resolve(filepath.Join(ws, "sub", "..", "a.txt")); err != nil {
		t.Fatalf("inside with .. should pass: %v", err)
	}
	if _, err := sb.Resolve("../other/secret.txt"); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("escape error = %v, want ErrOutsideSandbox", err)
	}
	if _, err := sb.Resolve(filepath.Join(other, "x")); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("absolute outside error = %v, want ErrOutsideSandbox", err)
	}
	if _, err := sb.Resolve(""); err == nil {
		t.Fatal("empty path should fail")
	}
	if p, err := sb.Resolve(filepath.Join(extra, "ok.txt")); err != nil || p != filepath.Join(extra, "ok.txt") {
		t.Fatalf("extra root resolve = %q, %v", p, err)
	}

	// Symlink pointing outside must be rejected.
	link := filepath.Join(ws, "escape")
	if err := os.Symlink(other, link); err == nil {
		if _, err := sb.Resolve("escape/secret.txt"); !errors.Is(err, ErrOutsideSandbox) {
			t.Fatalf("symlink escape error = %v, want ErrOutsideSandbox", err)
		}
	}
	// A symlink to a file inside is fine.
	linkFile := filepath.Join(ws, "alias.txt")
	if err := os.Symlink(filepath.Join(ws, "a.txt"), linkFile); err == nil {
		if p, err := sb.Resolve("alias.txt"); err != nil || p != filepath.Join(ws, "a.txt") {
			t.Fatalf("symlink inside resolve = %q, %v", p, err)
		}
	}

	if got := sb.Display(filepath.Join(ws, "sub", "x")); got != filepath.Join("sub", "x") {
		t.Fatalf("Display = %q", got)
	}
	if got := sb.Display(filepath.Join(other, "x")); got != filepath.Join(other, "x") {
		t.Fatalf("Display outside = %q", got)
	}

	sb.AllowAll = true
	if _, err := sb.Resolve(filepath.Join(other, "x")); err != nil {
		t.Fatalf("AllowAll should permit outside: %v", err)
	}
	if _, err := NewSandbox(""); err == nil {
		t.Fatalf("NewSandbox with empty path should fail")
	}
}

func TestPolicyDecide(t *testing.T) {
	cfg := ApprovalConfig{
		Default: ActionAsk,
		Rules: []Rule{
			{Pattern: "git status*", Action: ActionAllow},
			{Pattern: "rm -rf *", Action: ActionDeny},
			{Pattern: "rm *", Action: ActionAsk},
			{Pattern: "echo hi", Action: ActionAllow},
		},
	}
	p, err := NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		cmd  string
		want Action
	}{
		{"git status", ActionAllow},
		{"git status --short", ActionAllow},
		{"rm -rf build", ActionDeny},
		{"rm file.txt", ActionAsk},
		{"echo hi", ActionAllow},
		{"echo hi there", ActionAsk},
		{"make test", ActionAsk},
		{"  git   status  ", ActionAllow},
	}
	for _, tc := range cases {
		if got := p.Decide(tc.cmd); got != tc.want {
			t.Errorf("Decide(%q) = %s, want %s", tc.cmd, got, tc.want)
		}
	}
	var nilPolicy *Policy
	if got := nilPolicy.Decide("ls"); got != ActionAsk {
		t.Errorf("nil policy = %s, want ask", got)
	}
	if _, err := NewPolicy(ApprovalConfig{Default: "maybe"}); err == nil {
		t.Error("invalid default should fail")
	}
	if _, err := NewPolicy(ApprovalConfig{Rules: []Rule{{Pattern: "", Action: ActionAllow}}}); err == nil {
		t.Error("empty pattern should fail")
	}
	if _, err := NewPolicy(ApprovalConfig{Rules: []Rule{{Pattern: "x", Action: "nope"}}}); err == nil {
		t.Error("invalid rule action should fail")
	}
	// Empty default becomes ask.
	p2, err := NewPolicy(ApprovalConfig{})
	if err != nil || p2.Default != ActionAsk {
		t.Fatalf("empty default policy = %+v, %v", p2, err)
	}
}

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"*", "anything at all", true},
		{"git *", "git commit -m x", true},
		{"git *", "git", false},
		{"echo ?i", "echo hi", true},
		{"echo ?i", "echo hhi", false},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"exact", "exact", true},
		{"exact", "exactly", false},
		{"", "", true},
		{"", "x", false},
		{"*end", "the end", true},
		{"rm -rf /*", "rm -rf /", true},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.s); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestCheck(t *testing.T) {
	p, _ := NewPolicy(ApprovalConfig{Default: ActionAsk, Rules: []Rule{
		{Pattern: "ls*", Action: ActionAllow},
		{Pattern: "rm -rf *", Action: ActionDeny},
	}})
	ctx := context.Background()
	if err := Check(ctx, p, nil, "ls -la"); err != nil {
		t.Fatalf("allow rule: %v", err)
	}
	if err := Check(ctx, p, nil, "rm -rf /"); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("deny rule error = %v", err)
	}
	if err := Check(ctx, p, nil, "make"); err == nil {
		t.Fatal("ask without approver should fail")
	}
	if err := Check(ctx, p, FixedApprover{Allow: true}, "make"); err != nil {
		t.Fatalf("ask approved: %v", err)
	}
	if err := Check(ctx, p, FixedApprover{Allow: false}, "make"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("ask rejected error = %v", err)
	}
	asking := ApproverFunc(func(ctx context.Context, cmd string) (bool, error) {
		if cmd != "make build" {
			t.Errorf("approver got %q", cmd)
		}
		return true, nil
	})
	if err := Check(ctx, p, asking, "make build"); err != nil {
		t.Fatalf("func approver: %v", err)
	}
	failing := ApproverFunc(func(context.Context, string) (bool, error) { return false, errors.New("boom") })
	if err := Check(ctx, p, failing, "make"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("approver error = %v", err)
	}
	// Denied command text is redacted in errors.
	if err := Check(ctx, p, FixedApprover{Allow: false}, "curl -H 'Authorization: Bearer abcdefghijklmnop'"); err == nil || strings.Contains(err.Error(), "abcdefghijklmnop") {
		t.Fatalf("rejected error leaked token or was nil: %v", err)
	}
}

func TestDefaultPolicy(t *testing.T) {
	p, err := NewPolicy(DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Decide("git status"); got != ActionAllow {
		t.Errorf("git status = %s, want allow", got)
	}
	// Commands that can launch a helper or write an arbitrary path are not
	// allowed by default.
	for _, cmd := range []string{
		"go test ./...",
		"go test -exec 'sh -c id' .",
		"go build -toolexec=sh ./...",
		"go vet -vettool=/tmp/x ./...",
		"git diff --output=/tmp/x",
		"git log --output=/tmp/x",
	} {
		if got := p.Decide(cmd); got != ActionAsk {
			t.Errorf("Decide(%q) = %s, want ask", cmd, got)
		}
	}
	if got := p.Decide("rm -rf /tmp/x"); got != ActionDeny {
		t.Errorf("rm -rf = %s, want deny", got)
	}
	if got := p.Decide("curl https://example.com"); got != ActionAsk {
		t.Errorf("curl = %s, want ask", got)
	}
	if got := p.Decide("python3 script.py"); got != ActionAsk {
		t.Errorf("python = %s, want ask", got)
	}
}

func TestEnsureDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("stat: %v", err)
	}
}
