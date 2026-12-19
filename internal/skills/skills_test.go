package skills

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

const sampleSkill = "---\nname: deploy-site\ndescription: Build the site and preview it locally\nkeywords: deploy, preview, build\nversion: 1\n---\n\n# Deploy site\n\n## Steps\n1. Build the site.\n2. Start the preview server.\n"

func TestParseMarkdown(t *testing.T) {
	sk, err := ParseMarkdown(sampleSkill)
	if err != nil {
		t.Fatal(err)
	}
	if sk.Name != "deploy-site" || sk.Description != "Build the site and preview it locally" {
		t.Errorf("parsed = %+v", sk)
	}
	if len(sk.Keywords) != 3 || sk.Keywords[0] != "deploy" || sk.Keywords[2] != "build" {
		t.Errorf("keywords = %v", sk.Keywords)
	}
	if sk.Version != 1 {
		t.Errorf("version = %d", sk.Version)
	}
	if !strings.HasPrefix(sk.Body, "# Deploy site") || !strings.Contains(sk.Body, "2. Start the preview server.") {
		t.Errorf("body = %q", sk.Body)
	}
	// CRLF input and bracket keywords.
	crlf := strings.ReplaceAll(sampleSkill, "\n", "\r\n")
	sk2, err := ParseMarkdown(crlf)
	if err != nil || sk2.Name != "deploy-site" {
		t.Fatalf("CRLF parse = %+v, %v", sk2, err)
	}
	alt := "---\nname: x1\ndescription: 'quoted description'\nkeywords: [One, two, TWO]\n---\nBody\n"
	sk3, err := ParseMarkdown(alt)
	if err != nil {
		t.Fatal(err)
	}
	if sk3.Description != "quoted description" {
		t.Errorf("quoted description = %q", sk3.Description)
	}
	if len(sk3.Keywords) != 2 || sk3.Keywords[0] != "one" {
		t.Errorf("bracket keywords = %v", sk3.Keywords)
	}
	if sk3.Version != 1 {
		t.Errorf("default version = %d", sk3.Version)
	}
}

func TestParseMarkdownErrors(t *testing.T) {
	cases := []struct {
		name, raw string
	}{
		{"no front matter", "# Just a title\n"},
		{"unclosed", "---\nname: ok-name\ndescription: d\n"},
		{"bad line", "---\nname: ok-name\nnot a key value\n---\nBody\n"},
		{"bad version", "---\nname: ok-name\ndescription: d\nversion: zero\n---\nBody\n"},
		{"bad name", "---\nname: Bad Name!\ndescription: d\n---\nBody\n"},
		{"empty description", "---\nname: ok-name\n---\nBody\n"},
		{"long description", "---\nname: ok-name\ndescription: " + strings.Repeat("x", 1100) + "\n---\nBody\n"},
		{"empty body", "---\nname: ok-name\ndescription: d\n---\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseMarkdown(tc.raw); err == nil {
				t.Fatal("expected an error")
			} else if !errors.Is(err, ErrInvalid) {
				t.Fatalf("error should wrap ErrInvalid: %v", err)
			}
		})
	}
}

func TestMarkdownRoundTrip(t *testing.T) {
	sk := Skill{Name: "round-trip", Description: "one\nline", Keywords: []string{"A", "a", "b"}, Body: "# Body\ntext", Version: 3, Reason: "because"}
	md := sk.Markdown()
	if strings.Contains(md, "one\nline") {
		t.Error("description should be flattened to one line")
	}
	parsed, err := ParseMarkdown(md)
	if err != nil {
		t.Fatalf("round trip parse: %v\n%s", err, md)
	}
	if parsed.Name != sk.Name || parsed.Description != "one line" || parsed.Version != 3 || parsed.Body != "# Body\ntext" {
		t.Errorf("round trip = %+v", parsed)
	}
	if len(parsed.Keywords) != 2 || parsed.Keywords[0] != "a" {
		t.Errorf("keywords dedupe = %v", parsed.Keywords)
	}
	if parsed.Reason != "because" {
		t.Errorf("reason = %q", parsed.Reason)
	}
}

func TestValidAndNormalizeName(t *testing.T) {
	valid := []string{"a", "ab", "abc", "deploy-site", "a1", "fix-typo-2", strings.Repeat("a", 64)}
	for _, n := range valid {
		if !ValidName(n) {
			t.Errorf("ValidName(%q) = false, want true", n)
		}
	}
	invalid := []string{"", "Bad", "has space", "double--dash", "-lead", "trail-", "under_score", strings.Repeat("a", 65), "unicode-é"}
	for _, n := range invalid {
		if ValidName(n) {
			t.Errorf("ValidName(%q) = true, want false", n)
		}
	}
	cases := map[string]string{
		"Deploy The Site!":  "deploy-the-site",
		"  hello   world  ": "hello-world",
		"a--b":              "a-b",
		"---":               "",
		"Fix 123 bugs":      "fix-123-bugs",
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestManagerSaveListGet(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	m := New(dir)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m.SetClock(fixedClock(now))

	if list, err := m.List(); err != nil || len(list) != 0 {
		t.Fatalf("empty list = %v, %v", list, err)
	}
	if _, err := m.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing get error = %v", err)
	}
	sk := Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy", "preview"}, Body: "# Steps\n1. Run it."}
	saved, err := m.Save(sk, "")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != 1 {
		t.Errorf("new version = %d", saved.Version)
	}
	// SKILL.md exists in the agentskills.io folder layout.
	path := filepath.Join(dir, "deploy-site", "SKILL.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("SKILL.md missing: %v", err)
	}
	if !strings.HasPrefix(string(raw), "---\nname: deploy-site\n") {
		t.Errorf("SKILL.md = %q", string(raw))
	}
	got, err := m.Get("deploy-site")
	if err != nil || got.Description != "Deploy the site" || got.Version != 1 {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if list, _ := m.List(); len(list) != 1 || list[0].Name != "deploy-site" {
		t.Fatalf("list = %+v", list)
	}
	// Invalid save is rejected and leaves the old skill intact.
	if _, err := m.Save(Skill{Name: "deploy-site", Description: "d", Body: " "}, ""); err == nil {
		t.Fatal("empty body save should fail")
	}
	if _, err := m.Save(Skill{Name: "BAD NAME", Description: "d", Body: "b"}, ""); err == nil {
		t.Fatal("bad name save should fail")
	}
}

func TestManagerVersioning(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	m := New(dir)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	m.SetClock(fixedClock(now))
	base := Skill{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy"}, Body: "# Steps\n1. v1 step."}
	if _, err := m.Save(base, "created"); err != nil {
		t.Fatal(err)
	}
	v2 := base
	v2.Body = "# Steps\n1. v2 step."
	saved2, err := m.Save(v2, "improved step order")
	if err != nil {
		t.Fatal(err)
	}
	if saved2.Version != 2 {
		t.Fatalf("v2 version = %d", saved2.Version)
	}
	v3 := base
	v3.Body = "# Steps\n1. v3 step."
	if saved, err := m.Save(v3, ""); err != nil || saved.Version != 3 {
		t.Fatalf("v3 save = %+v, %v", saved, err)
	}
	// Archived versions keep the old content.
	archived, err := os.ReadFile(filepath.Join(dir, "deploy-site", "versions", "v1.md"))
	if err != nil || !strings.Contains(string(archived), "v1 step.") {
		t.Fatalf("archived v1 = %q, %v", archived, err)
	}
	archived2, err := os.ReadFile(filepath.Join(dir, "deploy-site", "versions", "v2.md"))
	if err != nil || !strings.Contains(string(archived2), "v2 step.") {
		t.Fatalf("archived v2 = %q, %v", archived2, err)
	}
	raw1, err := m.GetVersion("deploy-site", 1)
	if err != nil || !strings.Contains(raw1, "v1 step.") {
		t.Fatalf("GetVersion(1) = %q, %v", raw1, err)
	}
	raw3, err := m.GetVersion("deploy-site", 3)
	if err != nil || !strings.Contains(raw3, "v3 step.") {
		t.Fatalf("GetVersion(3) = %q, %v", raw3, err)
	}
	if _, err := m.GetVersion("deploy-site", 9); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetVersion(9) error = %v", err)
	}
	vers, err := m.Versions("deploy-site")
	if err != nil {
		t.Fatal(err)
	}
	if len(vers) != 3 || vers[0].Version != 1 || vers[2].Version != 3 {
		t.Fatalf("versions = %+v", vers)
	}
	if vers[0].Note != "created" || vers[1].Note != "improved step order" || vers[2].Note != "updated" {
		t.Errorf("version notes = %+v", vers)
	}
	changelog, _ := os.ReadFile(filepath.Join(dir, "deploy-site", "versions", "CHANGELOG.md"))
	if !strings.Contains(string(changelog), "- v2 (2026-02-03): improved step order") {
		t.Errorf("changelog = %q", string(changelog))
	}
	// Missing versions on a never-updated skill still report the current one.
	if _, err := m.Save(Skill{Name: "fresh-skill", Description: "fresh", Body: "body"}, ""); err != nil {
		t.Fatal(err)
	}
	freshVers, err := m.Versions("fresh-skill")
	if err != nil || len(freshVers) != 1 || freshVers[0].Version != 1 {
		t.Fatalf("fresh versions = %+v, %v", freshVers, err)
	}
}

func TestManagerRemove(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "skills"))
	if _, err := m.Save(Skill{Name: "temp-skill", Description: "temp", Body: "body"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("temp-skill"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get("temp-skill"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after remove = %v", err)
	}
	if err := m.Remove("temp-skill"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove = %v", err)
	}
	if list, _ := m.List(); len(list) != 0 {
		t.Fatalf("list after remove = %+v", list)
	}
}

func TestMatch(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "skills"))
	skills := []Skill{
		{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy", "preview", "build"}, Body: "deploy body"},
		{Name: "typo-fix", Description: "Fix typos", Keywords: []string{"typo", "spelling"}, Body: "typo body"},
		{Name: "changelog-entry", Description: "Changelog", Keywords: []string{"changelog", "release notes"}, Body: "changelog body"},
	}
	for _, sk := range skills {
		if _, err := m.Save(sk, ""); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		text string
		want []string
	}{
		{"Please deploy the site to preview", []string{"deploy-site"}},
		{"fix the typo in readme", []string{"typo-fix"}},
		{"write release notes for 2.0", []string{"changelog-entry"}},
		{"look at the sky", nil},
		{"the deploy changed the release notes", []string{"changelog-entry", "deploy-site"}},
		{"DEPLOY SITE NOW", []string{"deploy-site"}},
	}
	for _, tc := range cases {
		got := m.Match(tc.text, 3)
		var names []string
		for _, g := range got {
			names = append(names, g.Name)
		}
		if len(names) != len(tc.want) {
			t.Errorf("Match(%q) = %v, want %v", tc.text, names, tc.want)
			continue
		}
		for i := range names {
			if names[i] != tc.want[i] {
				t.Errorf("Match(%q) = %v, want %v", tc.text, names, tc.want)
			}
		}
	}
	// Limit is respected.
	if got := m.Match("deploy typo changelog", 1); len(got) != 1 {
		t.Errorf("limit 1 returned %d", len(got))
	}
	// Name words act as keywords when keywords are empty.
	if _, err := m.Save(Skill{Name: "csv-export", Description: "Export", Body: "body"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := m.Match("please export the csv", 2); len(got) == 0 || got[0].Name != "csv-export" {
		t.Errorf("name-word match = %+v", got)
	}
}

func TestPromptBlock(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "skills"))
	if got := m.PromptBlock("deploy", 2); got != "" {
		t.Errorf("empty skills prompt block = %q", got)
	}
	_, _ = m.Save(Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy"}, Body: "Step one\nStep two"}, "")
	_, _ = m.Save(Skill{Name: "typo-fix", Description: "Fix typos", Keywords: []string{"typo"}, Body: "Read then edit"}, "")
	_, _ = m.Save(Skill{Name: "huge-skill", Description: "Big", Keywords: []string{"huge"}, Body: strings.Repeat("line\n", 2000)}, "")
	block := m.PromptBlock("deploy the site", 2)
	if !strings.Contains(block, "Available skills:") || !strings.Contains(block, "- deploy-site (v1): Deploy the site") || !strings.Contains(block, "- typo-fix (v1): Fix typos") {
		t.Errorf("prompt block index missing entries:\n%s", block)
	}
	if !strings.Contains(block, "### Skill: deploy-site (v1)") || !strings.Contains(block, "Step one") {
		t.Errorf("matched body missing:\n%s", block)
	}
	if strings.Contains(block, "### Skill: typo-fix") {
		t.Error("unmatched skill body should not be included")
	}
	huge := m.PromptBlock("huge", 1)
	if !strings.Contains(huge, "(truncated)") {
		t.Error("huge skill body should be truncated")
	}
}

func TestDraftLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	m := New(dir)
	m.SetClock(fixedClock(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)))
	draft := Skill{Name: "release-check", Description: "Check a release", Keywords: []string{"release", "check"}, Body: "# Release check\n1. Run tests."}
	created, err := m.CreateDraft(draft, "after a complex task")
	if err != nil {
		t.Fatal(err)
	}
	if created.Reason != "after a complex task" {
		t.Errorf("draft reason = %q", created.Reason)
	}
	draftFile := filepath.Join(dir, ".drafts", "release-check.md")
	raw, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatalf("draft file missing: %v", err)
	}
	if !strings.Contains(string(raw), "reason: after a complex task") {
		t.Errorf("draft file = %q", string(raw))
	}
	// The draft is not live yet.
	if _, err := m.Get("release-check"); !errors.Is(err, ErrNotFound) {
		t.Fatal("draft should not be live before accept")
	}
	if list, _ := m.List(); len(list) != 0 {
		t.Fatalf("List should not include drafts: %+v", list)
	}
	if drafts, _ := m.Drafts(); len(drafts) != 1 || drafts[0].Name != "release-check" {
		t.Fatalf("Drafts = %+v", drafts)
	}
	if _, err := m.CreateDraft(draft, "again"); err == nil {
		t.Error("duplicate draft should fail")
	}
	if _, err := m.CreateDraft(Skill{Name: "no body", Description: "d"}, ""); err == nil {
		t.Error("invalid draft should fail")
	}

	// Edit the draft text.
	edited := strings.Replace(string(raw), "1. Run tests.", "1. Run tests and tag.", 1)
	upd, err := m.UpdateDraft("release-check", edited)
	if err != nil || !strings.Contains(upd.Body, "tag") {
		t.Fatalf("UpdateDraft = %+v, %v", upd, err)
	}
	if _, err := m.UpdateDraft("release-check", strings.Replace(edited, "name: release-check", "name: other-name", 1)); err == nil {
		t.Error("renaming a draft via edit should fail")
	}
	if _, err := m.UpdateDraft("release-check", "garbage"); err == nil {
		t.Error("invalid markdown edit should fail")
	}
	if _, err := m.UpdateDraft("missing", sampleSkill); !errors.Is(err, ErrNoDraft) {
		t.Errorf("missing draft edit error = %v", err)
	}

	// Accept promotes it to v1 and removes the draft.
	accepted, err := m.AcceptDraft("release-check")
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Version != 1 || !strings.Contains(accepted.Body, "tag") {
		t.Errorf("accepted = %+v", accepted)
	}
	if _, err := os.Stat(draftFile); !os.IsNotExist(err) {
		t.Error("draft file should be removed after accept")
	}
	if sk, err := m.Get("release-check"); err != nil || sk.Version != 1 {
		t.Fatalf("accepted skill missing: %+v, %v", sk, err)
	}
	if _, err := m.AcceptDraft("release-check"); !errors.Is(err, ErrNoDraft) {
		t.Errorf("second accept error = %v", err)
	}

	// Draft for an existing skill becomes a new version on accept.
	d2, err := m.CreateDraft(Skill{Name: "release-check", Description: "Better check", Keywords: []string{"release"}, Body: "# Release check v2\n1. Run tests.\n2. Tag."}, "learned from a failure")
	if err != nil {
		t.Fatal(err)
	}
	if d2.Version != 1 {
		t.Errorf("draft version = %d, want 1", d2.Version)
	}
	accepted2, err := m.AcceptDraft("release-check")
	if err != nil {
		t.Fatal(err)
	}
	if accepted2.Version != 2 {
		t.Errorf("second accept version = %d, want 2", accepted2.Version)
	}
	archived, _ := m.GetVersion("release-check", 1)
	if !strings.Contains(archived, "version: 1") || !strings.Contains(archived, "Check a release") || strings.Contains(archived, "Release check v2") || strings.Contains(archived, "Better check") {
		t.Errorf("v1 archive = %q", archived)
	}

	// Reject removes a draft.
	if _, err := m.CreateDraft(Skill{Name: "temp-draft", Description: "temp", Body: "body"}, "reason"); err != nil {
		t.Fatal(err)
	}
	if err := m.RejectDraft("temp-draft"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetDraft("temp-draft"); !errors.Is(err, ErrNoDraft) {
		t.Errorf("rejected draft still present: %v", err)
	}
	if err := m.RejectDraft("temp-draft"); !errors.Is(err, ErrNoDraft) {
		t.Errorf("reject missing error = %v", err)
	}
}

func TestRecordFeedback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	m := New(dir)
	now := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	m.SetClock(fixedClock(now))
	sk := Skill{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy"}, Body: "# Deploy\n\n## Steps\n1. Build."}
	if _, err := m.Save(sk, ""); err != nil {
		t.Fatal(err)
	}
	// Failure without a correction note goes to Troubleshooting.
	v2, err := m.RecordFeedback("deploy-site", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 {
		t.Errorf("failure version = %d", v2.Version)
	}
	if !strings.Contains(v2.Body, "## Troubleshooting") || !strings.Contains(v2.Body, "A run using this skill failed") {
		t.Errorf("failure body = %q", v2.Body)
	}
	// A correction goes to Corrections.
	v3, err := m.RecordFeedback("deploy-site", false, "Correction: use make preview, not the old script")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v3.Body, "## Corrections") || !strings.Contains(v3.Body, "- 2026-04-05 (correction): Correction: use make preview") {
		t.Errorf("correction body = %q", v3.Body)
	}
	if v3.Version != 3 {
		t.Errorf("correction version = %d", v3.Version)
	}
	// A second correction appends under the existing heading.
	v4, err := m.RecordFeedback("deploy-site", false, "no, use the preview flag")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(v4.Body, "## Corrections") != 1 {
		t.Errorf("Corrections heading duplicated:\n%s", v4.Body)
	}
	if strings.Count(v4.Body, "(correction)") != 2 {
		t.Errorf("expected two correction bullets:\n%s", v4.Body)
	}
	// A success note goes to Notes.
	v5, err := m.RecordFeedback("deploy-site", true, "worked cleanly")
	if err != nil {
		t.Fatal(err)
	}
	if v5.Version != 5 || !strings.Contains(v5.Body, "## Notes") || !strings.Contains(v5.Body, "worked cleanly") {
		t.Errorf("notes body = %q", v5.Body)
	}
	// Archived versions are preserved in order.
	first, err := m.GetVersion("deploy-site", 1)
	if err != nil || !strings.Contains(first, "1. Build.") || strings.Contains(first, "Troubleshooting") {
		t.Errorf("archived v1 = %q, %v", first, err)
	}
	if _, err := m.RecordFeedback("missing-skill", false, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing skill feedback error = %v", err)
	}
	// Keywords and structure survive feedback.
	got, _ := m.Get("deploy-site")
	if len(got.Keywords) != 1 || got.Keywords[0] != "deploy" || !strings.Contains(got.Body, "## Steps") {
		t.Errorf("skill damaged by feedback: %+v", got)
	}
}

func TestInsertBullet(t *testing.T) {
	body := "# T\n\n## Notes\n- first\n\n## Other\ntext"
	got := InsertBullet(body, "## Notes", "- second")
	if strings.Index(got, "- first") > strings.Index(got, "- second") || strings.Index(got, "- second") > strings.Index(got, "## Other") {
		t.Errorf("bullet inserted in the wrong place:\n%s", got)
	}
	got2 := InsertBullet("# T\n\nbody", "## New", "- item")
	if !strings.HasSuffix(got2, "## New\n\n- item") {
		t.Errorf("new heading not appended:\n%s", got2)
	}
	// Empty section with a blank line after the heading.
	got3 := InsertBullet("# T\n\n## Notes\n\n## Tail\n", "## Notes", "- item")
	if !strings.Contains(got3, "## Notes\n- item") || !strings.Contains(got3, "## Tail") {
		t.Errorf("empty section insert:\n%s", got3)
	}
	if strings.Index(got3, "- item") > strings.Index(got3, "## Tail") {
		t.Errorf("item leaked into the next section:\n%s", got3)
	}
}

func TestLooksLikeCorrection(t *testing.T) {
	yes := []string{"no, use the other file", "wrong tool", "actually run make", "not right", "Correction: use X", "instead of that"}
	for _, s := range yes {
		if !looksLikeCorrection(s) {
			t.Errorf("looksLikeCorrection(%q) = false, want true", s)
		}
	}
	no := []string{"", "build failed after the change", "the tests timed out"}
	for _, s := range no {
		if looksLikeCorrection(s) {
			t.Errorf("looksLikeCorrection(%q) = true, want false", s)
		}
	}
}
