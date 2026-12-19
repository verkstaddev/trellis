package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMarkdownToleratesSpecFrontMatter(t *testing.T) {
	raw := `---
name: spec-skill
description: >-
  Releases a new version.
  Runs the checks first.
metadata:
  author: someone
  tags:
    - release
license: MIT
keywords:
  - release
  - changelog
---
# Steps

1. Run the tests.
`
	sk, err := ParseMarkdown(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sk.Name != "spec-skill" {
		t.Errorf("name = %q", sk.Name)
	}
	if !strings.Contains(sk.Description, "Releases a new version.") || !strings.Contains(sk.Description, "Runs the checks first.") {
		t.Errorf("folded description = %q", sk.Description)
	}
	if len(sk.Keywords) != 2 || sk.Keywords[0] != "release" || sk.Keywords[1] != "changelog" {
		t.Errorf("keywords = %v, want [release changelog]", sk.Keywords)
	}
	if !strings.Contains(sk.Body, "Run the tests.") {
		t.Errorf("body = %q", sk.Body)
	}
}

func TestParseMarkdownLiteralBlockAndLongDescription(t *testing.T) {
	desc := strings.Repeat("word ", 150) // 750 chars, allowed by the spec
	raw := "---\nname: long-desc\ndescription: " + desc + "\n---\nbody\n"
	if _, err := ParseMarkdown(raw); err != nil {
		t.Fatalf("750-char description should be valid: %v", err)
	}
	raw = "---\nname: block-desc\ndescription: |\n  line one\n  line two\n---\nbody\n"
	sk, err := ParseMarkdown(raw)
	if err != nil {
		t.Fatalf("literal block: %v", err)
	}
	if !strings.Contains(sk.Description, "line one") || !strings.Contains(sk.Description, "line two") {
		t.Errorf("literal description = %q", sk.Description)
	}
}

func TestProblemsReportsBrokenFolders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	m := New(dir)
	if _, err := m.Save(Skill{Name: "good-skill", Description: "Good", Body: "Do the thing."}, ""); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken-skill")
	if err := os.MkdirAll(broken, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "SKILL.md"), []byte("no front matter"), 0o600); err != nil {
		t.Fatal(err)
	}
	badName := filepath.Join(dir, "Bad_Name")
	if err := os.MkdirAll(badName, 0o700); err != nil {
		t.Fatal(err)
	}
	list, err := m.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %v, %v", list, err)
	}
	problems := m.Problems()
	if len(problems) != 2 {
		t.Fatalf("Problems = %v, want 2 entries", problems)
	}
	joined := strings.Join(problems, "\n")
	if !strings.Contains(joined, "broken-skill") || !strings.Contains(joined, "Bad_Name") {
		t.Errorf("Problems = %v", problems)
	}
}
