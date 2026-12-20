// Package gateway connects chat platforms to the agent through one adapter
// interface. It ships a Telegram Bot API adapter (long polling or webhook with
// a secret token), a Discord REST adapter (send via webhook or channel, read
// by polling) and a generic signed webhook adapter. One shared conversation
// store gives continuity across platforms, an allowlist decides who may talk
// to the agent, and a pluggable transcriber handles voice memos.
package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/config"
	"github.com/verkstaddev/trellis/internal/memory"
	"github.com/verkstaddev/trellis/internal/store"
)

// Inbound is one incoming chat message.
type Inbound struct {
	Platform  string
	ChatID    string
	UserID    string
	Username  string
	Text      string
	Audio     []byte
	AudioName string
	MessageID string
}

// Handler processes one inbound message and returns the reply text.
type Handler func(ctx context.Context, msg Inbound) (string, error)

// Adapter is the common interface for every platform.
type Adapter interface {
	Name() string
	Send(ctx context.Context, chatID, text string) error
}

// InboundAdapter starts receiving messages (polling or similar).
type InboundAdapter interface {
	Adapter
	Start(ctx context.Context, handle Handler) error
}

// HTTPAdapter receives messages through the gateway's HTTP server.
type HTTPAdapter interface {
	Adapter
	WebhookPath() string
	WebhookHandler(handle Handler) http.Handler
}

// Transcriber turns voice memo bytes into text.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, filename string) (string, error)
}

// CommandTranscriber runs an external command for each voice memo. The command
// gets the audio file path where "{file}" or "{input}" appears, or appended
// at the end when neither placeholder is present. Its stdout is the transcript.
type CommandTranscriber struct {
	Command string
	Dir     string
	Timeout time.Duration
}

// NewCommandTranscriber builds a CommandTranscriber. tmpDir is where voice
// files are written temporarily.
func NewCommandTranscriber(command, tmpDir string) *CommandTranscriber {
	return &CommandTranscriber{Command: command, Dir: tmpDir, Timeout: 120 * time.Second}
}

func safeAudioExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if len(ext) > 6 || ext == "" {
		return ".ogg"
	}
	for _, r := range ext[1:] {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
			return ".ogg"
		}
	}
	return ext
}

// Transcribe writes the audio to a temporary file and runs the configured
// command on it.
func (c *CommandTranscriber) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	if strings.TrimSpace(c.Command) == "" {
		return "", errors.New("no transcribe_command configured")
	}
	dir := c.Dir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "voice-*"+safeAudioExt(filename))
	if err != nil {
		return "", err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.Write(audio); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	quoted := "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	cmdline := c.Command
	if strings.Contains(cmdline, "{file}") || strings.Contains(cmdline, "{input}") {
		cmdline = strings.ReplaceAll(cmdline, "{file}", quoted)
		cmdline = strings.ReplaceAll(cmdline, "{input}", quoted)
	} else {
		cmdline = cmdline + " " + quoted
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		// Windows paths quote with double quotes for cmd.exe.
		qpath := `"` + path + `"`
		if strings.Contains(c.Command, "{file}") || strings.Contains(c.Command, "{input}") {
			cmdline = strings.ReplaceAll(c.Command, "{file}", qpath)
			cmdline = strings.ReplaceAll(cmdline, "{input}", qpath)
		} else {
			cmdline = c.Command + " " + qpath
		}
		cmd = exec.CommandContext(cctx, "cmd", "/C", cmdline)
	} else {
		cmd = exec.CommandContext(cctx, "/bin/sh", "-c", cmdline)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return "", errors.New("transcription timed out")
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return "", fmt.Errorf("transcription command failed: %v: %s", err, msg)
		}
		return "", fmt.Errorf("transcription command failed: %w", err)
	}
	out := strings.TrimSpace(stdout.String())
	if out == "" {
		return "", errors.New("transcription command returned no text")
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Allowlist
// ---------------------------------------------------------------------------

// Allowed reports whether a platform user is on the allowlist. The special
// value "*" allows everyone on that platform. An empty list denies everyone.
// Entries match the numeric user id or the username (with or without @).
func Allowed(allow map[string][]string, platform string, ids ...string) bool {
	if allow == nil {
		return false
	}
	list, ok := allow[platform]
	if !ok {
		return false
	}
	for _, entry := range list {
		entry = strings.TrimSpace(entry)
		if entry == "*" {
			return true
		}
		norm := strings.TrimPrefix(strings.ToLower(entry), "@")
		for _, id := range ids {
			if id == "" {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(id), entry) || strings.TrimPrefix(strings.ToLower(id), "@") == norm {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Processor
// ---------------------------------------------------------------------------

// Processor maps an inbound message to an agent turn and returns the reply.
type Processor struct {
	Runner      *agent.Runner
	Store       *store.Store
	Memory      *memory.Manager
	Allow       map[string][]string
	PerChat     bool
	Transcriber Transcriber
	MaxReply    int
}

// SessionFor resolves the session for a platform chat. Shared mode links every
// chat to the same session "shared" so conversations continue across
// platforms; per-chat mode gives each chat its own session.
func (p *Processor) SessionFor(platform, chatID string) (string, error) {
	if existing, err := p.Store.LookupConversation(platform, chatID); err != nil {
		return "", err
	} else if existing != "" {
		return existing, nil
	}
	sid := "shared"
	if p.PerChat {
		sid = "chat-" + sanitizeID(platform) + "-" + sanitizeID(chatID)
	}
	if _, err := p.Store.EnsureSession(sid, "Chat on "+platform, platform); err != nil {
		return "", err
	}
	if err := p.Store.LinkConversation(platform, chatID, sid); err != nil {
		return "", err
	}
	return sid, nil
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Handle runs one inbound message through the allowlist, transcription and
// the agent, and returns the reply text.
func (p *Processor) Handle(ctx context.Context, msg Inbound) (string, error) {
	if p.Runner == nil || p.Store == nil {
		return "", errors.New("gateway: processor is not configured")
	}
	if !Allowed(p.Allow, msg.Platform, msg.UserID, msg.Username) {
		return "Sorry, you are not allowed to use this assistant.", nil
	}
	// A message id that was already handled in the last 24 hours is ignored.
	// This drops duplicate deliveries and replayed signed webhooks that reuse
	// the same message_id, while a retry after a failed turn still works.
	seenKey := ""
	if msg.MessageID != "" {
		seenKey = "seen:" + sanitizeID(msg.Platform) + ":" + sanitizeID(msg.ChatID) + ":" + sanitizeID(msg.MessageID)
		if v, err := p.Store.GetKV(seenKey); err == nil && v != "" {
			if ts, perr := strconv.ParseInt(v, 10, 64); perr == nil && time.Now().Unix()-ts < 24*60*60 {
				return "", nil
			}
		}
	}
	text := strings.TrimSpace(msg.Text)
	if len(msg.Audio) > 0 {
		if p.Transcriber == nil {
			return "I received a voice memo, but no voice transcriber is configured (set gateway.transcribe_command).", nil
		}
		transcript, err := p.Transcriber.Transcribe(ctx, msg.Audio, msg.AudioName)
		if err != nil {
			return "I could not transcribe the voice memo: " + err.Error(), nil
		}
		transcript = strings.TrimSpace(transcript)
		if text != "" {
			text = transcript + "\n" + text
		} else {
			text = transcript
		}
	}
	if text == "" {
		return "Send me a message or a voice memo.", nil
	}
	sid, err := p.SessionFor(msg.Platform, msg.ChatID)
	if err != nil {
		return "", err
	}
	res, err := p.Runner.RunTurn(ctx, sid, text, agent.TurnOptions{Platform: msg.Platform})
	if err != nil {
		if res != nil && strings.TrimSpace(res.FinalText) != "" {
			return res.FinalText, nil
		}
		return "Something went wrong: " + err.Error(), nil
	}
	if seenKey != "" {
		_ = p.Store.SetKV(seenKey, strconv.FormatInt(time.Now().Unix(), 10))
	}
	reply := strings.TrimSpace(res.FinalText)
	if reply == "" {
		reply = "(no reply)"
	}
	if p.MaxReply > 0 {
		if r := []rune(reply); len(r) > p.MaxReply {
			reply = string(r[:p.MaxReply]) + "..."
		}
	}
	return reply, nil
}

// ---------------------------------------------------------------------------
// Signatures
// ---------------------------------------------------------------------------

// Sign returns the header value "sha256=<hex hmac>" for a body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks a signature header against the body in constant time.
func VerifySignature(secret string, body []byte, header string) bool {
	if secret == "" || header == "" {
		return false
	}
	want := Sign(secret, body)
	return hmac.Equal([]byte(want), []byte(strings.TrimSpace(header)))
}

// SecureEqual compares two strings in constant time.
func SecureEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

// ---------------------------------------------------------------------------
// Delivery (cron and outbound messages)
// ---------------------------------------------------------------------------

// Delivery sends text to a target such as "telegram:123", "discord:456",
// "webhook:name" or "local".
type Delivery struct {
	senders  map[string]Adapter
	localLog string
	mu       sync.Mutex
}

// NewDelivery builds a Delivery from gateway config.
func NewDelivery(cfg config.GatewayConfig, client *http.Client, localLog string) *Delivery {
	d := &Delivery{senders: map[string]Adapter{}, localLog: localLog}
	if cfg.Telegram.Token != "" {
		d.senders["telegram"] = NewTelegram(cfg.Telegram, client)
	}
	if cfg.Discord.WebhookURL != "" || cfg.Discord.BotToken != "" {
		d.senders["discord"] = NewDiscord(cfg.Discord, client)
	}
	for name, wc := range cfg.Webhooks {
		if wc.OutboundURL != "" {
			d.senders["webhook:"+name] = NewWebhookAdapter(name, wc, client)
		}
	}
	return d
}

// Deliver parses the target and sends the text.
func (d *Delivery) Deliver(ctx context.Context, target, text string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		target = "local"
	}
	if target == "local" || strings.HasPrefix(target, "local:") {
		if d.localLog == "" {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(d.localLog), 0o700); err != nil {
			return err
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		f, err := os.OpenFile(d.localLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintf(f, "[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), text)
		return err
	}
	if strings.HasPrefix(target, "webhook:") {
		name := strings.TrimPrefix(target, "webhook:")
		sender, ok := d.senders["webhook:"+name]
		if !ok || name == "" {
			return fmt.Errorf("no outbound URL configured for target %q", target)
		}
		return sender.Send(ctx, name, text)
	}
	platform, chatID, ok := strings.Cut(target, ":")
	if !ok || chatID == "" {
		return fmt.Errorf("invalid delivery target %q (use local, telegram:<chat>, discord:<channel> or webhook:<name>)", target)
	}
	sender, ok := d.senders[platform]
	if !ok {
		return fmt.Errorf("no sender configured for target %q", target)
	}
	return sender.Send(ctx, chatID, text)
}

// ---------------------------------------------------------------------------
// Gateway process
// ---------------------------------------------------------------------------

// Gateway is the long-running messaging process.
type Gateway struct {
	cfg      config.GatewayConfig
	proc     *Processor
	all      []Adapter
	inbound  []InboundAdapter
	httpAdap []HTTPAdapter
	mux      *http.ServeMux
	listener net.Listener
	server   *http.Server
	deliver  *Delivery
	client   *http.Client
	mu       sync.Mutex
}

// NewGateway builds a gateway from config. tgPollFalse selects Telegram
// webhook mode when a webhook secret is set.
func NewGateway(cfg *config.Config, runner *agent.Runner, st *store.Store, mem *memory.Manager, tr Transcriber, client *http.Client) (*Gateway, error) {
	gc := cfg.Gateway
	if client == nil {
		client = &http.Client{}
	}
	if tr == nil && strings.TrimSpace(gc.TranscribeCommand) != "" {
		tr = NewCommandTranscriber(gc.TranscribeCommand, filepath.Join(cfg.DataDir, "tmp"))
	}
	g := &Gateway{
		cfg: gc,
		proc: &Processor{
			Runner: runner, Store: st, Memory: mem, Allow: gc.Allow, PerChat: gc.PerChat, Transcriber: tr,
		},
		mux:     http.NewServeMux(),
		client:  client,
		deliver: NewDelivery(gc, client, cfg.CronLogPath()),
	}
	if gc.Telegram.Enabled {
		if strings.TrimSpace(gc.Telegram.Token) == "" {
			return nil, errors.New("gateway: telegram is enabled but token is empty")
		}
		tg := NewTelegram(gc.Telegram, client)
		tg.UseStore(st)
		g.all = append(g.all, tg)
		if gc.Telegram.Poll || gc.Telegram.WebhookSecret == "" {
			g.inbound = append(g.inbound, tg)
		} else {
			g.httpAdap = append(g.httpAdap, tg)
		}
	}
	if gc.Discord.Enabled {
		if gc.Discord.BotToken == "" && gc.Discord.WebhookURL == "" {
			return nil, errors.New("gateway: discord is enabled but both bot_token and webhook_url are empty")
		}
		dc := NewDiscord(gc.Discord, client)
		g.all = append(g.all, dc)
		if len(gc.Discord.ChannelIDs) > 0 && gc.Discord.BotToken != "" {
			g.inbound = append(g.inbound, dc)
		}
	}
	for name, wc := range gc.Webhooks {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("gateway: webhook has an empty name")
		}
		if wc.Secret == "" {
			return nil, fmt.Errorf("gateway: webhook %q needs a secret", name)
		}
		wa := NewWebhookAdapter(name, wc, client)
		g.all = append(g.all, wa)
		g.httpAdap = append(g.httpAdap, wa)
	}
	g.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	for _, ha := range g.httpAdap {
		adapter := ha
		g.mux.Handle(adapter.WebhookPath(), adapter.WebhookHandler(func(ctx context.Context, msg Inbound) (string, error) {
			return g.proc.Handle(ctx, msg)
		}))
	}
	return g, nil
}

// Processor returns the message processor (tests use it directly).
func (g *Gateway) Processor() *Processor { return g.proc }

// Delivery returns the outbound delivery helper.
func (g *Gateway) Delivery() *Delivery { return g.deliver }

// Deliver sends text to a cron-style target.
func (g *Gateway) Deliver(ctx context.Context, target, text string) error {
	return g.deliver.Deliver(ctx, target, text)
}

// Listen binds the configured address. Call it before Addr to learn the
// actual port when addr ends in :0.
func (g *Gateway) Listen() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.listener != nil {
		return nil
	}
	addr := g.cfg.Addr
	if addr == "" {
		addr = "127.0.0.1:8790"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("gateway listen %s: %w", addr, err)
	}
	g.listener = ln
	return nil
}

// Addr returns the bound address, or the configured one before Listen.
func (g *Gateway) Addr() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.listener != nil {
		return g.listener.Addr().String()
	}
	return g.cfg.Addr
}

// Handler returns the HTTP mux (for tests using httptest).
func (g *Gateway) Handler() http.Handler { return g.mux }

// Run starts the HTTP endpoints (when any), starts inbound adapters, and
// blocks until ctx is cancelled. It then shuts the HTTP server down.
func (g *Gateway) Run(ctx context.Context) error {
	if err := g.Listen(); err != nil {
		return err
	}
	g.mu.Lock()
	srv := &http.Server{Handler: g.mux, ReadHeaderTimeout: 10 * time.Second}
	g.server = srv
	ln := g.listener
	g.mu.Unlock()

	tracker := &dispatchTracker{}
	runCtx, cancelRun := context.WithCancel(withDispatchTracker(ctx, tracker))
	defer cancelRun()
	// HTTP request contexts derive from runCtx so webhook dispatches carry the
	// same tracker as polling adapters.
	srv.BaseContext = func(net.Listener) context.Context { return runCtx }
	errCh := make(chan error, len(g.inbound)+1)
	sendErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			sendErr(err)
		}
	}()
	var adapters sync.WaitGroup
	for _, ia := range g.inbound {
		adapter := ia
		adapters.Add(1)
		go func() {
			defer adapters.Done()
			if err := adapter.Start(runCtx, func(hctx context.Context, msg Inbound) (string, error) {
				return g.proc.Handle(hctx, msg)
			}); err != nil && !errors.Is(err, context.Canceled) {
				sendErr(fmt.Errorf("%s: %w", adapter.Name(), err))
			}
		}()
	}
	shutdown := func() {
		cancelRun()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		adapters.Wait()
		// Wait for turns that were already dispatched so the caller can close
		// the database after Run returns.
		waited := make(chan struct{})
		go func() { tracker.wg.Wait(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
		}
	}
	select {
	case <-ctx.Done():
		shutdown()
		return nil
	case err := <-errCh:
		shutdown()
		return err
	}
}

type dispatchTrackerKey struct{}

// dispatchTracker counts turns that were dispatched but have not finished.
type dispatchTracker struct {
	wg sync.WaitGroup
}

func withDispatchTracker(ctx context.Context, tr *dispatchTracker) context.Context {
	return context.WithValue(ctx, dispatchTrackerKey{}, tr)
}

func trackerFrom(ctx context.Context) *dispatchTracker {
	tr, _ := ctx.Value(dispatchTrackerKey{}).(*dispatchTracker)
	return tr
}

// dispatch runs a backend handler in the background with a bounded reply and
// sends it back. Adapters call this from their receive loops. It registers the
// goroutine with the context's tracker before it returns, so Gateway.Run can
// wait for in-flight turns during shutdown.
func dispatch(ctx context.Context, handle Handler, send func(ctx context.Context, chatID, text string) error, msg Inbound) {
	tr := trackerFrom(ctx)
	if tr != nil {
		tr.wg.Add(1)
	}
	go func() {
		if tr != nil {
			defer tr.wg.Done()
		}
		dispatchSync(ctx, handle, send, msg)
	}()
}

func dispatchSync(ctx context.Context, handle Handler, send func(ctx context.Context, chatID, text string) error, msg Inbound) {
	reply, err := handle(ctx, msg)
	if err != nil {
		reply = "Something went wrong: " + err.Error()
	}
	if strings.TrimSpace(reply) == "" {
		return
	}
	// Do not let a cancelled gateway context stop the final reply.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = send(sctx, msg.ChatID, reply)
}

// splitMessage cuts text into chunks of at most size runes, preferring line
// breaks.
func splitMessage(text string, size int) []string {
	if size <= 0 {
		return []string{text}
	}
	runes := []rune(text)
	if len(runes) <= size {
		return []string{text}
	}
	var out []string
	for len(runes) > 0 {
		if len(runes) <= size {
			out = append(out, string(runes))
			break
		}
		cut := size
		for i := size; i > size/2; i-- {
			if runes[i-1] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimRight(string(runes[:cut]), "\n"))
		runes = runes[cut:]
	}
	return out
}
