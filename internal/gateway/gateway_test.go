package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/backend"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/memory"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
	"github.com/auzzybuilds/trellis/internal/tools"
)

type procEnv struct {
	proc *Processor
	p    *provider.Mock
	st   *store.Store
	cfg  *config.Config
}

func newProcEnv(t *testing.T, allow map[string][]string, perChat bool) *procEnv {
	t.Helper()
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	os.MkdirAll(ws, 0o755)
	os.MkdirAll(home, 0o755)
	sb, err := security.NewSandbox(ws, home)
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := security.NewPolicy(security.ApprovalConfig{Default: security.ActionAllow})
	st, err := store.Open(filepath.Join(dir, "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sk := skills.New(filepath.Join(home, "skills"))
	mem := memory.New(st, home)
	rt := &tools.Runtime{Sandbox: sb, Policy: policy, Backend: &backend.Local{}, Memory: mem, Skills: sk, Store: st}
	p := provider.NewMock()
	r, err := agent.New(agent.Options{Provider: p, Model: "test-model", Registry: tools.Build(rt), Runtime: rt, Store: st, Skills: sk, Memory: mem, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Gateway.Allow = allow
	cfg.Gateway.PerChat = perChat
	proc := &Processor{Runner: r, Store: st, Memory: mem, Allow: allow, PerChat: perChat}
	return &procEnv{proc: proc, p: p, st: st, cfg: cfg}
}

type fakeTranscriber struct {
	text  string
	err   error
	calls int
	audio []byte
	name  string
}

func (f *fakeTranscriber) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	f.calls++
	f.audio = append([]byte(nil), audio...)
	f.name = filename
	return f.text, f.err
}

func TestAllowed(t *testing.T) {
	allow := map[string][]string{
		"telegram": {"12345", "@auzzy", "OtherUser"},
		"discord":  {"*"},
	}
	cases := []struct {
		name     string
		allow    map[string][]string
		platform string
		ids      []string
		want     bool
	}{
		{"numeric id", allow, "telegram", []string{"12345", "someone"}, true},
		{"username with at", allow, "telegram", []string{"999", "@auzzy"}, true},
		{"username without at", allow, "telegram", []string{"999", "auzzy"}, true},
		{"entry has at, id has at", allow, "telegram", []string{"@auzzy"}, true},
		{"case insensitive", allow, "telegram", []string{"otheruser"}, true},
		{"wildcard", allow, "discord", []string{"anything"}, true},
		{"not listed", allow, "telegram", []string{"777", "stranger"}, false},
		{"platform missing", allow, "slack", []string{"12345"}, false},
		{"nil allow", nil, "telegram", []string{"12345"}, false},
		{"empty list", map[string][]string{"telegram": {}}, "telegram", []string{"12345"}, false},
		{"empty ids", allow, "telegram", []string{"", " "}, false},
		{"no ids", allow, "telegram", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Allowed(tc.allow, tc.platform, tc.ids...); got != tc.want {
				t.Errorf("Allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSignVerifySecureEqual(t *testing.T) {
	body := []byte(`{"hello":"world"}`)
	sig := Sign("s3cret", body)
	if !strings.HasPrefix(sig, "sha256=") || len(sig) != 7+64 {
		t.Fatalf("signature = %q", sig)
	}
	if Sign("s3cret", body) != sig {
		t.Error("signature is not deterministic")
	}
	if Sign("other", body) == sig {
		t.Error("different secrets gave the same signature")
	}
	if !VerifySignature("s3cret", body, sig) {
		t.Error("valid signature rejected")
	}
	if !VerifySignature("s3cret", body, "  "+sig+" ") {
		t.Error("signature with surrounding spaces should pass")
	}
	if VerifySignature("s3cret", []byte("tampered"), sig) {
		t.Error("tampered body accepted")
	}
	if VerifySignature("wrong", body, sig) {
		t.Error("wrong secret accepted")
	}
	if VerifySignature("", body, sig) || VerifySignature("s3cret", body, "") {
		t.Error("empty secret or header accepted")
	}
	if !SecureEqual("abc", "abc") {
		t.Error("equal strings rejected")
	}
	if SecureEqual("abc", "abd") || SecureEqual("", "") || SecureEqual("abc", "") || SecureEqual("", "abc") {
		t.Error("unequal or empty strings accepted")
	}
}

func TestSplitMessage(t *testing.T) {
	if got := splitMessage("short", 10); len(got) != 1 || got[0] != "short" {
		t.Errorf("short split = %q", got)
	}
	if got := splitMessage("anything", 0); len(got) != 1 || got[0] != "anything" {
		t.Errorf("zero size split = %q", got)
	}
	got := splitMessage("abcdefghij", 4)
	if strings.Join(got, "") != "abcdefghij" || len(got) != 3 {
		t.Errorf("hard split = %q", got)
	}
	for _, part := range got {
		if len([]rune(part)) > 4 {
			t.Errorf("part too long: %q", part)
		}
	}
	// Prefers a newline near the end of the window.
	text := "line one\nline two\nline three"
	got = splitMessage(text, 20)
	if len(got) != 2 || got[0] != "line one\nline two" || got[1] != "line three" {
		t.Errorf("newline split = %q", got)
	}
	// Multi-byte runes are never split.
	uni := strings.Repeat("héllo ", 10)
	parts := splitMessage(uni, 7)
	joined := strings.Join(parts, "")
	if strings.ReplaceAll(joined, " ", "") != strings.ReplaceAll(uni, " ", "") {
		t.Errorf("unicode split lost data: %q", parts)
	}
	// No newlines near the end: hard cut.
	got = splitMessage("aaaaaaaaaaaaaaaaaaaa", 8)
	if len(got) != 3 {
		t.Errorf("no-newline split = %q", got)
	}
}

func TestSafeAudioExt(t *testing.T) {
	cases := map[string]string{
		"voice.ogg": ".ogg", "clip.MP3": ".mp3", "a.wav": ".wav",
		"": ".ogg", "noext": ".ogg", "weird.verylongext": ".ogg", "bad.og/g": ".ogg", "x.a-b": ".ogg",
	}
	for in, want := range cases {
		if got := safeAudioExt(in); got != want {
			t.Errorf("safeAudioExt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCommandTranscriber(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	dir := t.TempDir()
	ctx := context.Background()
	if _, err := NewCommandTranscriber("", dir).Transcribe(ctx, []byte("x"), "a.ogg"); err == nil {
		t.Error("empty command should fail")
	}
	// Placeholder form.
	out, err := NewCommandTranscriber("cat {file}", dir).Transcribe(ctx, []byte("hello voice"), "memo.ogg")
	if err != nil || out != "hello voice" {
		t.Fatalf("cat {file} = %q, %v", out, err)
	}
	// Appended path form.
	out, err = NewCommandTranscriber("cat", dir).Transcribe(ctx, []byte("second"), "memo.ogg")
	if err != nil || out != "second" {
		t.Errorf("cat appended = %q, %v", out, err)
	}
	// The temp file is removed afterwards.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("temp files left behind: %v", entries)
	}
	// Failing command surfaces stderr.
	if _, err := NewCommandTranscriber("sh -c 'echo boom >&2; exit 2'", dir).Transcribe(ctx, []byte("x"), "a.ogg"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failing command error = %v", err)
	}
	// Empty output is an error.
	if _, err := NewCommandTranscriber("true", dir).Transcribe(ctx, []byte("x"), "a.ogg"); err == nil || !strings.Contains(err.Error(), "no text") {
		t.Errorf("empty output error = %v", err)
	}
	// Timeout is reported.
	tc := NewCommandTranscriber("sh -c 'sleep 2'", dir)
	tc.Timeout = 80 * time.Millisecond
	if _, err := tc.Transcribe(ctx, []byte("x"), "a.ogg"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout error = %v", err)
	}
	// The command sees the audio file with its extension.
	tc2 := NewCommandTranscriber("sh -c 'cat \"$0\" > \"$1\"'", dir)
	_ = tc2
	cmdOut, err := NewCommandTranscriber("ls {file} | sed 's/.*\\.//'", dir).Transcribe(ctx, []byte("x"), "memo.mp3")
	if err != nil || cmdOut != "mp3" {
		t.Errorf("extension not preserved: %q, %v", cmdOut, err)
	}
}

func TestProcessorValidationAndAllowlist(t *testing.T) {
	ctx := context.Background()
	if _, err := (&Processor{}).Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "2", Text: "hi"}); err == nil {
		t.Error("unconfigured processor should fail")
	}
	env := newProcEnv(t, map[string][]string{"telegram": {"100"}}, false)
	reply, err := env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "999", Text: "hi"})
	if err != nil || !strings.Contains(reply, "not allowed") {
		t.Errorf("denied reply = %q, %v", reply, err)
	}
	if env.p.CallCount() != 0 {
		t.Error("provider called for a denied user")
	}
	// Allowed user gets a normal answer.
	reply, err = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "100", Username: "auzzy", Text: "hello"})
	if err != nil || reply != "Mock reply: hello" {
		t.Errorf("reply = %q, %v", reply, err)
	}
	// Empty message.
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "100", Text: "   "})
	if !strings.Contains(reply, "Send me a message") {
		t.Errorf("empty message reply = %q", reply)
	}
	// Unknown platform is denied by the allowlist.
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "slack", ChatID: "1", UserID: "100", Text: "hi"})
	if !strings.Contains(reply, "not allowed") {
		t.Errorf("unknown platform reply = %q", reply)
	}
}

func TestProcessorVoice(t *testing.T) {
	ctx := context.Background()
	env := newProcEnv(t, map[string][]string{"telegram": {"100"}}, false)
	tr := &fakeTranscriber{text: "transcribed words"}
	env.proc.Transcriber = tr
	reply, err := env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "5", UserID: "100", Audio: []byte("oggdata"), AudioName: "memo.ogg"})
	if err != nil {
		t.Fatal(err)
	}
	if reply != "Mock reply: transcribed words" {
		t.Errorf("voice reply = %q", reply)
	}
	if tr.calls != 1 || string(tr.audio) != "oggdata" || tr.name != "memo.ogg" {
		t.Errorf("transcriber call = %+v", tr)
	}
	// Voice plus caption combines both.
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "5", UserID: "100", Text: "from caption", Audio: []byte("x"), AudioName: "a.ogg"})
	if !strings.Contains(reply, "Mock reply:") {
		t.Errorf("voice+caption reply = %q", reply)
	}
	last := env.p.Requests()[len(env.p.Requests())-1]
	gotUser := last.Messages[len(last.Messages)-1].Content
	if gotUser != "transcribed words\nfrom caption" {
		t.Errorf("combined input = %q", gotUser)
	}
	// Transcriber failure is reported to the user.
	tr.err = errors.New("whisper missing")
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "5", UserID: "100", Audio: []byte("x")})
	if !strings.Contains(reply, "could not transcribe") || !strings.Contains(reply, "whisper missing") {
		t.Errorf("transcriber error reply = %q", reply)
	}
	// No transcriber configured.
	env.proc.Transcriber = nil
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "5", UserID: "100", Audio: []byte("x")})
	if !strings.Contains(reply, "no voice transcriber") {
		t.Errorf("missing transcriber reply = %q", reply)
	}
}

func TestProcessorSharedConversation(t *testing.T) {
	ctx := context.Background()
	env := newProcEnv(t, map[string][]string{"telegram": {"100"}, "discord": {"200"}, "webhook": {"*"}}, false)
	env.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1].Content
		return provider.Text("echo " + last), nil
	})
	if reply, _ := env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "tg-chat", UserID: "100", Text: "first from telegram"}); reply != "echo first from telegram" {
		t.Errorf("telegram reply = %q", reply)
	}
	if reply, _ := env.proc.Handle(ctx, Inbound{Platform: "discord", ChatID: "dc-chan", UserID: "200", Text: "second from discord"}); reply != "echo second from discord" {
		t.Errorf("discord reply = %q", reply)
	}
	if reply, _ := env.proc.Handle(ctx, Inbound{Platform: "webhook", ChatID: "hook", UserID: "u", Text: "third from webhook"}); reply != "echo third from webhook" {
		t.Errorf("webhook reply = %q", reply)
	}
	sessions, _ := env.st.ListSessions(10)
	if len(sessions) != 1 || sessions[0].ID != "shared" {
		t.Fatalf("sessions = %+v, want one shared session", sessions)
	}
	msgs, _ := env.st.ListMessages("shared")
	if len(msgs) != 6 {
		t.Fatalf("shared messages = %d, want 6", len(msgs))
	}
	// The third request saw the first two exchanges.
	reqs := env.p.Requests()
	last := reqs[len(reqs)-1]
	joined := ""
	for _, m := range last.Messages {
		joined += m.Content + "\n"
	}
	for _, want := range []string{"first from telegram", "second from discord", "third from webhook"} {
		if !strings.Contains(joined, want) {
			t.Errorf("shared history missing %q:\n%s", want, joined)
		}
	}
	// Links map each chat to the shared session.
	for _, tc := range []struct{ p, c string }{{"telegram", "tg-chat"}, {"discord", "dc-chan"}, {"webhook", "hook"}} {
		if got, _ := env.st.LookupConversation(tc.p, tc.c); got != "shared" {
			t.Errorf("link %s/%s = %q", tc.p, tc.c, got)
		}
	}
}

func TestProcessorPerChatSessions(t *testing.T) {
	ctx := context.Background()
	env := newProcEnv(t, map[string][]string{"telegram": {"100"}, "discord": {"200"}}, true)
	env.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		return provider.Text("ok:" + req.Messages[len(req.Messages)-1].Content), nil
	})
	_, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "111", UserID: "100", Text: "a"})
	_, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "222", UserID: "100", Text: "b"})
	_, _ = env.proc.Handle(ctx, Inbound{Platform: "discord", ChatID: "111", UserID: "200", Text: "c"})
	// Same chat again reuses its session.
	sid, err := env.proc.SessionFor("telegram", "111")
	if err != nil || sid != "chat-telegram-111" {
		t.Fatalf("SessionFor = %q, %v", sid, err)
	}
	if _, err := env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "111", UserID: "100", Text: "d"}); err != nil {
		t.Fatal(err)
	}
	sessions, _ := env.st.ListSessions(10)
	if len(sessions) != 3 {
		t.Fatalf("sessions = %+v, want 3", sessions)
	}
	msgs, _ := env.st.ListMessages("chat-telegram-111")
	if len(msgs) != 4 {
		t.Errorf("per-chat session messages = %d, want 4", len(msgs))
	}
	// Session ids with unsafe characters are sanitized.
	sid2, err := env.proc.SessionFor("webhook", "chat/with spaces&stuff")
	if err != nil || strings.ContainsAny(sid2, "/ &") {
		t.Errorf("sanitized session id = %q, %v", sid2, err)
	}
	// A pre-existing link wins over the computed id.
	_, _ = env.st.CreateSession("custom-session", "Custom", "telegram")
	if err := env.st.LinkConversation("telegram", "111", "custom-session"); err != nil {
		t.Fatal(err)
	}
	if got, _ := env.proc.SessionFor("telegram", "111"); got != "custom-session" {
		t.Errorf("existing link ignored: %q", got)
	}
}

func TestProcessorErrorsAndLimits(t *testing.T) {
	ctx := context.Background()
	env := newProcEnv(t, map[string][]string{"telegram": {"*"}}, false)
	// Agent failure becomes a friendly reply.
	env.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		return llm.Response{}, errors.New("model exploded")
	})
	reply, err := env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "1", Text: "hi"})
	if err != nil || !strings.Contains(reply, "Something went wrong") || !strings.Contains(reply, "model exploded") {
		t.Errorf("error reply = %q, %v", reply, err)
	}
	// Empty final answer becomes "(no reply)".
	env.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		return provider.Text("   "), nil
	})
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "1", Text: "hi again"})
	if reply != "(no reply)" {
		t.Errorf("empty answer reply = %q", reply)
	}
	// MaxReply truncates.
	env.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		return provider.Text(strings.Repeat("abcdefghij", 5)), nil
	})
	env.proc.MaxReply = 12
	reply, _ = env.proc.Handle(ctx, Inbound{Platform: "telegram", ChatID: "1", UserID: "1", Text: "long please"})
	if reply != "abcdefghijab..." {
		t.Errorf("truncated reply = %q", reply)
	}
}

func TestDeliveryLocalAndErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "cron.log")
	d := NewDelivery(config.GatewayConfig{}, nil, logPath)
	if err := d.Deliver(ctx, "", "first message"); err != nil {
		t.Fatal(err)
	}
	if err := d.Deliver(ctx, "local", "second message"); err != nil {
		t.Fatal(err)
	}
	if err := d.Deliver(ctx, "local:anything", "third message"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first message", "second message", "third message"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("log missing %q:\n%s", want, raw)
		}
	}
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 3 || !strings.HasPrefix(lines[0], "[") {
		t.Errorf("log lines = %q", lines)
	}
	// No log path configured: local delivery is a successful no-op.
	if err := NewDelivery(config.GatewayConfig{}, nil, "").Deliver(ctx, "local", "dropped"); err != nil {
		t.Errorf("local without log = %v", err)
	}
	// Bad targets and missing senders.
	for _, target := range []string{"nocolon", "telegram:", "telegram:123", "discord:456", "webhook:missing", "webhook:", "slack:x"} {
		if err := d.Deliver(ctx, target, "x"); err == nil {
			t.Errorf("Deliver(%q) should fail without configuration", target)
		}
	}
}

func TestNewGatewayValidation(t *testing.T) {
	env := newProcEnv(t, nil, false)
	mk := func(mutate func(*config.Config)) (*Gateway, error) {
		cfg := config.Default()
		cfg.DataDir = env.cfg.DataDir
		mutate(cfg)
		return NewGateway(cfg, env.proc.Runner, env.st, env.proc.Memory, nil, nil)
	}
	if _, err := mk(func(c *config.Config) {
		c.Gateway.Telegram.Enabled = true
	}); err == nil {
		t.Error("telegram without token should fail")
	}
	if _, err := mk(func(c *config.Config) {
		c.Gateway.Discord.Enabled = true
	}); err == nil {
		t.Error("discord without token or webhook should fail")
	}
	if _, err := mk(func(c *config.Config) {
		c.Gateway.Webhooks = map[string]config.WebhookConfig{"deploy": {}}
	}); err == nil {
		t.Error("webhook without secret should fail")
	}
	if _, err := mk(func(c *config.Config) {
		c.Gateway.Webhooks = map[string]config.WebhookConfig{"": {Secret: "s"}}
	}); err == nil {
		t.Error("webhook with empty name should fail")
	}
	// Empty gateway is valid and serves /healthz.
	g, err := mk(func(c *config.Config) {})
	if err != nil {
		t.Fatal(err)
	}
	if g.Processor() == nil || g.Delivery() == nil || g.Handler() == nil {
		t.Error("gateway accessors returned nil")
	}
	// Telegram in polling mode (Poll true) and webhook mode (secret set, Poll false).
	g, err = mk(func(c *config.Config) {
		c.Gateway.Telegram = config.TelegramConfig{Enabled: true, Token: "tok", Poll: true}
	})
	if err != nil || len(g.inbound) != 1 || len(g.httpAdap) != 0 {
		t.Errorf("polling telegram: inbound=%d http=%d err=%v", len(g.inbound), len(g.httpAdap), err)
	}
	g, err = mk(func(c *config.Config) {
		c.Gateway.Telegram = config.TelegramConfig{Enabled: true, Token: "tok", Poll: false, WebhookSecret: "hooksecret"}
	})
	if err != nil || len(g.inbound) != 0 || len(g.httpAdap) != 1 {
		t.Errorf("webhook telegram: inbound=%d http=%d err=%v", len(g.inbound), len(g.httpAdap), err)
	}
	// No secret means polling even if Poll is false.
	g, err = mk(func(c *config.Config) {
		c.Gateway.Telegram = config.TelegramConfig{Enabled: true, Token: "tok", Poll: false}
	})
	if err != nil || len(g.inbound) != 1 {
		t.Errorf("telegram without secret should poll: inbound=%d err=%v", len(g.inbound), err)
	}
	// Discord polling needs channel ids and a bot token.
	g, err = mk(func(c *config.Config) {
		c.Gateway.Discord = config.DiscordConfig{Enabled: true, WebhookURL: "https://example.test/hook", ChannelIDs: []string{"1"}}
	})
	if err != nil || len(g.inbound) != 0 {
		t.Errorf("discord webhook-only should not poll: inbound=%d err=%v", len(g.inbound), err)
	}
	g, err = mk(func(c *config.Config) {
		c.Gateway.Discord = config.DiscordConfig{Enabled: true, BotToken: "bot", ChannelIDs: []string{"1"}}
	})
	if err != nil || len(g.inbound) != 1 {
		t.Errorf("discord polling: inbound=%d err=%v", len(g.inbound), err)
	}
	// Each webhook gets an HTTP adapter.
	g, err = mk(func(c *config.Config) {
		c.Gateway.Webhooks = map[string]config.WebhookConfig{"deploy": {Secret: "s", OutboundURL: "https://example.test/out"}}
	})
	if err != nil || len(g.httpAdap) != 1 {
		t.Errorf("webhooks: http=%d err=%v", len(g.httpAdap), err)
	}
}
