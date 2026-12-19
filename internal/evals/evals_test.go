package evals

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/auzzybuilds/trellis/internal/provider"
)

func TestBuiltinScenariosAreWellFormed(t *testing.T) {
	scenarios := Builtin()
	if len(scenarios) != 6 {
		t.Fatalf("builtin scenarios = %d, want 6", len(scenarios))
	}
	seen := map[string]bool{}
	for _, sc := range scenarios {
		if sc.ID == "" || sc.Name == "" || sc.Prompt == "" {
			t.Errorf("scenario missing identity: %+v", sc)
		}
		if seen[sc.ID] {
			t.Errorf("duplicate scenario id %q", sc.ID)
		}
		seen[sc.ID] = true
		if len(sc.Steps) == 0 || len(sc.Checks) == 0 {
			t.Errorf("scenario %s needs steps and checks", sc.ID)
		}
		if sc.Skill != "" {
			if !strings.Contains(sc.Skill, "name:") || !strings.Contains(sc.Skill, "---") {
				t.Errorf("scenario %s skill is not SKILL.md format", sc.ID)
			}
			if sc.ReusePrompt == "" || len(sc.ReuseChecks) == 0 {
				t.Errorf("scenario %s should have a reuse run", sc.ID)
			}
		}
		allowed := map[string]bool{
			"final_contains": true, "final_not_contains": true, "file_exists": true, "file_not_exists": true,
			"file_equals": true, "file_contains": true, "file_not_contains": true, "tool_called": true,
			"tool_not_called": true, "max_tool_calls": true, "min_tool_calls": true, "skill_drafted": true, "no_skill_drafted": true,
		}
		for _, c := range append(append([]Check{}, sc.Checks...), sc.ReuseChecks...) {
			if !allowed[c.Type] {
				t.Errorf("scenario %s uses unknown check type %q", sc.ID, c.Type)
			}
			if c.Path != "" && filepath.IsAbs(c.Path) {
				t.Errorf("scenario %s check path must be relative: %q", sc.ID, c.Path)
			}
		}
		// Every check path must be seeded or written by a step.
		written := map[string]bool{}
		for path := range sc.Seed {
			written[path] = true
		}
		for path := range sc.ReuseSeed {
			written[path] = true
		}
		collectWrites := func(steps []provider.ScriptStep) {
			for _, st := range steps {
				for _, c := range st.ToolCalls {
					if c.Name == "write_file" {
						var args struct {
							Path string `json:"path"`
						}
						if json.Unmarshal(c.Arguments, &args) == nil && args.Path != "" {
							written[args.Path] = true
						}
					}
				}
			}
		}
		collectWrites(sc.Steps)
		collectWrites(sc.ReuseSteps)
		for _, c := range sc.Checks {
			if (c.Type == "file_exists" || c.Type == "file_contains" || c.Type == "file_equals") && c.Path != "" && !written[c.Path] {
				t.Errorf("scenario %s checks %s but no seed or write creates it", sc.ID, c.Path)
			}
		}
	}
}

func TestRunBuiltin(t *testing.T) {
	rep, err := Run(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tasks != 6 || rep.Passed != 6 {
		text := FormatReport(rep)
		t.Fatalf("builtin evals: %d/%d passed\n%s", rep.Passed, rep.Tasks, text)
	}
	if rep.PassRate != 100 {
		t.Errorf("pass rate = %v", rep.PassRate)
	}
	if rep.AvgToolCalls <= 0 || rep.TotalToolCalls <= 0 {
		t.Errorf("tool call stats = %v / %d", rep.AvgToolCalls, rep.TotalToolCalls)
	}
	if rep.SkillsDrafted != 4 {
		t.Errorf("skills drafted = %d, want 4", rep.SkillsDrafted)
	}
	if rep.ReuseCases != 4 || rep.Reused != 4 || rep.ReuseRate != 100 {
		t.Errorf("reuse = %d/%d (%v)", rep.Reused, rep.ReuseCases, rep.ReuseRate)
	}
	for _, r := range rep.Results {
		if !r.Passed {
			t.Errorf("scenario %s failed: %v", r.ID, r.Failures)
		}
		if r.ReuseRun && (!r.SkillMatched || !r.ReusePassed) {
			t.Errorf("scenario %s reuse failed (matched=%v passed=%v)", r.ID, r.SkillMatched, r.ReusePassed)
		}
		if r.DurationMS < 0 {
			t.Errorf("scenario %s duration = %d", r.ID, r.DurationMS)
		}
	}
	text := FormatReport(rep)
	for _, want := range []string{"SCENARIO", "RESULT", "STEPS", "TOOLS", "SKILL", "REUSE", "NOTE", "Tasks: 6", "Passed: 6 (100.0%)", "Avg tool calls/task:", "Skills drafted: 4", "Skill reuse: 4/4 (100.0%)", "readme-writer", "pass"} {
		if !strings.Contains(text, want) {
			t.Errorf("report missing %q:\n%s", want, text)
		}
	}
}

func TestRunCustomScenarios(t *testing.T) {
	// A failing scenario reports each failure and does not stop the run.
	failing := Scenario{
		ID: "failing", Name: "Failing checks",
		Prompt: "Write the greeting file.",
		Steps:  []provider.ScriptStep{{ToolCalls: []provider.ScriptCall{{Name: "write_file", Arguments: mustRaw(map[string]string{"path": "greet.txt", "content": "hello"})}}}, {Text: "wrote it"}},
		Checks: []Check{
			{Type: "file_equals", Path: "greet.txt", Text: "goodbye"},
			{Type: "final_contains", Text: "missing phrase"},
			{Type: "tool_called", Name: "shell"},
			{Type: "tool_not_called", Name: "write_file"},
			{Type: "max_tool_calls", Num: 0},
			{Type: "min_tool_calls", Num: 5},
			{Type: "file_exists", Path: "nope.txt"},
			{Type: "file_not_exists", Path: "greet.txt"},
			{Type: "file_contains", Path: "greet.txt", Text: "absent"},
			{Type: "file_not_contains", Path: "greet.txt", Text: "hello"},
			{Type: "skill_drafted"},
			{Type: "final_not_contains", Text: "wrote it"},
			{Type: "bogus_check"},
		},
	}
	passing := Scenario{
		ID: "passing", Name: "Passing checks",
		Prompt: "Write a note and finish.",
		Steps: []provider.ScriptStep{
			{ToolCalls: []provider.ScriptCall{{Name: "write_file", Arguments: mustRaw(map[string]string{"path": "dir/note.txt", "content": "note body"})}}},
			{Text: "All done with the note."},
		},
		Checks: []Check{
			{Type: "file_exists", Path: "dir/note.txt"},
			{Type: "file_contains", Path: "dir/note.txt", Text: "note body"},
			{Type: "file_equals", Path: "dir/note.txt", Text: "note body"},
			{Type: "final_contains", Text: "All done"},
			{Type: "final_not_contains", Text: "never said"},
			{Type: "tool_called", Name: "write_file"},
			{Type: "tool_not_called", Name: "shell"},
			{Type: "min_tool_calls", Num: 1},
			{Type: "max_tool_calls", Num: 1},
			{Type: "no_skill_drafted"},
		},
	}
	rep, err := Run(context.Background(), Options{Scenarios: []Scenario{failing, passing}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tasks != 2 || rep.Passed != 1 || rep.PassRate != 50 {
		t.Errorf("report = %+v", rep)
	}
	if len(rep.Results) != 2 {
		t.Fatalf("results = %+v", rep.Results)
	}
	fr, pr := rep.Results[0], rep.Results[1]
	if fr.Passed || pr.Passed != true {
		t.Errorf("pass flags = %v / %v", fr.Passed, pr.Passed)
	}
	if len(fr.Failures) != 13 {
		t.Errorf("failure count = %d: %v", len(fr.Failures), fr.Failures)
	}
	for i, want := range []string{"mismatch", "final answer does not contain", "tool shell was not called", "tool write_file should not be called", "at most 0", "at least 5", "nope.txt is missing", "should not exist", "does not contain", "should not contain", "expected a drafted skill", "should not contain", "unknown check type"} {
		if i >= len(fr.Failures) || !strings.Contains(fr.Failures[i], want) {
			t.Errorf("failure %d = %q, want it to contain %q", i, fr.Failures[i], want)
		}
	}
	if fr.ToolCalls != 1 || pr.ToolCalls != 1 || pr.Final != "All done with the note." {
		t.Errorf("tool calls/final = %+v / %+v", fr, pr)
	}
	text := FormatReport(rep)
	if !strings.Contains(text, "FAIL") || !strings.Contains(text, "1/2") && !strings.Contains(text, "Passed: 1 (50.0%)") {
		t.Errorf("report text:\n%s", text)
	}
	if !strings.Contains(text, "failing") || !strings.Contains(text, "mismatch") {
		t.Errorf("report should show failing note:\n%s", text)
	}

	// A skill that does not match the reuse prompt reports reuse failure.
	noReuse := Scenario{
		ID: "no-reuse", Name: "Draft only",
		Prompt: "Do a unique one-off task about zebras.",
		Steps: []provider.ScriptStep{
			{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: mustRaw(map[string]any{"todos": []map[string]string{}})}}},
			{Text: "done"},
		},
		Skill:               "---\nname: zebra-task\ndescription: Zebra things\nkeywords: zebra\nversion: 1\n---\n\n# Zebra\n1. Do it.\n",
		Checks:              []Check{{Type: "skill_drafted"}},
		ReusePrompt:         "something completely different about penguins",
		ReuseSteps:          []provider.ScriptStep{{Text: "penguin answer"}},
		ReuseChecks:         []Check{{Type: "final_contains", Text: "penguin"}},
		MinStepsForLearning: 1,
	}
	rep2, err := Run(context.Background(), Options{Scenarios: []Scenario{noReuse}})
	if err != nil {
		t.Fatal(err)
	}
	r2 := rep2.Results[0]
	if r2.Passed || r2.DraftedSkill != "zebra-task" {
		t.Errorf("draft result = %+v", r2)
	}
	if len(r2.Failures) == 0 || !strings.Contains(r2.Failures[len(r2.Failures)-1], "reuse run did not match") {
		t.Errorf("expected a reuse mismatch failure: %v", r2.Failures)
	}
	if !r2.ReuseRun || r2.SkillMatched {
		t.Errorf("reuse should not have matched: %+v", r2)
	}
	if rep2.Passed != 0 {
		t.Errorf("a failed reuse run should fail the scenario: %+v", rep2)
	}
	if rep2.ReuseCases != 1 || rep2.Reused != 0 || rep2.ReuseRate != 0 {
		t.Errorf("reuse stats = %+v", rep2)
	}
	if txt := FormatReport(rep2); !strings.Contains(txt, "no") {
		t.Errorf("report should mark reuse as no:\n%s", txt)
	}
}

func TestRunReportsSetupProblems(t *testing.T) {
	// A scenario whose seed path cannot be created fails with a clear failure.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed with a path that works is covered elsewhere; here use a check against
	// an absolute path to make sure failures never panic.
	sc := Scenario{
		ID: "abs", Name: "Absolute check path",
		Prompt: "Say hello.",
		Steps:  []provider.ScriptStep{{Text: "hello"}},
		Checks: []Check{{Type: "final_contains", Text: "hello"}, {Type: "file_exists", Path: filepath.Join(dir, "missing")}},
	}
	rep, err := Run(context.Background(), Options{Scenarios: []Scenario{sc}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed != 0 || len(rep.Results[0].Failures) != 1 {
		t.Errorf("result = %+v", rep.Results[0])
	}
}

func TestFormatReportEmpty(t *testing.T) {
	text := FormatReport(Report{})
	if !strings.Contains(text, "SCENARIO") || !strings.Contains(text, "Tasks: 0") {
		t.Errorf("empty report = %q", text)
	}
	if !strings.Contains(text, "Avg tool calls/task: 0.00") || !strings.Contains(text, "Skill reuse: 0/0 (0.0%)") {
		t.Errorf("zero report stats = %q", text)
	}
}
