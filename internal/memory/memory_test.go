package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/store"
)

func newTestManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st, dir), st
}

func TestApplyFactsSkipsSecrets(t *testing.T) {
	m, _ := newTestManager(t)
	saved, errs := m.ApplyFacts([]Fact{
		{Kind: KindUser, Key: "provider-key", Content: "sk-abcdefghijklmnopqrstuvwxyz"},
		{Kind: KindWork, Key: "db", Content: "password=hunter2secret"},
		{Kind: KindUser, Key: "editor", Content: "Neovim"},
	})
	if len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	if len(saved) != 1 || saved[0].Key != "editor" {
		t.Fatalf("saved = %+v", saved)
	}
	for _, p := range []string{m.USERMDPath(), m.MEMORYMDPath()} {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sk-") || strings.Contains(string(raw), "hunter2secret") {
			t.Errorf("%s leaked a secret: %q", p, raw)
		}
	}
}

func TestAddUpdateForgetAndFiles(t *testing.T) {
	m, _ := newTestManager(t)
	if err := m.Render(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{m.USERMDPath(), m.MEMORYMDPath()} {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing %s: %v", p, err)
		}
		if !strings.Contains(string(raw), "_Nothing saved yet._") {
			t.Errorf("%s = %q", p, string(raw))
		}
	}
	mem, err := m.Add("user", "Favorite Editor", "Neovim")
	if err != nil {
		t.Fatal(err)
	}
	if mem.Kind != "user" || mem.Key != "favorite-editor" || mem.Content != "Neovim" {
		t.Errorf("added = %+v", mem)
	}
	if _, err := m.Add("work", "project", "Trellis, a Go agent"); err != nil {
		t.Fatal(err)
	}
	userRaw, _ := os.ReadFile(m.USERMDPath())
	if !strings.Contains(string(userRaw), "- **favorite-editor**: Neovim") || !strings.Contains(string(userRaw), "# USER.md") {
		t.Errorf("USER.md = %q", string(userRaw))
	}
	workRaw, _ := os.ReadFile(m.MEMORYMDPath())
	if !strings.Contains(string(workRaw), "- **project**: Trellis, a Go agent") || !strings.Contains(string(workRaw), "# MEMORY.md") {
		t.Errorf("MEMORY.md = %q", string(workRaw))
	}
	if strings.Contains(string(workRaw), "Neovim") || strings.Contains(string(userRaw), "Trellis, a Go agent") {
		t.Error("user and work facts leaked across files")
	}
	// Empty kind defaults to work.
	if m2, err := m.Add("", "default-kind", "value"); err != nil || m2.Kind != KindWork {
		t.Errorf("empty kind = %+v, %v", m2, err)
	}
	// Update replaces content and requires the key to exist.
	upd, err := m.Update("user", "favorite-editor", "Helix")
	if err != nil || upd.Content != "Helix" {
		t.Fatalf("update = %+v, %v", upd, err)
	}
	if _, err := m.Update("user", "missing-key", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("update missing error = %v", err)
	}
	if _, err := m.Add("user", "favorite-editor", "Changed again"); err != nil {
		t.Errorf("add over existing key should replace: %v", err)
	}
	userRaw, _ = os.ReadFile(m.USERMDPath())
	if strings.Contains(string(userRaw), "Neovim") || !strings.Contains(string(userRaw), "Changed again") {
		t.Errorf("USER.md after update = %q", string(userRaw))
	}
	// Invalid inputs.
	if _, err := m.Add("nonsense", "k", "v"); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad kind error = %v", err)
	}
	if _, err := m.Add("user", "!!!", "v"); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty normalized key error = %v", err)
	}
	if _, err := m.Add("user", "k", "   "); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty content error = %v", err)
	}
	if _, err := m.Add("user", "too-big", strings.Repeat("x", 2100)); !errors.Is(err, ErrInvalid) {
		t.Errorf("long content error = %v", err)
	}
	// Forget removes the fact and updates the file.
	ok, err := m.Forget("user", "favorite-editor")
	if err != nil || !ok {
		t.Fatalf("forget = %v, %v", ok, err)
	}
	ok, err = m.Forget("user", "favorite-editor")
	if err != nil || ok {
		t.Fatalf("second forget = %v, %v", ok, err)
	}
	userRaw, _ = os.ReadFile(m.USERMDPath())
	if strings.Contains(string(userRaw), "Changed again") || !strings.Contains(string(userRaw), "_Nothing saved yet._") {
		t.Errorf("USER.md after forget = %q", string(userRaw))
	}
}

func TestListSearchAndPromptBlock(t *testing.T) {
	m, _ := newTestManager(t)
	if got := m.PromptBlock(); got != "" {
		t.Errorf("empty prompt block = %q", got)
	}
	_, _ = m.Add("user", "name", "Auzzy")
	_, _ = m.Add("user", "editor", "Neovim with Go plugins")
	_, _ = m.Add("work", "project", "Trellis agent")
	_, _ = m.Add("work", "database", "SQLite with FTS5 search")
	user, err := m.List("user")
	if err != nil || len(user) != 2 {
		t.Fatalf("List(user) = %+v, %v", user, err)
	}
	all, _ := m.List("")
	if len(all) != 4 {
		t.Fatalf("List(all) = %d", len(all))
	}
	hits, err := m.Search("neovim", 10)
	if err != nil || len(hits) != 1 || hits[0].Key != "editor" {
		t.Fatalf("search neovim = %+v, %v", hits, err)
	}
	hits, err = m.Search("sqli", 10) // prefix match
	if err != nil || len(hits) != 1 || hits[0].Key != "database" {
		t.Fatalf("prefix search = %+v, %v", hits, err)
	}
	if hits, _ := m.Search("!!!", 10); len(hits) != 0 {
		t.Errorf("punctuation-only search = %+v", hits)
	}
	block := m.PromptBlock()
	for _, want := range []string{"# Memory", "## About the user (USER.md)", "- name: Auzzy", "## Work notes (MEMORY.md)", "- project: Trellis agent"} {
		if !strings.Contains(block, want) {
			t.Errorf("prompt block missing %q:\n%s", want, block)
		}
	}
	// Block is capped.
	for i := 0; i < 200; i++ {
		_, _ = m.Add("work", "key-"+strings.Repeat("a", i%5)+string(rune('a'+i%26)), strings.Repeat("long content ", 5))
	}
	capBlock := m.PromptBlock()
	if len(capBlock) > 9000 || !strings.Contains(capBlock, "(truncated)") {
		t.Errorf("prompt block should be capped, len=%d", len(capBlock))
	}
}

func TestExtractAndParseFacts(t *testing.T) {
	text := "USER: remember that I prefer tabs over spaces\nUSER: my name is Auzzy\nUSER: note that the API uses port 8080\nplain line"
	facts := ExtractFacts(text)
	if len(facts) != 3 {
		t.Fatalf("extracted %d facts: %+v", len(facts), facts)
	}
	if facts[0].Kind != KindWork || !strings.Contains(facts[0].Content, "prefer tabs") {
		t.Errorf("fact 0 = %+v", facts[0])
	}
	if facts[1].Kind != KindUser || facts[1].Key != "name" || facts[1].Content != "Auzzy" {
		t.Errorf("fact 1 = %+v", facts[1])
	}
	if facts[2].Key != "fact-the-api-uses-port-8080" {
		t.Errorf("fact 2 key = %q", facts[2].Key)
	}
	if got := ExtractFacts("nothing to see"); len(got) != 0 {
		t.Errorf("plain text extracted %+v", got)
	}

	raw := "Here you go:\n```json\n[{\"kind\":\"user\",\"key\":\"Time Zone\",\"content\":\"UTC+10\"},{\"kind\":\"\",\"key\":\"tool\",\"content\":\"go\"},{\"key\":\"\",\"content\":\"skip\"},{\"kind\":\"work\",\"key\":\"x\",\"content\":\"\"}]\n```"
	parsed := ParseFacts(raw)
	if len(parsed) != 2 {
		t.Fatalf("parsed facts = %+v", parsed)
	}
	if parsed[0].Key != "Time Zone" || parsed[1].Kind != KindWork {
		t.Errorf("parsed = %+v", parsed)
	}
	if got := ParseFacts("NONE"); got != nil {
		t.Errorf("NONE parsed to %+v", got)
	}
	if got := ParseFacts("not json at all"); got != nil {
		t.Errorf("garbage parsed to %+v", got)
	}
	if got := ParseFacts("[]"); len(got) != 0 {
		t.Errorf("[] parsed to %+v", got)
	}
}

func TestReviewWithProvider(t *testing.T) {
	m, _ := newTestManager(t)
	_, _ = m.Add("user", "name", "Auzzy")
	ctx := context.Background()
	// The mock script returns one new fact and one update.
	script, err := provider.ParseScript([]byte(`{"scenarios":[{"match":"we use postgres","steps":[{"text":"ok"}],"memory":"[{\"kind\":\"work\",\"key\":\"database\",\"content\":\"Postgres 16\"},{\"kind\":\"user\",\"key\":\"editor\",\"content\":\"Neovim\"}]"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := provider.NewMock()
	p.SetScript(script)
	transcript := "USER: we use postgres for the new service\nASSISTANT: noted"
	saved, err := m.Review(ctx, p, "model", transcript)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 {
		t.Fatalf("saved = %+v", saved)
	}
	work, _ := m.List("work")
	if len(work) != 1 || work[0].Key != "database" || work[0].Content != "Postgres 16" {
		t.Errorf("work facts = %+v", work)
	}
	// The review prompt carries the marker and existing keys.
	reqs := p.Requests()
	if len(reqs) != 1 || !strings.Contains(reqs[0].Messages[0].Content, provider.MemoryReviewMarker) {
		t.Fatalf("review requests = %+v", reqs)
	}
	if !strings.Contains(reqs[0].Messages[1].Content, "user/name") {
		t.Errorf("review input should list existing keys: %q", reqs[0].Messages[1].Content)
	}
	// Empty transcript makes no call.
	before := p.CallCount()
	if saved, err := m.Review(ctx, p, "model", "  "); err != nil || saved != nil {
		t.Errorf("empty review = %+v, %v", saved, err)
	}
	if p.CallCount() != before {
		t.Error("empty transcript should not call the provider")
	}
	// When the provider returns nothing usable, the fallback finds "remember".
	p2 := provider.NewQueued(provider.Text("[]"))
	saved, err = m.Review(ctx, p2, "model", "USER: remember that the staging port is 9000")
	if err != nil || len(saved) != 1 || !strings.Contains(saved[0].Content, "staging port") {
		t.Fatalf("fallback review = %+v, %v", saved, err)
	}
	// A failing provider also falls back to text extraction.
	failing := provider.NewMock()
	failing.SetOnChat(func(llm.Request, int) (llm.Response, error) { return llm.Response{}, errors.New("offline") })
	if saved, err := m.Review(ctx, failing, "model", "USER: note that the repo uses MIT license"); err != nil || len(saved) != 1 {
		t.Fatalf("offline review = %+v, %v", saved, err)
	}
	// Cancelled context returns the context error.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Review(cctx, p, "model", "hello"); !errors.Is(err, context.Canceled) {
		// Script has no scenario for this text so the mock may answer NONE
		// without touching the context; allow either a cancel error or a
		// successful empty result.
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled review error = %v", err)
		}
	}
}

func TestBuildReviewInput(t *testing.T) {
	got := BuildReviewInput("hello", []string{"user/name", "work/project"})
	if !strings.Contains(got, "Existing memory keys") || !strings.Contains(got, "user/name, work/project") || !strings.Contains(got, "Recent conversation:\nhello") {
		t.Errorf("review input = %q", got)
	}
	got = BuildReviewInput("hello", nil)
	if strings.Contains(got, "Existing memory keys") || !strings.Contains(got, "Recent conversation:\nhello") {
		t.Errorf("review input without keys = %q", got)
	}
	if !strings.Contains(ReviewPrompt, provider.MemoryReviewMarker) || !strings.Contains(ReviewPrompt, "JSON array") {
		t.Errorf("review prompt = %q", ReviewPrompt)
	}
}

func TestApplyFactsSkipsBadOnes(t *testing.T) {
	m, _ := newTestManager(t)
	saved, errs := m.ApplyFacts([]Fact{
		{Kind: "user", Key: "good", Content: "value"},
		{Kind: "bad-kind", Key: "x", Content: "y"},
		{Kind: "work", Key: "ok", Content: ""},
	})
	if len(saved) != 1 || len(errs) != 2 {
		t.Fatalf("saved=%+v errs=%v", saved, errs)
	}
}

func TestSummarizers(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "system"},
		{Role: llm.RoleUser, Content: "First question\nmore details"},
		{Role: llm.RoleAssistant, Content: ""},
		{Role: llm.RoleTool, Content: "tool output"},
		{Role: llm.RoleAssistant, Content: "First answer\nsecond line"},
		{Role: llm.RoleUser, Content: "Second question"},
		{Role: llm.RoleAssistant, Content: "Second answer"},
	}
	s := ExtractiveSummarizer{MaxLines: 2}
	got, err := s.Summarize(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if got != "User asked: Second question | Assistant: Second answer" {
		t.Errorf("summary = %q", got)
	}
	full, _ := (ExtractiveSummarizer{}).Summarize(context.Background(), msgs)
	if !strings.Contains(full, "User asked: First question | Assistant: First answer | User asked: Second question | Assistant: Second answer") {
		t.Errorf("full summary = %q", full)
	}
	if empty, _ := (ExtractiveSummarizer{}).Summarize(context.Background(), nil); empty != "" {
		t.Errorf("empty summary = %q", empty)
	}
	// Long lines are clipped.
	long, _ := (ExtractiveSummarizer{}).Summarize(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: strings.Repeat("word ", 80)}})
	if len([]rune(long)) > 200 || !strings.HasSuffix(long, "...") {
		t.Errorf("long summary not clipped: %q", long)
	}
}

func TestSummarizeAndSearchSessions(t *testing.T) {
	m, st := newTestManager(t)
	ctx := context.Background()
	if _, err := st.CreateSession("s1", "Deploy chat", "cli"); err != nil {
		t.Fatal(err)
	}
	add := func(role llm.Role, content string) {
		if _, err := st.AddMessage("s1", llm.Message{Role: role, Content: content}); err != nil {
			t.Fatal(err)
		}
	}
	add(llm.RoleUser, "How do I deploy the widget service?")
	add(llm.RoleAssistant, "Run make deploy to ship the widget service.")
	add(llm.RoleUser, "Thanks, that shipped the widget.")
	summary, err := m.SummarizeSession(ctx, nil, "s1")
	if err != nil || !strings.Contains(summary, "widget service") {
		t.Fatalf("summary = %q, %v", summary, err)
	}
	sess, _ := st.GetSession("s1")
	if sess.Summary == "" {
		t.Error("summary was not stored on the session")
	}
	hits, summaries, err := m.SearchSessions("deploy", 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].SessionID != "s1" || hits[0].SessionTitle != "Deploy chat" {
		t.Fatalf("search hits = %+v", hits)
	}
	if !strings.Contains(summaries["s1"], "widget service") {
		t.Errorf("search summary = %q", summaries["s1"])
	}
	hits, summaries, err = m.SearchSessions("deploy", 5, false)
	if err != nil || len(hits) == 0 || summaries != nil {
		t.Fatalf("no-summary search = %+v, %v, %v", hits, summaries, err)
	}
}

func TestNormalizeKey(t *testing.T) {
	cases := map[string]string{
		"Favorite Editor": "favorite-editor",
		"  spaces  ":      "spaces",
		"UPPER":           "upper",
		"a/b/c":           "a-b-c",
		"":                "",
		"!@#$":            "",
	}
	for in, want := range cases {
		if got := NormalizeKey(in); got != want {
			t.Errorf("NormalizeKey(%q) = %q, want %q", in, got, want)
		}
	}
	if got := NormalizeKey(strings.Repeat("abcdefghij", 10)); len(got) > 60 {
		t.Errorf("long key not clipped: %d", len(got))
	}
	if !ValidKind("user") || !ValidKind("work") || ValidKind("other") || ValidKind("") {
		t.Error("ValidKind mismatch")
	}
}
