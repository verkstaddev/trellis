package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/auzzybuilds/trellis/internal/llm"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "sub", "trellis.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestOpenAndPragmas(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trellis.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Path() != path {
		t.Errorf("Path = %q", st.Path())
	}
	var fk, jm string
	_ = st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	_ = st.db.QueryRow(`PRAGMA journal_mode`).Scan(&jm)
	if fk != "1" {
		t.Errorf("foreign_keys = %q", fk)
	}
	if !strings.EqualFold(jm, "wal") {
		t.Errorf("journal_mode = %q", jm)
	}
	// Re-opening an existing database works and keeps data.
	if _, err := st.CreateSession("persist", "Persist", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.GetSession("persist"); err != nil {
		t.Fatalf("session lost after reopen: %v", err)
	}
	if _, err := Open(filepath.Join(dir, "missing-dir", "x.db")); err != nil {
		t.Fatalf("Open should create parent dirs: %v", err)
	}
	closed, _ := Open(path)
	_ = closed.Close()
	if err := closed.Close(); err == nil {
		// sql.DB.Close is idempotent; just make sure it does not panic.
		_ = err
	}
}

func TestSessions(t *testing.T) {
	st := openTest(t)
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	if _, err := st.CreateSession("", "x", "cli"); err == nil {
		t.Error("empty id should fail")
	}
	s, err := st.CreateSession("s1", "First session", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "s1" || s.Title != "First session" || s.Platform != "cli" || s.Turns != 0 || s.MessageCount != 0 {
		t.Errorf("created = %+v", s)
	}
	if !s.CreatedAt.Equal(now) || !s.UpdatedAt.Equal(now) {
		t.Errorf("timestamps = %v / %v", s.CreatedAt, s.UpdatedAt)
	}
	if _, err := st.CreateSession("s1", "dup", "cli"); err == nil {
		t.Error("duplicate id should fail")
	}
	// EnsureSession is get-or-create.
	got, err := st.EnsureSession("s1", "Ignored", "discord")
	if err != nil || got.Title != "First session" || got.Platform != "cli" {
		t.Fatalf("EnsureSession existing = %+v, %v", got, err)
	}
	got2, err := st.EnsureSession("s2", "Second session", "telegram")
	if err != nil || got2.Title != "Second session" || got2.Platform != "telegram" {
		t.Fatalf("EnsureSession new = %+v, %v", got2, err)
	}
	if _, err := st.GetSession("nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("missing session error = %v", err)
	}
	if err := st.SetSessionTitle("s1", "Renamed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSessionTitle("nope", "x"); err == nil {
		t.Error("renaming a missing session should fail")
	}
	if err := st.SetSessionSummary("s1", "A summary"); err != nil {
		t.Fatal(err)
	}
	turns, err := st.AddTurn("s1")
	if err != nil || turns != 1 {
		t.Fatalf("AddTurn = %d, %v", turns, err)
	}
	if turns, _ = st.AddTurn("s1"); turns != 2 {
		t.Errorf("second AddTurn = %d", turns)
	}
	if _, err := st.AddTurn("nope"); err == nil {
		t.Error("AddTurn on a missing session should fail")
	}
	if _, err := st.AddMessage("s1", llm.Message{Role: llm.RoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	after, _ := st.GetSession("s1")
	if after.Title != "Renamed" || after.Summary != "A summary" || after.Turns != 2 || after.MessageCount != 1 {
		t.Errorf("session after updates = %+v", after)
	}
	// ListSessions is ordered by most recent update.
	now = now.Add(time.Hour)
	if _, err := st.AddMessage("s2", llm.Message{Role: llm.RoleUser, Content: "newer"}); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListSessions(10)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListSessions = %+v, %v", list, err)
	}
	if list[0].ID != "s2" {
		t.Errorf("most recently updated session should come first: %+v", list)
	}
	if limited, _ := st.ListSessions(1); len(limited) != 1 {
		t.Errorf("limit ignored: %d", len(limited))
	}
	if zero, _ := st.ListSessions(0); len(zero) != 2 {
		t.Errorf("limit 0 should mean default, got %d", len(zero))
	}
	// Foreign key cascade removes messages with the session.
	if err := st.DeleteSession("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSession("s1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("session still present: %v", err)
	}
	if msgs, _ := st.ListMessages("s1"); len(msgs) != 0 {
		t.Errorf("messages not cascaded: %+v", msgs)
	}
	if err := st.DeleteSession("s1"); err == nil {
		t.Error("deleting a missing session should fail")
	}
}

func TestMessagesAndSearch(t *testing.T) {
	st := openTest(t)
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	_, _ = st.CreateSession("chat", "Deploy notes", "cli")
	_, _ = st.CreateSession("other", "Unrelated", "discord")

	u1, err := st.AddMessage("chat", llm.Message{Role: llm.RoleUser, Content: "How do I deploy the widget service?"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.AddMessage("chat", llm.Message{Role: llm.RoleAssistant, Content: "", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: `{"path":"deploy.md"}`}}})
	_, _ = st.AddMessage("chat", llm.Message{Role: llm.RoleTool, Content: "run make deploy", ToolCallID: "c1", Name: "read_file"})
	a4, _ := st.AddMessage("chat", llm.Message{Role: llm.RoleAssistant, Content: "Run make deploy to ship it."})
	_, _ = st.AddMessage("other", llm.Message{Role: llm.RoleUser, Content: "deploy the other thing"})

	msgs, err := st.ListMessages("chat")
	if err != nil || len(msgs) != 4 {
		t.Fatalf("ListMessages = %d, %v", len(msgs), err)
	}
	if msgs[0].ID != u1 || msgs[0].Message.Role != llm.RoleUser || msgs[0].Message.Content != "How do I deploy the widget service?" {
		t.Errorf("first message = %+v", msgs[0])
	}
	if !msgs[0].CreatedAt.Equal(now) {
		t.Errorf("created = %v", msgs[0].CreatedAt)
	}
	if len(msgs[1].Message.ToolCalls) != 1 || msgs[1].Message.ToolCalls[0].Name != "read_file" || msgs[1].Message.ToolCalls[0].Arguments != `{"path":"deploy.md"}` {
		t.Errorf("tool call round trip = %+v", msgs[1].Message)
	}
	if msgs[2].Message.ToolCallID != "c1" || msgs[2].Message.Name != "read_file" {
		t.Errorf("tool message round trip = %+v", msgs[2].Message)
	}
	if _, err := st.AddMessage("missing", llm.Message{Role: llm.RoleUser, Content: "x"}); err == nil {
		t.Error("message to a missing session should fail")
	}

	hits, err := st.SearchMessages("widget deploy", 10)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search = %+v, %v", hits, err)
	}
	if hits[0].SessionID != "chat" || hits[0].SessionTitle != "Deploy notes" {
		t.Errorf("hit = %+v", hits[0])
	}
	// Only the first user message contains both "widget" and "deploy".
	if len(hits) != 1 || !strings.Contains(hits[0].Snippet, "[widget]") {
		t.Errorf("hits = %+v", hits)
	}
	// Every word must match: "widget unrelated" finds nothing.
	if hits, _ := st.SearchMessages("widget unrelated", 10); len(hits) != 0 {
		t.Errorf("AND search = %+v", hits)
	}
	// Prefix match works.
	if hits, _ := st.SearchMessages("deplo", 10); len(hits) == 0 {
		t.Error("prefix search found nothing")
	}
	// Limit works.
	if hits, _ := st.SearchMessages("deploy", 1); len(hits) != 1 {
		t.Errorf("limit = %d", len(hits))
	}
	// Empty and punctuation-only queries return nothing without error.
	if hits, err := st.SearchMessages("   ", 5); err != nil || hits != nil {
		t.Errorf("empty search = %+v, %v", hits, err)
	}
	if hits, err := st.SearchMessages("!!! ***", 5); err != nil || hits != nil {
		t.Errorf("punct search = %+v, %v", hits, err)
	}
	// Queries with quotes and operators do not break FTS syntax.
	if _, err := st.SearchMessages(`"unterminated OR (`, 5); err != nil {
		t.Errorf("hostile query error = %v", err)
	}
	if hits, _ := st.SearchMessages("deploy run", 10); len(hits) != 2 {
		t.Errorf("deploy run = %+v", hits)
	}
	// FTS operators are treated as plain words, so this is an AND that matches nothing.
	if hits, err := st.SearchMessages("deploy OR run", 10); err != nil || len(hits) != 0 {
		t.Errorf("deploy OR run = %+v, %v", hits, err)
	}
	// Deleting from a message id removes it and later ones.
	removed, err := st.DeleteMessagesFrom("chat", a4)
	if err != nil || removed != 1 {
		t.Fatalf("DeleteMessagesFrom = %d, %v", removed, err)
	}
	left, _ := st.ListMessages("chat")
	if len(left) != 3 {
		t.Errorf("messages left = %d", len(left))
	}
	if hits, _ := st.SearchMessages("ship", 10); len(hits) != 0 {
		t.Errorf("deleted message still indexed: %+v", hits)
	}
	// ClearMessages empties a session.
	cleared, err := st.ClearMessages("chat")
	if err != nil || cleared != 3 {
		t.Fatalf("ClearMessages = %d, %v", cleared, err)
	}
	if left, _ := st.ListMessages("chat"); len(left) != 0 {
		t.Errorf("messages left after clear = %d", len(left))
	}
}

func TestTrimMessages(t *testing.T) {
	st := openTest(t)
	_, _ = st.CreateSession("s", "Trim", "cli")
	for i := 0; i < 10; i++ {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		if _, err := st.AddMessage("s", llm.Message{Role: role, Content: "message"}); err != nil {
			t.Fatal(err)
		}
	}
	// Keeping zero or a negative number is a no-op.
	if n, err := st.TrimMessages("s", 0); err != nil || n != 0 {
		t.Fatalf("TrimMessages(0) = %d, %v", n, err)
	}
	// Trimming to at least the message count removes nothing.
	if n, _ := st.TrimMessages("s", 10); n != 0 {
		t.Errorf("Trim(10) removed %d", n)
	}
	if n, _ := st.TrimMessages("s", 99); n != 0 {
		t.Errorf("Trim(99) removed %d", n)
	}
	// Trim to 4 keeps the newest 4 messages.
	n, err := st.TrimMessages("s", 4)
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := st.ListMessages("s")
	if len(msgs) != 4 || n != 6 {
		t.Fatalf("after trim: %d messages, removed %d", len(msgs), n)
	}
	if msgs[0].Message.Role != llm.RoleUser {
		t.Errorf("trim should start on a user message, got %s", msgs[0].Message.Role)
	}
	if msgs[len(msgs)-1].ID <= msgs[0].ID {
		t.Error("kept messages are not the newest ones")
	}
	// Trimming again to the same size removes nothing.
	if n, _ := st.TrimMessages("s", 4); n != 0 {
		t.Errorf("second Trim(4) removed %d", n)
	}
	// A cutoff that lands on an assistant message moves back to the user turn,
	// so a turn is never split and nothing is removed here.
	if n, _ := st.TrimMessages("s", 3); n != 0 {
		t.Errorf("Trim(3) removed %d, want 0", n)
	}
	if left, _ := st.ListMessages("s"); len(left) != 4 {
		t.Errorf("Trim(3) changed the message count to %d", len(left))
	}
	// Trim to 1 removes everything but the newest user turn (2 messages).
	n, err = st.TrimMessages("s", 1)
	if err != nil || n != 2 {
		t.Fatalf("Trim(1) = %d, %v", n, err)
	}
	if left, _ := st.ListMessages("s"); len(left) != 2 {
		t.Errorf("after Trim(1) count = %d", len(left))
	}
}

func TestUsageAndToolCalls(t *testing.T) {
	st := openTest(t)
	_, _ = st.CreateSession("s1", "One", "cli")
	_, _ = st.CreateSession("s2", "Two", "discord")
	if err := st.AddUsage("s1", "model-a", llm.Usage{PromptTokens: 10, CompletionTokens: 5}); err != nil {
		t.Fatal(err)
	}
	_ = st.AddUsage("s1", "model-a", llm.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30})
	_ = st.AddUsage("s2", "model-b", llm.Usage{PromptTokens: 1, CompletionTokens: 2})
	tot, err := st.Totals()
	if err != nil {
		t.Fatal(err)
	}
	if tot.Calls != 3 || tot.PromptTokens != 31 || tot.CompletionTokens != 17 || tot.TotalTokens != 48 {
		t.Errorf("Totals = %+v", tot)
	}
	s1, _ := st.SessionTotals("s1")
	if s1.Calls != 2 || s1.TotalTokens != 45 {
		t.Errorf("SessionTotals = %+v", s1)
	}
	if empty, _ := st.SessionTotals("none"); empty.Calls != 0 {
		t.Errorf("missing session totals = %+v", empty)
	}
	byModel, _ := st.UsageByModel()
	if len(byModel) != 2 || byModel[0].Name != "model-a" || byModel[0].Count != 45 {
		t.Errorf("UsageByModel = %+v", byModel)
	}

	_, _ = st.AddToolCall(ToolCallRecord{SessionID: "s1", Step: 1, Name: "read_file", Input: `{"path":"a"}`, Output: "content", DurationMS: 12})
	_, _ = st.AddToolCall(ToolCallRecord{SessionID: "s1", Step: 2, Name: "read_file", Input: `{"path":"b"}`, Output: "boom", IsError: true, DurationMS: 3})
	_, _ = st.AddToolCall(ToolCallRecord{SessionID: "s2", Step: 1, Name: "shell", Input: `{"command":"ls"}`, Output: "files"})
	calls, err := st.ListToolCalls("s1", 10)
	if err != nil || len(calls) != 2 {
		t.Fatalf("ListToolCalls = %+v, %v", calls, err)
	}
	if calls[0].Name != "read_file" || calls[0].IsError || calls[0].DurationMS != 12 || calls[1].Output != "boom" || !calls[1].IsError {
		t.Errorf("calls = %+v", calls)
	}
	if one, _ := st.ListToolCalls("s1", 1); len(one) != 1 {
		t.Errorf("limit ignored: %d", len(one))
	}
	if all, _ := st.ListToolCalls("", 10); len(all) != 3 {
		t.Errorf("empty session should list all: %d", len(all))
	}
	if none, _ := st.ListToolCalls("", 0); len(none) != 3 {
		t.Errorf("limit 0 should default, got %d", len(none))
	}
	usage, _ := st.ToolUsage()
	if len(usage) != 2 || usage[0].Name != "read_file" || usage[0].Count != 2 {
		t.Errorf("ToolUsage = %+v", usage)
	}
	errs, _ := st.ToolErrors()
	if len(errs) != 1 || errs[0].Name != "read_file" || errs[0].Count != 1 {
		t.Errorf("ToolErrors = %+v", errs)
	}
}

func TestMemories(t *testing.T) {
	st := openTest(t)
	if n, err := st.MemoryCount(); err != nil || n != 0 {
		t.Fatalf("MemoryCount = %d, %v", n, err)
	}
	m, err := st.UpsertMemory("user", "editor", "Neovim")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID == 0 || m.Kind != "user" || m.Key != "editor" || m.Content != "Neovim" {
		t.Errorf("memory = %+v", m)
	}
	m2, err := st.UpsertMemory("user", "editor", "Helix with plugins")
	if err != nil {
		t.Fatal(err)
	}
	if m2.ID != m.ID {
		t.Errorf("upsert should keep the same row: %d vs %d", m.ID, m2.ID)
	}
	_, _ = st.UpsertMemory("work", "project", "Trellis agent")
	_, _ = st.UpsertMemory("user", "timezone", "UTC+10")
	all, err := st.ListMemories("")
	if err != nil || len(all) != 3 {
		t.Fatalf("ListMemories = %+v, %v", all, err)
	}
	user, _ := st.ListMemories("user")
	if len(user) != 2 {
		t.Errorf("user memories = %+v", user)
	}
	work, _ := st.ListMemories("work")
	if len(work) != 1 || work[0].Key != "project" {
		t.Errorf("work memories = %+v", work)
	}
	// Search sees the new content and not the old one.
	hits, err := st.SearchMemories("helix", 10)
	if err != nil || len(hits) != 1 || hits[0].Key != "editor" || !strings.Contains(hits[0].Content, "Helix") {
		t.Fatalf("search helix = %+v, %v", hits, err)
	}
	if hits, _ := st.SearchMemories("neovim", 10); len(hits) != 0 {
		t.Errorf("old content still indexed: %+v", hits)
	}
	if hits, _ := st.SearchMemories("trell", 10); len(hits) != 1 || hits[0].Key != "project" {
		t.Errorf("prefix search = %+v", hits)
	}
	if hits, _ := st.SearchMemories("", 10); hits != nil {
		t.Errorf("empty search = %+v", hits)
	}
	if n, _ := st.MemoryCount(); n != 3 {
		t.Errorf("MemoryCount = %d", n)
	}
	// Forget.
	ok, err := st.ForgetMemory("user", "editor")
	if err != nil || !ok {
		t.Fatalf("ForgetMemory = %v, %v", ok, err)
	}
	ok, _ = st.ForgetMemory("user", "editor")
	if ok {
		t.Error("second forget should report false")
	}
	if hits, _ := st.SearchMemories("helix", 10); len(hits) != 0 {
		t.Errorf("forgotten fact still indexed: %+v", hits)
	}
}

func TestConversationLinks(t *testing.T) {
	st := openTest(t)
	_, _ = st.CreateSession("sA", "A", "telegram")
	_, _ = st.CreateSession("sB", "B", "discord")
	if got, err := st.LookupConversation("telegram", "42"); err != nil || got != "" {
		t.Fatalf("missing link = %q, %v", got, err)
	}
	if err := st.LinkConversation("telegram", "42", "sA"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.LookupConversation("telegram", "42"); got != "sA" {
		t.Errorf("lookup = %q", got)
	}
	// Updating the link replaces the session.
	if err := st.LinkConversation("telegram", "42", "sB"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.LookupConversation("telegram", "42"); got != "sB" {
		t.Errorf("updated lookup = %q", got)
	}
	// Platform is part of the key.
	if got, _ := st.LookupConversation("discord", "42"); got != "" {
		t.Errorf("other platform lookup = %q", got)
	}
}

func TestCronJobs(t *testing.T) {
	st := openTest(t)
	now := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	future := now.Add(time.Hour)
	job := CronJob{ID: "job1", Schedule: "0 9 * * *", Prompt: "summarize the news", Deliver: "local", Missed: "inherit", Enabled: true, NextRun: future}
	if err := st.AddCronJob(job); err != nil {
		t.Fatal(err)
	}
	if err := st.AddCronJob(job); err == nil {
		t.Error("duplicate cron job id should fail")
	}
	got, err := st.GetCronJob("job1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Prompt != "summarize the news" || got.Schedule != "0 9 * * *" || !got.Enabled || !got.NextRun.Equal(future) || !got.CreatedAt.Equal(now) {
		t.Errorf("job = %+v", got)
	}
	if _, err := st.GetCronJob("missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("missing job error = %v", err)
	}
	// Defaults on add.
	if err := st.AddCronJob(CronJob{ID: "job2", Schedule: "* * * * *", Prompt: "p", Enabled: false}); err != nil {
		t.Fatal(err)
	}
	j2, _ := st.GetCronJob("job2")
	if j2.Deliver != "local" || j2.Missed != "inherit" || j2.Enabled {
		t.Errorf("defaults = %+v", j2)
	}
	list, err := st.ListCronJobs()
	if err != nil || len(list) != 2 || list[0].ID != "job1" {
		t.Fatalf("ListCronJobs = %+v, %v", list, err)
	}
	// Update.
	job.Enabled = false
	job.Prompt = "updated prompt"
	job.Skill = "deploy-site"
	job.Deliver = "telegram"
	job.Missed = "skip"
	if err := st.UpdateCronJob(job); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetCronJob("job1")
	if got.Enabled || got.Prompt != "updated prompt" || got.Skill != "deploy-site" || got.Deliver != "telegram" || got.Missed != "skip" {
		t.Errorf("updated job = %+v", got)
	}
	if err := st.UpdateCronJob(CronJob{ID: "none", Schedule: "* * * * *", Prompt: "x"}); err == nil {
		t.Error("updating a missing job should fail")
	}
	// Run tracking.
	ran := now.Add(2 * time.Hour)
	if err := st.SetCronRun("job1", now, ran); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetCronJob("job1")
	if !got.LastRun.Equal(now) || !got.NextRun.Equal(ran) {
		t.Errorf("run times = %v / %v", got.LastRun, got.NextRun)
	}
	if err := st.SetCronRun("missing", now, ran); err == nil {
		t.Error("SetCronRun on a missing job should fail")
	}
	if err := st.RecordCronRun("job1", now, ran, true, "all good"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCronRun("job1", ran, ran.Add(time.Minute), false, "failed badly"); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListCronRuns("job1", 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if runs[0].Output != "failed badly" || runs[0].OK || runs[1].Output != "all good" || !runs[1].OK {
		t.Errorf("runs order/content = %+v", runs)
	}
	if one, _ := st.ListCronRuns("job1", 1); len(one) != 1 {
		t.Errorf("run limit ignored")
	}
	if all, _ := st.ListCronRuns("", 10); len(all) != 2 {
		t.Errorf("all runs = %d", len(all))
	}
	// Remove cascades runs.
	ok, err := st.RemoveCronJob("job1")
	if err != nil || !ok {
		t.Fatalf("RemoveCronJob = %v, %v", ok, err)
	}
	ok, _ = st.RemoveCronJob("job1")
	if ok {
		t.Error("second remove should report false")
	}
	if runs, _ := st.ListCronRuns("job1", 10); len(runs) != 0 {
		t.Errorf("runs not cascaded: %+v", runs)
	}
}

func TestSkillUsageKVAndCounts(t *testing.T) {
	st := openTest(t)
	_, _ = st.CreateSession("s1", "One", "cli")
	_, _ = st.AddMessage("s1", llm.Message{Role: llm.RoleUser, Content: "hi"})
	_, _ = st.AddToolCall(ToolCallRecord{SessionID: "s1", Name: "list_dir"})
	_, _ = st.UpsertMemory("user", "k", "v")
	_ = st.AddCronJob(CronJob{ID: "j", Schedule: "* * * * *", Prompt: "p", Enabled: true})
	c, err := st.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if c.Sessions != 1 || c.Messages != 1 || c.ToolCalls != 1 || c.Memories != 1 || c.CronJobs != 1 {
		t.Errorf("Counts = %+v", c)
	}

	if err := st.RecordSkillUse("deploy-site", "s1", "used"); err != nil {
		t.Fatal(err)
	}
	_ = st.RecordSkillUse("deploy-site", "s1", "")
	_ = st.RecordSkillUse("deploy-site", "s2", "failed")
	_ = st.RecordSkillUse("typo-fix", "s1", "used")
	outcomes, err := st.SkillUsageOutcomes()
	if err != nil {
		t.Fatal(err)
	}
	if outcomes["deploy-site"]["used"] != 2 || outcomes["deploy-site"]["failed"] != 1 || outcomes["typo-fix"]["used"] != 1 {
		t.Errorf("outcomes = %+v", outcomes)
	}

	if v, err := st.GetKV("missing"); err != nil || v != "" {
		t.Fatalf("missing kv = %q, %v", v, err)
	}
	_ = st.SetKV("last_model", "model-a")
	_ = st.SetKV("last_model", "model-b")
	if v, _ := st.GetKV("last_model"); v != "model-b" {
		t.Errorf("kv = %q", v)
	}
	_ = st.DeleteKV("last_model")
	if v, _ := st.GetKV("last_model"); v != "" {
		t.Errorf("kv after delete = %q", v)
	}
}

func TestConcurrentWrites(t *testing.T) {
	st := openTest(t)
	_, _ = st.CreateSession("shared", "Shared", "cli")
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := st.AddMessage("shared", llm.Message{Role: llm.RoleUser, Content: "concurrent message"}); err != nil {
					errs <- err
				}
				if _, err := st.EnsureSession("shared", "Shared", "cli"); err != nil {
					errs <- err
				}
				if _, err := st.UpsertMemory("work", "counter", "value"); err != nil {
					errs <- err
				}
				if err := st.AddUsage("shared", "m", llm.Usage{PromptTokens: 1}); err != nil {
					errs <- err
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write error: %v", err)
	}
	msgs, _ := st.ListMessages("shared")
	if len(msgs) != 40 {
		t.Errorf("messages = %d, want 40", len(msgs))
	}
	sessions, _ := st.ListSessions(10)
	if len(sessions) != 1 {
		t.Errorf("sessions = %d, want 1", len(sessions))
	}
}

func TestOpenWithClock(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	st, err := OpenWithClock(filepath.Join(t.TempDir(), "c.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := st.CreateSession("clock", "Clock", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if !s.CreatedAt.Equal(now) {
		t.Errorf("created = %v, want %v", s.CreatedAt, now)
	}
}
