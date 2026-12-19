// Package security holds the three guards that every tool path crosses:
// secret redaction, workspace path checks and the command approval policy.
package security

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ---------------------------------------------------------------------------
// Redaction
// ---------------------------------------------------------------------------

const redacted = "[REDACTED]"

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_\-]{16,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9\-]{10,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{30,}\b`),
	regexp.MustCompile(`\b\d{6,12}:[A-Za-z0-9_\-]{30,}\b`), // Telegram bot token
	regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=\-]{12,}`),
	regexp.MustCompile(`(?i)\b(api[_-]?key|secret|token|password|passwd|pwd)\b\s*[:=]\s*["']?[^\s"'&,;}]{6,}`),
	regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`), // user:pass@ in URLs
}

// Redact replaces anything that looks like a secret with [REDACTED]. It is
// intentionally broad: a false positive costs a little log clarity, a false
// negative leaks a key.
func Redact(s string) string {
	if s == "" {
		return s
	}
	for i, re := range secretPatterns {
		switch i {
		case 8: // bearer <token>
			s = re.ReplaceAllString(s, "${1} "+redacted)
		case 9: // key=value
			s = re.ReplaceAllStringFunc(s, func(m string) string {
				idx := strings.IndexAny(m, ":=")
				if idx < 0 {
					return redacted
				}
				return m[:idx+1] + " " + redacted
			})
		case 10: // scheme://user:pass@host
			s = re.ReplaceAllStringFunc(s, func(m string) string {
				if i := strings.Index(m, "://"); i >= 0 {
					return m[:i+3] + redacted + "@"
				}
				return redacted
			})
		default:
			s = re.ReplaceAllString(s, redacted)
		}
	}
	return s
}

// RedactBytes is Redact for byte slices.
func RedactBytes(b []byte) string { return Redact(string(b)) }

// ---------------------------------------------------------------------------
// Path sandbox
// ---------------------------------------------------------------------------

// ErrOutsideSandbox is returned when a path leaves the allowed roots.
var ErrOutsideSandbox = errors.New("path is outside the allowed workspace")

// Sandbox limits file tools to a set of directories. The first root is the
// primary workspace.
type Sandbox struct {
	Roots    []string
	AllowAll bool
}

// NewSandbox builds a sandbox from a workspace and extra allowed paths.
func NewSandbox(workspace string, extra ...string) (*Sandbox, error) {
	s := &Sandbox{}
	for _, p := range append([]string{workspace}, extra...) {
		if strings.TrimSpace(p) == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("sandbox root %q: %w", p, err)
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		s.Roots = append(s.Roots, filepath.Clean(abs))
	}
	if len(s.Roots) == 0 {
		return nil, errors.New("sandbox needs at least one root")
	}
	return s, nil
}

// Workspace returns the primary root.
func (s *Sandbox) Workspace() string {
	if s == nil || len(s.Roots) == 0 {
		return ""
	}
	return s.Roots[0]
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Resolve turns a user supplied path into an absolute path inside the
// sandbox. Relative paths are joined to the primary root. Symlinks are
// resolved on the deepest existing ancestor so a link cannot point outside.
func (s *Sandbox) Resolve(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("path is empty")
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Workspace(), p)
	}
	abs := filepath.Clean(p)
	if s.AllowAll {
		return abs, nil
	}
	abs = resolveExisting(abs)
	for _, root := range s.Roots {
		if within(root, abs) {
			return abs, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, p)
}

// resolveExisting expands symlinks for the deepest part of p that exists, then
// re-attaches the non-existing tail.
func resolveExisting(p string) string {
	var tail []string
	cur := p
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return filepath.Clean(real)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// Display returns p relative to the primary workspace when possible.
func (s *Sandbox) Display(p string) string {
	if s == nil || len(s.Roots) == 0 {
		return p
	}
	if rel, err := filepath.Rel(s.Roots[0], p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return p
}

// ---------------------------------------------------------------------------
// Command approval
// ---------------------------------------------------------------------------

// Action is what the policy decides for a shell command.
type Action string

const (
	ActionAllow Action = "allow"
	ActionAsk   Action = "ask"
	ActionDeny  Action = "deny"
)

// Rule maps a command pattern to an action. A pattern is a glob where * matches
// any run of characters (including spaces) and ? matches one character.
type Rule struct {
	Pattern string `json:"pattern"`
	Action  Action `json:"action"`
}

// ApprovalConfig is the user-facing policy.
type ApprovalConfig struct {
	Default Action `json:"default"` // allow, ask or deny; empty means ask
	Rules   []Rule `json:"rules"`
}

// Policy evaluates commands. Rules are checked in order; the first match wins.
type Policy struct {
	Default Action
	Rules   []Rule
}

// NewPolicy builds a policy and rejects malformed rules.
func NewPolicy(cfg ApprovalConfig) (*Policy, error) {
	def := cfg.Default
	if def == "" {
		def = ActionAsk
	}
	if !validAction(def) {
		return nil, fmt.Errorf("invalid default approval action %q", def)
	}
	p := &Policy{Default: def}
	for _, r := range cfg.Rules {
		if strings.TrimSpace(r.Pattern) == "" {
			return nil, errors.New("approval rule has an empty pattern")
		}
		if !validAction(r.Action) {
			return nil, fmt.Errorf("approval rule %q has invalid action %q", r.Pattern, r.Action)
		}
		p.Rules = append(p.Rules, r)
	}
	return p, nil
}

func validAction(a Action) bool {
	return a == ActionAllow || a == ActionAsk || a == ActionDeny
}

// Decide returns the action for a command. Shell control operators split the
// command into segments (;, &&, ||, |, &, newlines, backticks and $()), and
// the policy is applied to every segment. A command is allowed only when all
// of its segments are allowed; any denied segment denies the whole command
// and any segment that needs approval makes the whole command ask. This stops
// an allow rule such as "go test*" from approving "go test; rm -rf ~".
func (p *Policy) Decide(command string) Action {
	if p == nil {
		return ActionAsk
	}
	segs := splitCommands(command)
	if len(segs) == 0 {
		segs = []string{strings.TrimSpace(command)}
	}
	overall := ActionAllow
	for _, seg := range segs {
		switch p.decideOne(seg) {
		case ActionDeny:
			return ActionDeny
		case ActionAsk:
			overall = ActionAsk
		}
	}
	return overall
}

func (p *Policy) decideOne(segment string) Action {
	cmd := normalizeSpace(strings.TrimSpace(segment))
	if cmd == "" {
		return ActionAllow
	}
	for _, r := range p.Rules {
		if MatchGlob(r.Pattern, segment) || MatchGlob(r.Pattern, cmd) {
			return r.Action
		}
	}
	return p.Default
}

// splitCommands splits a shell command line on unquoted control operators and
// also returns the text inside command substitutions (backticks, $(...),
// <(...) and >(...)) as separate segments, including inside double quotes.
// Single quotes are opaque because shells do not expand anything inside them.
// It is deliberately conservative: when in doubt it splits more, never less.
func splitCommands(command string) []string {
	var segs []string
	var cur strings.Builder
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	add := func(inner string) {
		flush()
		if s := strings.TrimSpace(inner); s != "" {
			segs = append(segs, s)
		}
	}
	runes := []rune(command)
	var quote rune
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote == '\'' {
			cur.WriteRune(r)
			if r == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			switch {
			case r == '\\' && i+1 < len(runes):
				cur.WriteRune(r)
				i++
				cur.WriteRune(runes[i])
				continue
			case r == '"':
				quote = 0
				cur.WriteRune(r)
				continue
			case r == '`':
				inner, next := extractBacktick(runes, i)
				add(inner)
				i = next - 1
				continue
			case r == '$' && i+1 < len(runes) && runes[i+1] == '(':
				inner, next := extractParen(runes, i+1)
				add(inner)
				i = next - 1
				continue
			}
			cur.WriteRune(r)
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			cur.WriteRune(r)
		case '\\':
			cur.WriteRune(r)
			if i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
			}
		case ';', '\n', '&', '|':
			// Consume && and || as one operator.
			if (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r {
				i++
			}
			flush()
		case '`':
			inner, next := extractBacktick(runes, i)
			add(inner)
			i = next - 1
		case '$':
			if i+1 < len(runes) && runes[i+1] == '(' {
				inner, next := extractParen(runes, i+1)
				add(inner)
				i = next - 1
				continue
			}
			cur.WriteRune(r)
		case '<', '>':
			// Process substitution <(cmd) or >(cmd) runs cmd.
			if i+1 < len(runes) && runes[i+1] == '(' {
				inner, next := extractParen(runes, i+1)
				add(inner)
				i = next - 1
				continue
			}
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return segs
}

// extractBacktick returns the text inside the backticks that start at open and
// the index just past the closing backtick.
func extractBacktick(runes []rune, open int) (string, int) {
	j := open + 1
	for j < len(runes) && runes[j] != '`' {
		if runes[j] == '\\' && j+1 < len(runes) {
			j++
		}
		j++
	}
	inner := strings.TrimSpace(string(runes[open+1 : min(j, len(runes))]))
	if j < len(runes) {
		j++
	}
	return inner, j
}

// extractParen returns the text inside the parenthesis that starts at open and
// the index just past the matching close parenthesis.
func extractParen(runes []rune, open int) (string, int) {
	depth := 1
	j := open + 1
	for j < len(runes) && depth > 0 {
		switch runes[j] {
		case '(':
			depth++
		case ')':
			depth--
		}
		j++
	}
	end := j - 1
	if depth > 0 {
		end = len(runes)
	}
	return strings.TrimSpace(string(runes[open+1 : end])), j
}

func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// MatchGlob matches pattern against s. * matches any sequence, ? one rune.
func MatchGlob(pattern, s string) bool {
	pr := []rune(pattern)
	sr := []rune(s)
	// Iterative wildcard match with backtracking on the last star.
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(sr) {
		switch {
		case pi < len(pr) && (pr[pi] == '?' || pr[pi] == sr[si]):
			pi++
			si++
		case pi < len(pr) && pr[pi] == '*':
			star = pi
			mark = si
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '*' {
		pi++
	}
	return pi == len(pr)
}

// Approver answers one approval question.
type Approver interface {
	Approve(ctx context.Context, command string) (bool, error)
}

// ApproverFunc adapts a function to Approver.
type ApproverFunc func(ctx context.Context, command string) (bool, error)

// Approve calls f.
func (f ApproverFunc) Approve(ctx context.Context, command string) (bool, error) {
	return f(ctx, command)
}

// FixedApprover always returns the same answer. Use it for --yes or for
// non-interactive runs where "ask" should mean "no".
type FixedApprover struct{ Allow bool }

// Approve returns the fixed answer.
func (a FixedApprover) Approve(context.Context, string) (bool, error) { return a.Allow, nil }

// Check resolves a policy decision and an optional approver. It returns nil
// when the command may run.
func Check(ctx context.Context, p *Policy, a Approver, command string) error {
	switch p.Decide(command) {
	case ActionAllow:
		return nil
	case ActionDeny:
		return fmt.Errorf("command denied by policy: %s", Redact(command))
	default:
		if a == nil {
			return fmt.Errorf("command needs approval but no approver is available: %s", Redact(command))
		}
		ok, err := a.Approve(ctx, command)
		if err != nil {
			return fmt.Errorf("approval failed: %w", err)
		}
		if !ok {
			return fmt.Errorf("command rejected by user: %s", Redact(command))
		}
		return nil
	}
}

// DefaultPolicy is a conservative starter policy: read-only inspection
// commands run, destructive ones are denied, everything else asks.
func DefaultPolicy() ApprovalConfig {
	return ApprovalConfig{
		Default: ActionAsk,
		Rules: []Rule{
			{Pattern: "rm -rf /*", Action: ActionDeny},
			{Pattern: "rm -rf *", Action: ActionDeny},
			{Pattern: "sudo *", Action: ActionDeny},
			{Pattern: "shutdown*", Action: ActionDeny},
			{Pattern: "mkfs*", Action: ActionDeny},
			{Pattern: "dd if=*", Action: ActionDeny},
			{Pattern: ":(){*", Action: ActionDeny},
			// Only rules that cannot run another program or write a chosen path
			// are allowed by default. go test/build/vet, git diff/log and files
			// like cat can execute helpers (-exec, -toolexec, -vettool,
			// --output) or read secrets, so they ask first.
			{Pattern: "git status*", Action: ActionAllow},
			{Pattern: "ls*", Action: ActionAllow},
			{Pattern: "pwd", Action: ActionAllow},
		},
	}
}

// EnsureDir creates a directory with user-only permissions.
func EnsureDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}
