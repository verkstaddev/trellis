// Package backend decides where shell commands run: on this machine, inside
// Docker, or over SSH. Every backend applies an env allowlist so secrets from
// the parent process do not leak into tool commands.
package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/verkstaddev/trellis/internal/config"
)

// MaxOutput is the most output a backend keeps for one stream.
const MaxOutput = 256 << 10

// ErrTimeout is returned when a command runs past its timeout.
var ErrTimeout = errors.New("command timed out")

// Request is one shell command.
type Request struct {
	Command string
	Dir     string
	Timeout time.Duration
}

// Result is the captured output of a command. A non-zero ExitCode is not an
// error; Err is only set when the command could not run or timed out.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Backend runs shell commands.
type Backend interface {
	Name() string
	Run(ctx context.Context, req Request) (Result, error)
}

// CommandRunner runs an external program. Docker and SSH backends build an
// argv and hand it to a Runner, which makes them testable without Docker or
// SSH being installed.
type CommandRunner interface {
	Run(ctx context.Context, name string, args []string, env []string, timeout time.Duration) (Result, error)
}

// ExecRunner is the real CommandRunner based on os/exec.
type ExecRunner struct{}

// Run executes name with args. A nil env means the current process
// environment; a non-nil env replaces it completely.
func (ExecRunner) Run(ctx context.Context, name string, args []string, env []string, timeout time.Duration) (Result, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr limitedBuffer
	stdout.limit = MaxOutput
	stderr.limit = MaxOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if runErr == nil {
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		if ctx.Err() == context.DeadlineExceeded {
			return res, ErrTimeout
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return res, ErrTimeout
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, fmt.Errorf("run %s: %w", name, runErr)
}

// limitedBuffer keeps at most limit bytes and notes truncation.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if b.limit <= 0 {
		return orig, nil
	}
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return orig, nil
	}
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
		return orig, nil
	}
	b.buf.Write(p)
	return orig, nil
}

func (b *limitedBuffer) String() string {
	s := b.buf.String()
	if b.truncated {
		s += "\n...(output truncated)\n"
	}
	return s
}

// DefaultEnvAllow is the minimal set of environment variables passed to
// tool commands when the config does not list its own.
var DefaultEnvAllow = []string{
	"PATH", "HOME", "LANG", "LC_ALL", "TERM", "TMPDIR", "USER", "LOGNAME", "SHELL",
	"SystemRoot", "PATHEXT", "COMSPEC", "USERPROFILE", "TEMP", "TMP", "GOPATH", "GOMODCACHE", "GOCACHE",
}

// FilterEnv returns "KEY=VALUE" entries from environ for keys in allow. On
// Windows key matching is case-insensitive.
func FilterEnv(environ []string, allow []string) []string {
	if len(allow) == 0 {
		allow = DefaultEnvAllow
	}
	want := map[string]bool{}
	for _, k := range allow {
		k = strings.TrimSpace(k)
		if k != "" {
			want[k] = true
			if runtime.GOOS == "windows" {
				want[strings.ToUpper(k)] = true
			}
		}
	}
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		key := k
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if want[k] || want[key] {
			out = append(out, kv)
		}
	}
	return out
}

func timeoutOrDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// ---------------------------------------------------------------------------
// Local
// ---------------------------------------------------------------------------

// Local runs commands on this machine with a filtered environment.
type Local struct {
	EnvAllow []string
	Timeout  time.Duration
	Environ  func() []string // tests can inject a fake environment
}

// Name returns "local".
func (l *Local) Name() string { return "local" }

// Run executes the command with the system shell.
func (l *Local) Run(ctx context.Context, req Request) (Result, error) {
	to := timeoutOrDefault(req.Timeout, timeoutOrDefault(l.Timeout, 120*time.Second))
	cctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(cctx, "cmd", "/C", req.Command)
	} else {
		cmd = exec.CommandContext(cctx, "/bin/sh", "-c", req.Command)
	}
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	environ := os.Environ
	if l.Environ != nil {
		environ = l.Environ
	}
	cmd.Env = FilterEnv(environ(), l.EnvAllow)
	configureProcessGroup(cmd)
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = MaxOutput, MaxOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		if cctx.Err() == context.DeadlineExceeded {
			return res, ErrTimeout
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, nil
	}
	if cctx.Err() == context.DeadlineExceeded {
		return res, ErrTimeout
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, fmt.Errorf("run command: %w", err)
}

// ---------------------------------------------------------------------------
// Docker
// ---------------------------------------------------------------------------

// Docker runs commands in a throwaway container through an injected runner.
type Docker struct {
	Workspace string
	Image     string
	Network   string
	CPUs      string
	Memory    string
	EnvAllow  []string
	Timeout   time.Duration
	Runner    CommandRunner
	Environ   func() []string
}

// Name returns "docker".
func (d *Docker) Name() string { return "docker" }

// ContainerDir maps a host directory inside the workspace to a container path.
func (d *Docker) ContainerDir(hostDir string) (string, error) {
	if strings.TrimSpace(d.Workspace) == "" {
		return "/workspace", nil
	}
	root, err := filepath.Abs(d.Workspace)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	if strings.TrimSpace(hostDir) == "" {
		return "/workspace", nil
	}
	abs, err := filepath.Abs(hostDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("docker backend: directory %s is outside the workspace", hostDir)
	}
	if rel == "." {
		return "/workspace", nil
	}
	return "/workspace/" + filepath.ToSlash(rel), nil
}

// BuildArgs builds the docker argv for a request. It is exported so tests and
// dry-run displays can show exactly what would run.
func (d *Docker) BuildArgs(req Request) ([]string, error) {
	image := strings.TrimSpace(d.Image)
	if image == "" {
		return nil, errors.New("docker backend: image is not configured")
	}
	root, err := filepath.Abs(d.Workspace)
	if err != nil {
		return nil, err
	}
	workdir, err := d.ContainerDir(req.Dir)
	if err != nil {
		return nil, err
	}
	args := []string{"run", "--rm", "-i"}
	network := d.Network
	if network == "" {
		network = "none"
	}
	args = append(args, "--network", network)
	if d.CPUs != "" {
		args = append(args, "--cpus", d.CPUs)
	}
	if d.Memory != "" {
		args = append(args, "--memory", d.Memory)
	}
	args = append(args, "-v", root+":/workspace:rw", "-w", workdir)
	env := filteredMap(d.Environ, d.EnvAllow)
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, image, "sh", "-lc", req.Command)
	return args, nil
}

// Run builds the docker argv and executes it with the runner.
func (d *Docker) Run(ctx context.Context, req Request) (Result, error) {
	args, err := d.BuildArgs(req)
	if err != nil {
		return Result{}, err
	}
	runner := d.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	to := timeoutOrDefault(req.Timeout, timeoutOrDefault(d.Timeout, 300*time.Second))
	res, err := runner.Run(ctx, "docker", args, nil, to)
	if errors.Is(err, context.DeadlineExceeded) {
		return res, ErrTimeout
	}
	return res, err
}

func filteredMap(environ func() []string, allow []string) []string {
	if environ == nil {
		environ = os.Environ
	}
	return FilterEnv(environ(), allow)
}

// ---------------------------------------------------------------------------
// SSH
// ---------------------------------------------------------------------------

// SSH runs commands on a remote host through the ssh client and an injected
// runner. Only allowlisted env vars are forwarded.
type SSH struct {
	Host      string
	User      string
	Port      int
	KeyFile   string
	RemoteDir string
	EnvAllow  []string
	Timeout   time.Duration
	Runner    CommandRunner
	Environ   func() []string
}

// Name returns "ssh".
func (s *SSH) Name() string { return "ssh" }

// ShellQuote quotes one argument for a POSIX shell.
func ShellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// BuildArgs builds the ssh argv and remote command for a request.
func (s *SSH) BuildArgs(req Request) ([]string, error) {
	if strings.TrimSpace(req.Dir) != "" {
		return nil, errors.New("ssh backend: the dir argument is not supported; use the ssh.remote_dir setting or cd inside the command")
	}
	if strings.TrimSpace(s.Host) == "" {
		return nil, errors.New("ssh backend: host is not configured")
	}
	target := s.Host
	if s.User != "" {
		target = s.User + "@" + s.Host
	}
	args := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	port := s.Port
	if port <= 0 {
		port = 22
	}
	args = append(args, "-p", strconv.Itoa(port))
	if s.KeyFile != "" {
		args = append(args, "-i", s.KeyFile)
	}
	args = append(args, target)
	remote := ""
	if s.RemoteDir != "" {
		remote = "cd -- " + ShellQuote(s.RemoteDir) + " && "
	}
	env := filteredMap(s.Environ, s.EnvAllow)
	if len(env) > 0 {
		parts := make([]string, 0, len(env))
		for _, kv := range env {
			parts = append(parts, ShellQuote(kv))
		}
		remote += "env " + strings.Join(parts, " ") + " "
	}
	remote += "/bin/sh -lc " + ShellQuote(req.Command)
	args = append(args, remote)
	return args, nil
}

// Run builds the ssh argv and executes it with the runner.
func (s *SSH) Run(ctx context.Context, req Request) (Result, error) {
	args, err := s.BuildArgs(req)
	if err != nil {
		return Result{}, err
	}
	runner := s.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	to := timeoutOrDefault(req.Timeout, timeoutOrDefault(s.Timeout, 120*time.Second))
	res, err := runner.Run(ctx, "ssh", args, nil, to)
	if errors.Is(err, context.DeadlineExceeded) {
		return res, ErrTimeout
	}
	return res, err
}

// New builds the configured backend. ProjectDir is the local working root
// used by the Docker bind mount.
func New(cfg config.BackendConfig, projectDir string) (Backend, error) {
	to := time.Duration(cfg.TimeoutSeconds) * time.Second
	if to <= 0 {
		to = 120 * time.Second
	}
	switch cfg.Type {
	case "", "local":
		return &Local{EnvAllow: cfg.EnvAllow, Timeout: to}, nil
	case "docker":
		return &Docker{
			Workspace: projectDir,
			Image:     cfg.Docker.Image,
			Network:   cfg.Docker.Network,
			CPUs:      cfg.Docker.CPUs,
			Memory:    cfg.Docker.Memory,
			EnvAllow:  cfg.EnvAllow,
			Timeout:   to,
		}, nil
	case "ssh":
		return &SSH{
			Host:      cfg.SSH.Host,
			User:      cfg.SSH.User,
			Port:      cfg.SSH.Port,
			KeyFile:   cfg.SSH.KeyFile,
			RemoteDir: cfg.SSH.RemoteDir,
			EnvAllow:  cfg.EnvAllow,
			Timeout:   to,
		}, nil
	default:
		return nil, fmt.Errorf("unknown backend %q", cfg.Type)
	}
}
