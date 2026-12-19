package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/auzzybuilds/trellis/internal/config"
)

type call struct {
	name    string
	args    []string
	env     []string
	timeout time.Duration
}

type fakeRunner struct {
	calls  []call
	result Result
	err    error
}

func (f *fakeRunner) Run(ctx context.Context, name string, args []string, env []string, timeout time.Duration) (Result, error) {
	f.calls = append(f.calls, call{name: name, args: append([]string(nil), args...), env: env, timeout: timeout})
	return f.result, f.err
}

func TestFilterEnv(t *testing.T) {
	environ := []string{"PATH=/usr/bin", "HOME=/home/u", "AWS_SECRET_ACCESS_KEY=nope", "OPENAI_API_KEY=sk-x", "TRELLIS_TOKEN=tok", "GOOD=yes", "malformed", "=emptykey"}
	got := FilterEnv(environ, []string{"GOOD", "path"})
	if runtime.GOOS == "windows" {
		t.Skip("case handling differs on windows")
	}
	if len(got) != 1 || got[0] != "GOOD=yes" {
		t.Fatalf("custom allow = %v", got)
	}
	got = FilterEnv(environ, nil)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "HOME=/home/u") {
		t.Errorf("default allow missing basics: %v", got)
	}
	for _, secret := range []string{"AWS_SECRET", "OPENAI_API_KEY", "TRELLIS_TOKEN", "malformed", "emptykey"} {
		if strings.Contains(joined, secret) {
			t.Errorf("secret %q leaked: %v", secret, got)
		}
	}
	if got := FilterEnv(environ, []string{"UNSET"}); len(got) != 0 {
		t.Errorf("unset allow = %v", got)
	}
	if got := FilterEnv(nil, []string{"A"}); len(got) != 0 {
		t.Errorf("nil environ = %v", got)
	}
}

func TestLocalRun(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker.txt")
	l := &Local{EnvAllow: []string{"PATH", "TRELLIS_TEST_VAR", "SystemRoot", "COMSPEC", "PATHEXT", "TEMP", "TMP"}, Environ: func() []string {
		return append(os.Environ(), "TRELLIS_TEST_VAR=visible", "TRELLIS_TEST_SECRET=hidden")
	}}
	if l.Name() != "local" {
		t.Errorf("Name = %q", l.Name())
	}
	ctx := context.Background()
	echo := "echo hello"
	if runtime.GOOS != "windows" {
		echo = "echo hello && echo $TRELLIS_TEST_VAR && echo $TRELLIS_TEST_SECRET"
	}
	res, err := l.Run(ctx, Request{Command: echo, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "hello") {
		t.Errorf("stdout = %q", res.Stdout)
	}
	if runtime.GOOS != "windows" {
		if !strings.Contains(res.Stdout, "visible") {
			t.Errorf("allowed env var missing: %q", res.Stdout)
		}
		if strings.Contains(res.Stdout, "hidden") {
			t.Errorf("secret env var leaked: %q", res.Stdout)
		}
		// Working directory is respected.
		if _, err := l.Run(ctx, Request{Command: "pwd", Dir: dir}); err != nil {
			t.Fatal(err)
		}
		res, _ = l.Run(ctx, Request{Command: "pwd", Dir: dir})
		if strings.TrimSpace(res.Stdout) != dir {
			t.Errorf("pwd = %q, want %q", strings.TrimSpace(res.Stdout), dir)
		}
		// Create a file in the working directory.
		if _, err := l.Run(ctx, Request{Command: "printf x > marker.txt", Dir: dir}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("marker not created in working dir: %v", err)
		}
	}
	// Non-zero exit is a result, not an error.
	res, err = l.Run(ctx, Request{Command: "exit 3", Dir: dir})
	if err != nil {
		t.Fatalf("exit 3 returned error: %v", err)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}
	// Stderr is captured.
	stderrCmd := "echo oops 1>&2"
	res, err = l.Run(ctx, Request{Command: stderrCmd, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stderr, "oops") {
		t.Errorf("stderr = %q", res.Stderr)
	}
}

func TestLocalTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the unix sleep command")
	}
	l := &Local{Timeout: 5 * time.Second}
	start := time.Now()
	_, err := l.Run(context.Background(), Request{Command: "sleep 3", Timeout: 120 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout did not stop the command")
	}
	// Cancelling the context stops the command too.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	if _, err := l.Run(ctx, Request{Command: "sleep 3"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want context.Canceled", err)
	}
}

func TestLocalDefaultEnvFiltersSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
	t.Setenv("TRELLIS_LEAK_CHECK", "topsecret")
	l := &Local{}
	res, err := l.Run(context.Background(), Request{Command: "echo [$TRELLIS_LEAK_CHECK]"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "topsecret") {
		t.Errorf("parent secret leaked into command env: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "[]") {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{limit: 5}
	n, err := b.Write([]byte("hello world"))
	if err != nil || n != 11 {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if b.String() != "hello\n...(output truncated)\n" {
		t.Errorf("String = %q", b.String())
	}
	b2 := &limitedBuffer{limit: 5}
	b2.Write([]byte("hi"))
	b2.Write([]byte("!"))
	if b2.String() != "hi!" {
		t.Errorf("small write = %q", b2.String())
	}
	b3 := &limitedBuffer{limit: 0}
	b3.Write([]byte("dropped"))
	if b3.String() != "" {
		t.Errorf("zero limit = %q", b3.String())
	}
}

func TestDockerContainerDir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "app", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Docker{Workspace: root}
	cases := []struct {
		dir     string
		want    string
		wantErr bool
	}{
		{"", "/workspace", false},
		{root, "/workspace", false},
		{sub, "/workspace/app/sub", false},
		{filepath.Join(root, "app", "..", "app"), "/workspace/app", false},
		{filepath.Dir(root), "", true},
		{filepath.Join(root, "..", "elsewhere"), "", true},
	}
	for _, tc := range cases {
		got, err := d.ContainerDir(tc.dir)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ContainerDir(%q) = %q, want error", tc.dir, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ContainerDir(%q) = %q, %v; want %q", tc.dir, got, err, tc.want)
		}
	}
	empty := &Docker{}
	if got, err := empty.ContainerDir("/anywhere"); err != nil || got != "/workspace" {
		t.Errorf("no workspace ContainerDir = %q, %v", got, err)
	}
}

func TestDockerBuildArgs(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "proj")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Docker{
		Workspace: root, Image: "golang:1.22", CPUs: "1.5", Memory: "512m",
		EnvAllow: []string{"PATH", "MY_VAR"},
		Environ:  func() []string { return []string{"PATH=/usr/bin", "MY_VAR=a b", "SECRET=nope"} },
	}
	if d.Name() != "docker" {
		t.Errorf("Name = %q", d.Name())
	}
	args, err := d.BuildArgs(Request{Command: "go test ./...", Dir: sub})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "|")
	for _, want := range []string{
		"run|--rm|-i", "--network|none", "--cpus|1.5", "--memory|512m",
		"-v|" + root + ":/workspace:rw", "-w|/workspace/proj",
		"-e|PATH=/usr/bin", "-e|MY_VAR=a b", "golang:1.22|sh|-lc|go test ./...",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "SECRET") {
		t.Errorf("secret env leaked into docker args: %s", joined)
	}
	if strings.Contains(joined, "--network|none|--network") {
		t.Errorf("duplicate network flag: %s", joined)
	}
	// Custom network, no optional limits.
	d2 := &Docker{Workspace: root, Image: "alpine", Network: "bridge"}
	args2, err := d2.BuildArgs(Request{Command: "ls"})
	if err != nil {
		t.Fatal(err)
	}
	j2 := strings.Join(args2, "|")
	if !strings.Contains(j2, "--network|bridge") || strings.Contains(j2, "--cpus") || strings.Contains(j2, "--memory") {
		t.Errorf("custom network args = %s", j2)
	}
	// Missing image and outside dir fail.
	if _, err := (&Docker{Workspace: root}).BuildArgs(Request{Command: "ls"}); err == nil {
		t.Error("missing image should fail")
	}
	if _, err := d.BuildArgs(Request{Command: "ls", Dir: filepath.Dir(root)}); err == nil {
		t.Error("dir outside the workspace should fail")
	}
}

func TestDockerRunWithFakeRunner(t *testing.T) {
	root := t.TempDir()
	runner := &fakeRunner{result: Result{Stdout: "ok\n"}}
	d := &Docker{Workspace: root, Image: "alpine", Runner: runner, Timeout: 7 * time.Second}
	res, err := d.Run(context.Background(), Request{Command: "echo ok"})
	if err != nil || res.Stdout != "ok\n" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
	c := runner.calls[0]
	if c.name != "docker" || c.args[0] != "run" || c.timeout != 7*time.Second {
		t.Errorf("runner call = %+v", c)
	}
	if c.env != nil {
		t.Errorf("docker runner should use nil env, got %v", c.env)
	}
	// A request timeout overrides the backend default.
	_, _ = d.Run(context.Background(), Request{Command: "echo ok", Timeout: 2 * time.Second})
	if runner.calls[1].timeout != 2*time.Second {
		t.Errorf("request timeout = %v", runner.calls[1].timeout)
	}
	// Deadline errors become ErrTimeout.
	timeoutRunner := &fakeRunner{err: context.DeadlineExceeded}
	d.Runner = timeoutRunner
	if _, err := d.Run(context.Background(), Request{Command: "sleep 1"}); !errors.Is(err, ErrTimeout) {
		t.Errorf("timeout mapping = %v", err)
	}
	// Other runner errors pass through.
	boom := errors.New("docker not found")
	d.Runner = &fakeRunner{err: boom}
	if _, err := d.Run(context.Background(), Request{Command: "ls"}); !errors.Is(err, boom) {
		t.Errorf("runner error = %v", err)
	}
	// Build errors stop before the runner is called.
	d.Image = ""
	if _, err := d.Run(context.Background(), Request{Command: "ls"}); err == nil {
		t.Error("missing image Run should fail")
	}
}

func TestDockerRealIntegration(t *testing.T) {
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		t.Skip("docker is not available on this machine")
	}
	if _, err := (&ExecRunner{}).Run(context.Background(), "docker", []string{"version"}, nil, 10*time.Second); err != nil {
		t.Skipf("docker is not usable: %v", err)
	}
	root := t.TempDir()
	d := &Docker{Workspace: root, Image: "alpine:3.20"}
	res, err := d.Run(context.Background(), Request{Command: "echo container-ok", Timeout: 60 * time.Second})
	if err != nil || !strings.Contains(res.Stdout, "container-ok") {
		t.Fatalf("docker integration run = %+v, %v", res, err)
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"simple":        "'simple'",
		"with space":    "'with space'",
		"it's":          `'it'\''s'`,
		"$HOME `cmd` !": "'$HOME `cmd` !'",
		"":              "''",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSSHBuildArgs(t *testing.T) {
	if _, err := (&SSH{}).BuildArgs(Request{Command: "ls"}); err == nil {
		t.Fatal("missing host should fail")
	}
	s := &SSH{
		Host: "dev.example", User: "auzzy", Port: 2222, KeyFile: "/keys/id_ed25519",
		RemoteDir: "/srv/project dir", EnvAllow: []string{"LANG", "SPECIAL"},
		Environ: func() []string { return []string{"LANG=C.UTF-8", "SPECIAL=it's here", "TOKEN=secret"} },
	}
	if s.Name() != "ssh" {
		t.Errorf("Name = %q", s.Name())
	}
	args, err := s.BuildArgs(Request{Command: "echo 'hello world'"})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) == 0 {
		t.Fatal("no args")
	}
	joined := strings.Join(args, "|")
	for _, want := range []string{
		"-o|BatchMode=yes", "-o|StrictHostKeyChecking=accept-new", "-p|2222", "-i|/keys/id_ed25519",
		"auzzy@dev.example|",
		"cd -- '/srv/project dir' && ",
		"env 'LANG=C.UTF-8' 'SPECIAL=it'\\''s here' /bin/sh -lc 'echo '\\''hello world'\\'''",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("ssh args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "TOKEN") || strings.Contains(joined, "secret") {
		t.Errorf("secret env leaked into ssh args: %s", joined)
	}
	// Defaults: no user, port 22, no key, no remote dir, no env forwarded.
	s2 := &SSH{Host: "box", Environ: func() []string { return []string{"PATH=/usr/bin"} }, EnvAllow: []string{"NONE"}}
	args2, err := s2.BuildArgs(Request{Command: "uptime"})
	if err != nil {
		t.Fatal(err)
	}
	j2 := strings.Join(args2, " ")
	if !strings.Contains(j2, "-p 22") || strings.Contains(j2, "-i ") || !strings.HasSuffix(j2, "box /bin/sh -lc 'uptime'") {
		t.Errorf("default ssh args = %s", j2)
	}
	if strings.Contains(j2, "cd --") || strings.Contains(j2, "env ") {
		t.Errorf("unexpected remote wrapper: %s", j2)
	}
}

func TestSSHRunWithFakeRunner(t *testing.T) {
	runner := &fakeRunner{result: Result{Stdout: "up 3 days\n"}}
	s := &SSH{Host: "box", Runner: runner}
	res, err := s.Run(context.Background(), Request{Command: "uptime"})
	if err != nil || res.Stdout != "up 3 days\n" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	if len(runner.calls) != 1 || runner.calls[0].name != "ssh" {
		t.Fatalf("runner calls = %+v", runner.calls)
	}
	if runner.calls[0].timeout != 120*time.Second {
		t.Errorf("default timeout = %v", runner.calls[0].timeout)
	}
	s.Runner = &fakeRunner{err: context.DeadlineExceeded}
	if _, err := s.Run(context.Background(), Request{Command: "uptime"}); !errors.Is(err, ErrTimeout) {
		t.Errorf("timeout mapping = %v", err)
	}
	// Build error stops before the runner.
	s.Host = ""
	if _, err := s.Run(context.Background(), Request{Command: "uptime"}); err == nil {
		t.Error("missing host Run should fail")
	}
}

func TestSSHRealIntegration(t *testing.T) {
	host := os.Getenv("TRELLIS_TEST_SSH_HOST")
	if host == "" {
		t.Skip("set TRELLIS_TEST_SSH_HOST to run the real ssh integration test")
	}
	s := &SSH{Host: host, User: os.Getenv("TRELLIS_TEST_SSH_USER")}
	res, err := s.Run(context.Background(), Request{Command: "echo ssh-ok", Timeout: 20 * time.Second})
	if err != nil || !strings.Contains(res.Stdout, "ssh-ok") {
		t.Fatalf("ssh integration run = %+v, %v", res, err)
	}
}

func TestNewBackend(t *testing.T) {
	b, err := New(config.BackendConfig{}, "/tmp/proj")
	if err != nil || b.Name() != "local" {
		t.Fatalf("default = %v, %v", b, err)
	}
	b, err = New(config.BackendConfig{Type: "docker", TimeoutSeconds: 30, Docker: config.DockerConfig{Image: "alpine", Network: "none", CPUs: "2", Memory: "1g"}}, "/tmp/proj")
	if err != nil {
		t.Fatal(err)
	}
	d, ok := b.(*Docker)
	if !ok || d.Image != "alpine" || d.CPUs != "2" || d.Memory != "1g" || d.Workspace != "/tmp/proj" || d.Timeout != 30*time.Second {
		t.Errorf("docker backend = %#v", b)
	}
	b, err = New(config.BackendConfig{Type: "ssh", SSH: config.SSHConfig{Host: "box", User: "u", Port: 2200, KeyFile: "k", RemoteDir: "/srv"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	s, ok := b.(*SSH)
	if !ok || s.Host != "box" || s.User != "u" || s.Port != 2200 || s.KeyFile != "k" || s.RemoteDir != "/srv" {
		t.Errorf("ssh backend = %#v", b)
	}
	if s.Timeout != 120*time.Second {
		t.Errorf("default ssh timeout = %v", s.Timeout)
	}
	if _, err := New(config.BackendConfig{Type: "firecracker"}, ""); err == nil {
		t.Error("unknown backend should fail")
	}
}
