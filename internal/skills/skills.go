// Package skills stores reusable procedures as SKILL.md folders in the
// agentskills.io layout: a directory named after the skill with a SKILL.md
// file that has name/description front matter and a Markdown body. Trellis
// adds keyword matching, drafts, version history and feedback-driven updates.
package skills

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

var (
	// ErrNotFound is returned when a skill or draft does not exist.
	ErrNotFound = errors.New("skill not found")
	// ErrInvalid is returned for malformed names, front matter or bodies.
	ErrInvalid = errors.New("invalid skill")
	// ErrNoDraft is returned when a draft does not exist.
	ErrNoDraft = errors.New("skill draft not found")
)

// Skill is one reusable procedure.
type Skill struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Keywords    []string  `json:"keywords,omitempty"`
	Body        string    `json:"body"`
	Version     int       `json:"version"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	// Draft metadata
	Reason string `json:"reason,omitempty"`
}

// nameRE follows the agentskills.io rule: 1-64 lowercase letters, digits and
// single hyphens, with no hyphen at either end.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

// ValidName reports whether name is a safe skill name.
func ValidName(name string) bool {
	if !nameRE.MatchString(name) || strings.Contains(name, "--") {
		return false
	}
	return true
}

// NormalizeName turns free text into a candidate skill name.
func NormalizeName(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-")
	}
	return out
}

// Markdown renders the skill as a SKILL.md document.
func (s Skill) Markdown() string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + s.Name + "\n")
	b.WriteString("description: " + sanitizeOneLine(s.Description) + "\n")
	if len(s.Keywords) > 0 {
		b.WriteString("keywords: " + strings.Join(dedupe(s.Keywords), ", ") + "\n")
	}
	ver := s.Version
	if ver < 1 {
		ver = 1
	}
	b.WriteString("version: " + strconv.Itoa(ver) + "\n")
	if s.Reason != "" {
		b.WriteString("reason: " + sanitizeOneLine(s.Reason) + "\n")
	}
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(s.Body))
	b.WriteString("\n")
	return b.String()
}

func sanitizeOneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range in {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// ParseMarkdown parses a SKILL.md document.
func ParseMarkdown(raw string) (Skill, error) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	var sk Skill
	if !strings.HasPrefix(text, "---\n") {
		return sk, fmt.Errorf("%w: missing front matter (file must start with ---)", ErrInvalid)
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		if strings.HasSuffix(rest, "\n---") {
			end = len(rest) - 4
			rest += "\n"
		} else {
			return sk, fmt.Errorf("%w: front matter is not closed with ---", ErrInvalid)
		}
	}
	header := rest[:end]
	body := strings.TrimSpace(rest[end+5:])
	lines := strings.Split(header, "\n")
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Indented lines and list items belong to a nested value (for example
		// metadata:) or to the previous key; skip them.
		if raw[0] == ' ' || raw[0] == '\t' || strings.HasPrefix(line, "- ") || line == "-" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return sk, fmt.Errorf("%w: bad front matter line %q", ErrInvalid, line)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch v {
		case "|", "|-", "|+", ">", ">-", ">+":
			// YAML block scalar: read the indented lines that follow.
			v, i = parseBlockScalar(lines, i, strings.HasPrefix(v, ">"))
		default:
			v = strings.Trim(v, `"'`)
		}
		switch k {
		case "name":
			sk.Name = v
		case "description":
			sk.Description = v
		case "keywords", "tags":
			if v == "" {
				// YAML list form: collect the "- item" lines below the key.
				var items []string
				for i+1 < len(lines) {
					nxt := strings.TrimSpace(lines[i+1])
					if !strings.HasPrefix(nxt, "- ") {
						break
					}
					items = append(items, strings.TrimSpace(strings.TrimPrefix(nxt, "- ")))
					i++
				}
				v = strings.Join(items, ",")
			}
			sk.Keywords = parseKeywords(v)
		case "version":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return sk, fmt.Errorf("%w: version must be a positive integer", ErrInvalid)
			}
			sk.Version = n
		case "reason":
			sk.Reason = v
		}
	}
	if sk.Version == 0 {
		sk.Version = 1
	}
	sk.Body = body
	if err := Validate(sk); err != nil {
		return sk, err
	}
	return sk, nil
}

// parseBlockScalar reads the indented lines after a "key: |" or "key: >"
// header. It returns the joined text and the index of the last consumed line.
func parseBlockScalar(lines []string, header int, folded bool) (string, int) {
	end := header + 1
	indent := -1
	for end < len(lines) {
		l := lines[end]
		if strings.TrimSpace(l) == "" {
			end++
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " \t"))
		if ind == 0 {
			break
		}
		if indent < 0 || ind < indent {
			indent = ind
		}
		end++
	}
	block := make([]string, 0, end-header-1)
	for _, l := range lines[header+1 : end] {
		if len(l) >= indent && indent > 0 {
			l = l[indent:]
		}
		block = append(block, strings.TrimRight(l, " \t"))
	}
	if folded {
		for j, l := range block {
			block[j] = strings.TrimSpace(l)
		}
		return strings.Join(strings.Fields(strings.Join(block, " ")), " "), end - 1
	}
	return strings.TrimRight(strings.Join(block, "\n"), "\n"), end - 1
}

func parseKeywords(v string) []string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "[")
	v = strings.TrimSuffix(v, "]")
	parts := strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' })
	var out []string
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(strings.Trim(p, `"'`)))
		if p != "" {
			out = append(out, p)
		}
	}
	return dedupe(out)
}

// Validate checks the required fields.
func Validate(s Skill) error {
	if !ValidName(s.Name) {
		return fmt.Errorf("%w: name %q must be 1-64 lowercase letters, digits or single hyphens", ErrInvalid, s.Name)
	}
	if strings.TrimSpace(s.Description) == "" {
		return fmt.Errorf("%w: description is required", ErrInvalid)
	}
	if len(s.Description) > 1024 {
		return fmt.Errorf("%w: description is too long (%d > 1024)", ErrInvalid, len(s.Description))
	}
	if strings.TrimSpace(s.Body) == "" {
		return fmt.Errorf("%w: body is empty", ErrInvalid)
	}
	return nil
}

// VersionInfo describes one saved version.
type VersionInfo struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	Note      string    `json:"note,omitempty"`
}

// Manager owns a skills directory.
type Manager struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

// New creates a Manager for dir. The directory is created on first write.
func New(dir string) *Manager { return &Manager{dir: dir, now: time.Now} }

// SetClock replaces the clock for deterministic tests.
func (m *Manager) SetClock(now func() time.Time) { m.now = now }

// Dir returns the skills directory.
func (m *Manager) Dir() string { return m.dir }

func (m *Manager) skillDir(name string) string { return filepath.Join(m.dir, name) }
func (m *Manager) draftsDir() string           { return filepath.Join(m.dir, ".drafts") }

// List returns all skills sorted by name. Missing directory means none.
func (m *Manager) List() ([]Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Skill
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		sk, err := m.getLocked(e.Name())
		if err != nil {
			continue // skip malformed folders rather than break the list
		}
		out = append(out, *sk)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Problems lists skill folders that exist on disk but could not be loaded, so
// `trellis skills list` can warn about them instead of hiding them silently.
func (m *Manager) Problems() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if !ValidName(e.Name()) {
			out = append(out, fmt.Sprintf("skill folder %q skipped: invalid name", e.Name()))
			continue
		}
		if _, err := m.getLocked(e.Name()); err != nil && !errors.Is(err, ErrNotFound) {
			out = append(out, fmt.Sprintf("skill folder %q skipped: %v", e.Name(), err))
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) getLocked(name string) (*Skill, error) {
	if !ValidName(name) {
		return nil, ErrNotFound
	}
	path := filepath.Join(m.skillDir(name), "SKILL.md")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sk, err := ParseMarkdown(string(raw))
	if err != nil {
		return nil, fmt.Errorf("skill %s: %w", name, err)
	}
	sk.Name = name
	if fi, err := os.Stat(path); err == nil {
		sk.UpdatedAt = fi.ModTime().UTC()
	}
	return &sk, nil
}

// Get returns one skill by name.
func (m *Manager) Get(name string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLocked(name)
}

// Save creates a new skill (version 1) or updates an existing one. Updating
// archives the old SKILL.md under versions/ and bumps the version. note is
// recorded in the per-skill changelog.
func (m *Manager) Save(sk Skill, note string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveLocked(sk, note)
}

func (m *Manager) saveLocked(sk Skill, note string) (*Skill, error) {
	if strings.TrimSpace(sk.Body) == "" {
		return nil, fmt.Errorf("%w: body is empty", ErrInvalid)
	}
	sk.Keywords = dedupe(sk.Keywords)
	sk.Description = sanitizeOneLine(sk.Description)
	sk.Reason = ""
	if err := Validate(sk); err != nil {
		return nil, err
	}
	dir := m.skillDir(sk.Name)
	cur, err := m.getLocked(sk.Name)
	switch {
	case err == nil:
		// Archive current version before overwriting.
		versions := filepath.Join(dir, "versions")
		if err := os.MkdirAll(versions, 0o700); err != nil {
			return nil, err
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if rerr != nil {
			return nil, rerr
		}
		if werr := os.WriteFile(filepath.Join(versions, fmt.Sprintf("v%d.md", cur.Version)), raw, 0o600); werr != nil {
			return nil, werr
		}
		sk.Version = cur.Version + 1
	case errors.Is(err, ErrNotFound):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		sk.Version = 1
	default:
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, "SKILL.md"), []byte(sk.Markdown())); err != nil {
		return nil, err
	}
	if note == "" {
		if sk.Version == 1 {
			note = "created"
		} else {
			note = "updated"
		}
	}
	if err := appendChangelog(dir, fmt.Sprintf("- v%d (%s): %s", sk.Version, m.now().UTC().Format("2006-01-02"), sanitizeOneLine(note))); err != nil {
		return nil, err
	}
	sk.UpdatedAt = m.now().UTC()
	return &sk, nil
}

func appendChangelog(dir, line string) error {
	versions := filepath.Join(dir, "versions")
	if err := os.MkdirAll(versions, 0o700); err != nil {
		return err
	}
	path := filepath.Join(versions, "CHANGELOG.md")
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(raw)
	if content == "" {
		content = "# Skill changelog\n\n"
	}
	content += line + "\n"
	return writeFileAtomic(path, []byte(content))
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Remove deletes a skill folder.
func (m *Manager) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getLocked(name); err != nil {
		return err
	}
	return os.RemoveAll(m.skillDir(name))
}

// Versions lists archived versions oldest first.
func (m *Manager) Versions(name string) ([]VersionInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sk, err := m.getLocked(name)
	if err != nil {
		return nil, err
	}
	versionsDir := filepath.Join(m.skillDir(name), "versions")
	entries, err := os.ReadDir(versionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return []VersionInfo{{Version: sk.Version, UpdatedAt: sk.UpdatedAt, Note: "current"}}, nil
	}
	if err != nil {
		return nil, err
	}
	notes := readChangelog(filepath.Join(versionsDir, "CHANGELOG.md"))
	var out []VersionInfo
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "v") || !strings.HasSuffix(name, ".md") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "v"), ".md"))
		if err != nil {
			continue
		}
		fi, _ := e.Info()
		vi := VersionInfo{Version: n, Note: notes[n]}
		if fi != nil {
			vi.UpdatedAt = fi.ModTime().UTC()
		}
		out = append(out, vi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	out = append(out, VersionInfo{Version: sk.Version, UpdatedAt: sk.UpdatedAt, Note: firstNonEmpty(notes[sk.Version], "current")})
	return out, nil
}

func readChangelog(path string) map[int]string {
	out := map[int]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- v") {
			continue
		}
		rest := line[3:]
		numPart, note, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		numPart = strings.TrimSpace(numPart)
		if i := strings.IndexAny(numPart, " ("); i > 0 {
			numPart = numPart[:i]
		}
		n, err := strconv.Atoi(numPart)
		if err != nil {
			continue
		}
		out[n] = strings.TrimSpace(note)
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// GetVersion returns the raw markdown of a version: the current one when v
// matches the current version, otherwise the archived copy.
func (m *Manager) GetVersion(name string, v int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sk, err := m.getLocked(name)
	if err != nil {
		return "", err
	}
	if v == sk.Version {
		return string(readSkillFile(filepath.Join(m.skillDir(name), "SKILL.md"))), nil
	}
	raw, err := os.ReadFile(filepath.Join(m.skillDir(name), "versions", fmt.Sprintf("v%d.md", v)))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: version %d", ErrNotFound, v)
	}
	return string(raw), err
}

func readSkillFile(path string) []byte {
	raw, _ := os.ReadFile(path)
	return raw
}

// Match returns the skills whose keywords or name words appear in text,
// best first. limit <= 0 means 3.
func (m *Manager) Match(text string, limit int) []Skill {
	if limit <= 0 {
		limit = 3
	}
	list, err := m.List()
	if err != nil {
		return nil
	}
	return matchSkills(list, text, limit)
}

func matchSkills(list []Skill, text string, limit int) []Skill {
	lower := strings.ToLower(text)
	words := wordSet(lower)
	type scored struct {
		sk    Skill
		score int
	}
	var hits []scored
	for _, sk := range list {
		tokens := dedupe(append(append([]string{}, sk.Keywords...), strings.Split(sk.Name, "-")...))
		score := 0
		for _, tok := range tokens {
			tok = strings.ToLower(strings.TrimSpace(tok))
			if tok == "" {
				continue
			}
			if strings.Contains(tok, " ") || len([]rune(tok)) >= 4 {
				if strings.Contains(lower, tok) {
					score += 2 + len([]rune(tok))/8
				}
			} else if words[tok] {
				score += 1
			}
		}
		if score > 0 {
			hits = append(hits, scored{sk: sk, score: score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].sk.Name < hits[j].sk.Name
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Skill, len(hits))
	for i, h := range hits {
		out[i] = h.sk
	}
	return out
}

func wordSet(lower string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.FieldsFunc(lower, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	}) {
		out[f] = true
	}
	return out
}

// PromptBlock builds the skills section of the system prompt: a short index
// of every skill plus the full bodies of the best matches for text.
func (m *Manager) PromptBlock(text string, maxBodies int) string {
	list, err := m.List()
	if err != nil || len(list) == 0 {
		return ""
	}
	if maxBodies <= 0 {
		maxBodies = 2
	}
	var b strings.Builder
	b.WriteString("# Skills\n\n")
	b.WriteString("Saved procedures you can follow. Skills are listed by name and description; the best matches for this request are included in full below.\n\n")
	b.WriteString("Available skills:\n")
	for _, sk := range list {
		fmt.Fprintf(&b, "- %s (v%d): %s\n", sk.Name, sk.Version, sk.Description)
	}
	matched := matchSkills(list, text, maxBodies)
	if len(matched) > 0 {
		b.WriteString("\n## Active skill guidance\n")
		for _, sk := range matched {
			body := sk.Body
			if r := []rune(body); len(r) > 6000 {
				body = string(r[:6000]) + "\n...(truncated)"
			}
			fmt.Fprintf(&b, "\n### Skill: %s (v%d)\n%s\n\n%s\n", sk.Name, sk.Version, sk.Description, body)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Drafts
// ---------------------------------------------------------------------------

func (m *Manager) draftPath(name string) string {
	return filepath.Join(m.draftsDir(), name+".md")
}

// Drafts lists pending skill drafts sorted by name.
func (m *Manager) Drafts() ([]Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.draftsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Skill
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(m.draftsDir(), e.Name()))
		if err != nil {
			continue
		}
		sk, err := ParseMarkdown(string(raw))
		if err != nil {
			continue
		}
		out = append(out, sk)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GetDraft returns one draft.
func (m *Manager) GetDraft(name string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getDraftLocked(name)
}

func (m *Manager) getDraftLocked(name string) (*Skill, error) {
	if !ValidName(name) {
		return nil, ErrNoDraft
	}
	raw, err := os.ReadFile(m.draftPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoDraft
	}
	if err != nil {
		return nil, err
	}
	sk, err := ParseMarkdown(string(raw))
	if err != nil {
		return nil, err
	}
	sk.Name = name
	return &sk, nil
}

// CreateDraft writes a proposal to skills/.drafts/<name>.md. It does not touch
// the live skill. reason is stored in the draft front matter.
func (m *Manager) CreateDraft(sk Skill, reason string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sk.Name = NormalizeName(sk.Name)
	sk.Keywords = dedupe(sk.Keywords)
	sk.Description = sanitizeOneLine(sk.Description)
	sk.Reason = sanitizeOneLine(reason)
	sk.Version = 1
	if err := Validate(sk); err != nil {
		return nil, err
	}
	if _, err := m.getDraftLocked(sk.Name); err == nil {
		return nil, fmt.Errorf("%w: draft %s already exists", ErrInvalid, sk.Name)
	}
	if err := writeFileAtomic(m.draftPath(sk.Name), []byte(sk.Markdown())); err != nil {
		return nil, err
	}
	return &sk, nil
}

// UpdateDraft replaces the draft contents with raw markdown after parsing and
// validating it. The name must not change.
func (m *Manager) UpdateDraft(name, raw string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getDraftLocked(name); err != nil {
		return nil, err
	}
	sk, err := ParseMarkdown(raw)
	if err != nil {
		return nil, err
	}
	if sk.Name != name {
		return nil, fmt.Errorf("%w: name in front matter must stay %q", ErrInvalid, name)
	}
	if err := writeFileAtomic(m.draftPath(name), []byte(raw)); err != nil {
		return nil, err
	}
	return &sk, nil
}

// RejectDraft deletes a pending draft.
func (m *Manager) RejectDraft(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getDraftLocked(name); err != nil {
		return err
	}
	return os.Remove(m.draftPath(name))
}

// AcceptDraft promotes a draft to a live skill (creating it or recording a new
// version) and removes the draft file.
func (m *Manager) AcceptDraft(name string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.getDraftLocked(name)
	if err != nil {
		return nil, err
	}
	reason := d.Reason
	d.Reason = ""
	if reason == "" {
		reason = "accepted draft"
	}
	saved, err := m.saveLocked(*d, reason)
	if err != nil {
		return nil, err
	}
	_ = os.Remove(m.draftPath(name))
	return saved, nil
}

// ---------------------------------------------------------------------------
// Feedback and improvement
// ---------------------------------------------------------------------------

// RecordFeedback improves a skill after a run. A failed run appends to the
// Troubleshooting section; a user correction appends to Corrections. Both
// create a new version and keep the previous one.
func (m *Manager) RecordFeedback(name string, success bool, note string) (*Skill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.getLocked(name)
	if err != nil {
		return nil, err
	}
	note = sanitizeOneLine(note)
	updated := *cur
	date := m.now().UTC().Format("2006-01-02")
	var heading, label string
	if success {
		heading, label = "## Notes", "note"
		if note == "" {
			note = "Run succeeded."
		}
	} else if note != "" && looksLikeCorrection(note) {
		heading, label = "## Corrections", "correction"
	} else {
		heading, label = "## Troubleshooting", "failure"
		if note == "" {
			note = "A run using this skill failed. Check assumptions and add a guard step."
		}
	}
	updated.Body = insertBullet(cur.Body, heading, fmt.Sprintf("- %s (%s): %s", date, label, note))
	return m.saveLocked(updated, label+": "+note)
}

func looksLikeCorrection(note string) bool {
	n := strings.ToLower(strings.TrimSpace(note))
	for _, p := range []string{"no,", "no ", "wrong", "actually", "instead", "not right", "correction", "don't", "do not", "should be", "use "} {
		if strings.HasPrefix(n, p) || strings.Contains(n, "correction") {
			return true
		}
	}
	return false
}

// insertBullet adds a bullet under heading, creating the heading at the end of
// body when it does not exist.
func insertBullet(body, heading, bullet string) string {
	lines := strings.Split(body, "\n")
	idx := -1
	for i, l := range lines {
		if strings.EqualFold(strings.TrimSpace(l), strings.TrimSpace(heading)) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return strings.TrimRight(body, "\n") + "\n\n" + heading + "\n\n" + bullet
	}
	// Insert after the last non-empty line of the section.
	insertAt := idx + 1
	for insertAt < len(lines) && strings.TrimSpace(lines[insertAt]) != "" {
		insertAt++
	}
	if insertAt > idx+1 {
		// Keep one blank line between heading and bullets.
		if strings.TrimSpace(lines[idx+1]) == "" {
			insertAt = idx + 2
			for insertAt < len(lines) && strings.TrimSpace(lines[insertAt]) != "" {
				insertAt++
			}
		}
	}
	out := make([]string, 0, len(lines)+2)
	out = append(out, lines[:insertAt]...)
	out = append(out, bullet)
	out = append(out, lines[insertAt:]...)
	return strings.Join(out, "\n")
}

// InsertBullet exposes insertBullet for tests.
func InsertBullet(body, heading, bullet string) string { return insertBullet(body, heading, bullet) }
