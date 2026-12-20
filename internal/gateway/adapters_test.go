package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/config"
)

// fakeTelegram is a minimal Telegram Bot API stand-in.
type fakeTelegram struct {
	mu        sync.Mutex
	token     string
	sent      []map[string]any
	sendPaths []string
	updates   [][]map[string]any
	getCalls  int
	files     map[string]string
	fileData  map[string]string
	failSend  bool
	badJSON   bool
}

func (f *fakeTelegram) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		prefix := "/bot" + f.token + "/"
		if strings.HasPrefix(r.URL.Path, prefix) {
			method := strings.TrimPrefix(r.URL.Path, prefix)
			switch method {
			case "sendMessage":
				if f.failSend {
					fmt.Fprint(w, `{"ok":false,"description":"chat not found"}`)
					return
				}
				if f.badJSON {
					fmt.Fprint(w, `not json at all`)
					return
				}
				var payload map[string]any
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &payload); err != nil {
					http.Error(w, "bad body", 400)
					return
				}
				f.sent = append(f.sent, payload)
				f.sendPaths = append(f.sendPaths, r.URL.Path)
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
			case "getUpdates":
				idx := f.getCalls
				f.getCalls++
				var batch []map[string]any
				if idx < len(f.updates) {
					batch = f.updates[idx]
				}
				if batch == nil {
					batch = []map[string]any{}
				}
				raw, _ := json.Marshal(map[string]any{"ok": true, "result": batch})
				w.Write(raw)
			case "getFile":
				id := r.URL.Query().Get("file_id")
				fp, ok := f.files[id]
				if !ok {
					fmt.Fprint(w, `{"ok":false,"description":"file not found"}`)
					return
				}
				raw, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"file_path": fp}})
				w.Write(raw)
			default:
				fmt.Fprintf(w, `{"ok":false,"description":"unknown method %s"}`, method)
			}
			return
		}
		filePrefix := "/file/bot" + f.token + "/"
		if strings.HasPrefix(r.URL.Path, filePrefix) {
			name := strings.TrimPrefix(r.URL.Path, filePrefix)
			if data, ok := f.fileData[name]; ok {
				fmt.Fprint(w, data)
				return
			}
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
	})
	return mux
}

func TestTelegramSend(t *testing.T) {
	ft := &fakeTelegram{token: "TESTTOKEN"}
	srv := httptest.NewServer(ft.handler())
	defer srv.Close()
	tg := NewTelegram(config.TelegramConfig{Token: "TESTTOKEN", BaseURL: srv.URL}, srv.Client())
	if tg.Name() != "telegram" || tg.WebhookPath() != "/webhook/telegram" {
		t.Errorf("name/path = %q/%q", tg.Name(), tg.WebhookPath())
	}
	if err := tg.Send(context.Background(), "12345", "hello there"); err != nil {
		t.Fatal(err)
	}
	if len(ft.sent) != 1 || ft.sent[0]["chat_id"] != "12345" || ft.sent[0]["text"] != "hello there" {
		t.Fatalf("sent = %+v", ft.sent)
	}
	if ft.sendPaths[0] != "/botTESTTOKEN/sendMessage" {
		t.Errorf("send path = %q", ft.sendPaths[0])
	}
	// Long text is split into multiple messages.
	long := strings.Repeat("word ", 1000) // 5000 chars, over the 4000 limit
	if err := tg.Send(context.Background(), "42", long); err != nil {
		t.Fatal(err)
	}
	if len(ft.sent) != 3 {
		t.Fatalf("split sends = %d, want 3", len(ft.sent))
	}
	var rebuilt strings.Builder
	for _, m := range ft.sent[1:] {
		part := m["text"].(string)
		if len([]rune(part)) > telegramMaxMessage {
			t.Errorf("chunk too long: %d", len([]rune(part)))
		}
		rebuilt.WriteString(part)
	}
	// Error paths.
	ft.failSend = true
	if err := tg.Send(context.Background(), "12345", "x"); err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Errorf("api error = %v", err)
	}
	ft.failSend = false
	ft.badJSON = true
	if err := tg.Send(context.Background(), "12345", "x"); err == nil || !strings.Contains(err.Error(), "HTTP") {
		t.Errorf("bad response error = %v", err)
	}
	ft.badJSON = false
	if err := NewTelegram(config.TelegramConfig{}, srv.Client()).Send(context.Background(), "1", "x"); err == nil {
		t.Error("empty token should fail")
	}
}

func TestTelegramToInbound(t *testing.T) {
	ft := &fakeTelegram{token: "T", files: map[string]string{"voice1": "voice/file 1.ogg"}, fileData: map[string]string{"voice/file 1.ogg": "AUDIOBYTES"}}
	srv := httptest.NewServer(ft.handler())
	defer srv.Close()
	tg := NewTelegram(config.TelegramConfig{Token: "T", BaseURL: srv.URL}, srv.Client())
	ctx := context.Background()

	if in := tg.toInbound(ctx, tgUpdate{UpdateID: 1}); in != nil {
		t.Errorf("nil message should be ignored: %+v", in)
	}
	if in := tg.toInbound(ctx, tgUpdate{UpdateID: 2, Message: &tgMessage{Chat: tgChat{ID: 1}}}); in != nil {
		t.Errorf("message without sender should be ignored: %+v", in)
	}
	bot := tgUpdate{UpdateID: 3, Message: &tgMessage{From: &tgUser{ID: 1, IsBot: true}, Chat: tgChat{ID: 1}, Text: "hi"}}
	if in := tg.toInbound(ctx, bot); in != nil {
		t.Errorf("bot message should be ignored: %+v", in)
	}
	empty := tgUpdate{UpdateID: 4, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 1}}}
	if in := tg.toInbound(ctx, empty); in != nil {
		t.Errorf("empty message should be ignored: %+v", in)
	}
	text := tgUpdate{UpdateID: 5, Message: &tgMessage{MessageID: 77, From: &tgUser{ID: 100, Username: "auzzy"}, Chat: tgChat{ID: -999}, Text: "hello bot"}}
	in := tg.toInbound(ctx, text)
	if in == nil || in.Platform != "telegram" || in.ChatID != "-999" || in.UserID != "100" || in.Username != "auzzy" || in.Text != "hello bot" || in.MessageID != "77" {
		t.Errorf("text inbound = %+v", in)
	}
	caption := tgUpdate{UpdateID: 6, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 2}, Caption: "a caption"}}
	if in := tg.toInbound(ctx, caption); in == nil || in.Text != "a caption" {
		t.Errorf("caption inbound = %+v", in)
	}
	voice := tgUpdate{UpdateID: 7, Message: &tgMessage{MessageID: 9, From: &tgUser{ID: 1}, Chat: tgChat{ID: 3}, Voice: &tgVoice{FileID: "voice1"}}}
	in = tg.toInbound(ctx, voice)
	if in == nil || string(in.Audio) != "AUDIOBYTES" || in.AudioName != "voice.ogg" {
		t.Errorf("voice inbound = %+v", in)
	}
	audio := tgUpdate{UpdateID: 8, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 3}, Audio: &tgVoice{FileID: "voice1", FileName: "song.mp3"}}}
	if in := tg.toInbound(ctx, audio); in == nil || in.AudioName != "song.mp3" || string(in.Audio) != "AUDIOBYTES" {
		t.Errorf("audio inbound = %+v", in)
	}
	docAudio := tgUpdate{UpdateID: 9, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 3}, Document: &tgDoc{FileID: "voice1", FileName: "note.wav", MimeType: "audio/wav"}}}
	if in := tg.toInbound(ctx, docAudio); in == nil || in.AudioName != "note.wav" || string(in.Audio) != "AUDIOBYTES" {
		t.Errorf("audio document inbound = %+v", in)
	}
	docOther := tgUpdate{UpdateID: 10, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 3}, Document: &tgDoc{FileID: "voice1", FileName: "x.pdf", MimeType: "application/pdf"}}}
	if in := tg.toInbound(ctx, docOther); in != nil {
		t.Errorf("non-audio document should be ignored: %+v", in)
	}
	// Voice download failure leaves a note as text instead of dropping the message.
	badVoice := tgUpdate{UpdateID: 11, Message: &tgMessage{From: &tgUser{ID: 1}, Chat: tgChat{ID: 3}, Caption: "listen", Voice: &tgVoice{FileID: "missing"}}}
	in = tg.toInbound(ctx, badVoice)
	if in == nil || !strings.Contains(in.Text, "listen") || !strings.Contains(in.Text, "download failed") || len(in.Audio) != 0 {
		t.Errorf("failed voice download inbound = %+v", in)
	}
}

func TestTelegramPolling(t *testing.T) {
	ft := &fakeTelegram{token: "T"}
	ft.updates = [][]map[string]any{
		{
			{"update_id": 10, "message": map[string]any{"message_id": 1, "from": map[string]any{"id": 100, "username": "auzzy"}, "chat": map[string]any{"id": 555}, "text": "ping"}},
			{"update_id": 11, "message": map[string]any{"message_id": 2, "from": map[string]any{"id": 101, "is_bot": true}, "chat": map[string]any{"id": 555}, "text": "bot echo"}},
		},
	}
	srv := httptest.NewServer(ft.handler())
	defer srv.Close()
	tg := NewTelegram(config.TelegramConfig{Token: "T", BaseURL: srv.URL, Poll: true}, srv.Client())

	handled := make(chan Inbound, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tg.Start(ctx, func(hctx context.Context, msg Inbound) (string, error) {
			handled <- msg
			return "pong for " + msg.Text, nil
		})
	}()
	select {
	case msg := <-handled:
		if msg.Text != "ping" || msg.UserID != "100" || msg.ChatID != "555" {
			t.Errorf("handled = %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("polling did not deliver the update")
	}
	// Wait for the reply to be sent.
	deadline := time.Now().Add(3 * time.Second)
	for {
		ft.mu.Lock()
		n := len(ft.sent)
		ft.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reply was not sent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ft.mu.Lock()
	sent := ft.sent[0]
	calls := ft.getCalls
	ft.mu.Unlock()
	if sent["text"] != "pong for ping" || sent["chat_id"] != "555" {
		t.Errorf("sent reply = %+v", sent)
	}
	select {
	case extra := <-handled:
		t.Errorf("bot message should not be handled: %+v", extra)
	default:
	}
	if calls < 2 {
		// Polling keeps going and uses the offset on later calls.
		time.Sleep(80 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Start should return an error after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not stop")
	}
	// Empty token fails immediately.
	if err := NewTelegram(config.TelegramConfig{}, srv.Client()).Start(context.Background(), nil); err == nil {
		t.Error("Start without a token should fail")
	}
}

func TestTelegramWebhookThroughGateway(t *testing.T) {
	ft := &fakeTelegram{token: "T", files: map[string]string{"v1": "voice.ogg"}, fileData: map[string]string{"voice.ogg": "OGGDATA"}}
	srv := httptest.NewServer(ft.handler())
	defer srv.Close()
	env := newProcEnv(t, map[string][]string{"telegram": {"100"}}, false)
	tr := &fakeTranscriber{text: "voice words"}
	cfg := config.Default()
	cfg.DataDir = env.cfg.DataDir
	cfg.Gateway.Allow = map[string][]string{"telegram": {"100"}}
	cfg.Gateway.Telegram = config.TelegramConfig{Enabled: true, Token: "T", BaseURL: srv.URL, Poll: false, WebhookSecret: "hook-secret"}
	gw, err := NewGateway(cfg, env.proc.Runner, env.st, env.proc.Memory, tr, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	h := gw.Handler()
	post := func(method, secret, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/webhook/telegram", strings.NewReader(body))
		if secret != "" {
			req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("GET", "hook-secret", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d", rec.Code)
	}
	if rec := post("POST", "wrong", `{}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong secret status = %d", rec.Code)
	}
	if rec := post("POST", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("missing secret status = %d", rec.Code)
	}
	if rec := post("POST", "hook-secret", `{not json`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad json status = %d", rec.Code)
	}
	update := `{"update_id":1,"message":{"message_id":5,"from":{"id":100,"username":"auzzy"},"chat":{"id":777},"text":"hello via webhook"}}`
	rec := post("POST", "hook-secret", update)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("good update = %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ft.mu.Lock()
		n := len(ft.sent)
		ft.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reply not sent for webhook update")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ft.mu.Lock()
	if ft.sent[0]["text"] != "Mock reply: hello via webhook" || ft.sent[0]["chat_id"] != "777" {
		t.Errorf("webhook reply = %+v", ft.sent[0])
	}
	ft.mu.Unlock()

	// A voice memo update downloads the file and uses the transcriber.
	voiceUpdate := `{"update_id":2,"message":{"message_id":6,"from":{"id":100},"chat":{"id":777},"voice":{"file_id":"v1"}}}`
	rec = post("POST", "hook-secret", voiceUpdate)
	if rec.Code != http.StatusOK {
		t.Fatalf("voice update status = %d", rec.Code)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		ft.mu.Lock()
		n := len(ft.sent)
		ft.mu.Unlock()
		if n > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reply not sent for voice update")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ft.mu.Lock()
	last := ft.sent[len(ft.sent)-1]
	ft.mu.Unlock()
	if last["text"] != "Mock reply: voice words" {
		t.Errorf("voice webhook reply = %+v", last)
	}
	if tr.calls != 1 || string(tr.audio) != "OGGDATA" {
		t.Errorf("transcriber call = %+v", tr)
	}
	// The health endpoint answers.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Errorf("healthz = %d %s", rec.Code, rec.Body.String())
	}
}

func TestDiscordSend(t *testing.T) {
	type capture struct {
		path string
		auth string
		body map[string]any
	}
	var mu sync.Mutex
	var got []capture
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		got = append(got, capture{r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		if status != http.StatusNoContent {
			http.Error(w, "failure body", status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ctx := context.Background()

	// Without a channel id the webhook is used, even when a bot token is set.
	d := NewDiscord(config.DiscordConfig{WebhookURL: srv.URL + "/api/webhooks/1/abc", BotToken: "bottoken", BaseURL: srv.URL}, srv.Client())
	if d.Name() != "discord" {
		t.Errorf("Name = %q", d.Name())
	}
	if err := d.Send(ctx, "", "hello discord"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].path != "/api/webhooks/1/abc" || got[0].auth != "" {
		t.Fatalf("webhook send = %+v", got)
	}
	if got[0].body["content"] != "hello discord" {
		t.Errorf("content = %v", got[0].body)
	}
	mentions, _ := got[0].body["allowed_mentions"].(map[string]any)
	if parsed, _ := mentions["parse"].([]any); len(parsed) != 0 {
		t.Errorf("allowed_mentions = %v", got[0].body["allowed_mentions"])
	}
	// A channel id with a bot token posts to that channel, not the webhook.
	if err := d.Send(ctx, "chan-1", "hello channel"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	lastCh := got[len(got)-1]
	mu.Unlock()
	if lastCh.path != "/channels/chan-1/messages" || lastCh.auth != "Bot bottoken" || lastCh.body["content"] != "hello channel" {
		t.Errorf("channel priority send = %+v", lastCh)
	}
	// Bot token mode posts to the channel endpoint with the Bot auth header.
	d2 := NewDiscord(config.DiscordConfig{BotToken: "bottoken", BaseURL: srv.URL}, srv.Client())
	if err := d2.Send(ctx, "9876", "channel message"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	last := got[len(got)-1]
	mu.Unlock()
	if last.path != "/channels/9876/messages" || last.auth != "Bot bottoken" || last.body["content"] != "channel message" {
		t.Errorf("channel send = %+v", last)
	}
	// Long messages split at 2000 characters.
	mu.Lock()
	got = nil
	mu.Unlock()
	if err := d2.Send(ctx, "9876", strings.Repeat("x", 4500)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 3 {
		t.Errorf("split sends = %d, want 3", len(got))
	}
	mu.Unlock()
	// Missing configuration and chat id.
	if err := NewDiscord(config.DiscordConfig{}, srv.Client()).Send(ctx, "1", "x"); err == nil {
		t.Error("no sender config should fail")
	}
	if err := d2.Send(ctx, "  ", "x"); err == nil {
		t.Error("empty channel id should fail")
	}
	// HTTP errors surface.
	mu.Lock()
	status = http.StatusBadRequest
	mu.Unlock()
	if err := d2.Send(ctx, "9876", "x"); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "failure body") {
		t.Errorf("http error = %v", err)
	}
}

func TestDiscordPolling(t *testing.T) {
	var mu sync.Mutex
	messages := []map[string]any{
		{"id": "100", "channel_id": "ch1", "content": "old history", "author": map[string]any{"id": "u1", "username": "alice"}},
	}
	var sentReplies []map[string]any
	attachServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "AUDIO")
	}))
	defer attachServer.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/channels/ch1/messages":
			if r.Header.Get("Authorization") != "Bot bottoken" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("limit") == "1" {
				// Baseline: newest message only.
				raw, _ := json.Marshal(messages[len(messages)-1:])
				w.Write(raw)
				return
			}
			raw, _ := json.Marshal(messages)
			w.Write(raw)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/ch1/messages":
			if r.Header.Get("Authorization") != "Bot bottoken" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			sentReplies = append(sentReplies, body)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d := NewDiscord(config.DiscordConfig{
		WebhookURL: srv.URL + "/api/webhooks/1/abc", BotToken: "bottoken", BaseURL: srv.URL,
		ChannelIDs: []string{"ch1"}, PollSeconds: 1,
	}, srv.Client())
	ctx := context.Background()
	handled := make(chan Inbound, 4)
	handle := func(hctx context.Context, msg Inbound) (string, error) {
		handled <- msg
		return "reply to " + msg.Text, nil
	}
	// First poll records the baseline and does not answer old history.
	if err := d.pollChannel(ctx, "ch1", false, handle); err != nil {
		t.Fatal(err)
	}
	if d.last["ch1"] != "100" {
		t.Fatalf("baseline = %q", d.last["ch1"])
	}
	select {
	case msg := <-handled:
		t.Fatalf("old history was handled: %+v", msg)
	case <-time.After(60 * time.Millisecond):
	}
	// New messages arrive: one from a bot (ignored), one text, one with audio.
	mu.Lock()
	messages = append(messages,
		map[string]any{"id": "101", "channel_id": "ch1", "content": "bot echo", "author": map[string]any{"id": "b1", "username": "bot", "bot": true}},
		map[string]any{"id": "102", "channel_id": "ch1", "content": "hello from alice", "author": map[string]any{"id": "u1", "username": "alice"}},
		map[string]any{"id": "103", "channel_id": "ch1", "content": "", "author": map[string]any{"id": "u2", "username": "bob"}, "attachments": []map[string]any{
			{"filename": "notes.txt", "content_type": "text/plain", "url": attachServer.URL + "/notes.txt"},
			{"filename": "memo.ogg", "content_type": "audio/ogg", "url": attachServer.URL + "/memo.ogg"},
		}},
	)
	mu.Unlock()
	if err := d.pollChannel(ctx, "ch1", true, handle); err != nil {
		t.Fatal(err)
	}
	gotMsgs := map[string]Inbound{}
	for i := 0; i < 2; i++ {
		select {
		case msg := <-handled:
			gotMsgs[msg.MessageID] = msg
		case <-time.After(3 * time.Second):
			t.Fatalf("expected 2 handled messages, got %d", len(gotMsgs))
		}
	}
	if _, ok := gotMsgs["101"]; ok {
		t.Error("bot message was handled")
	}
	if m := gotMsgs["102"]; m.Platform != "discord" || m.UserID != "u1" || m.Username != "alice" || m.Text != "hello from alice" || m.ChatID != "ch1" {
		t.Errorf("text message = %+v", m)
	}
	if m := gotMsgs["103"]; m.UserID != "u2" || string(m.Audio) != "AUDIO" || m.AudioName != "memo.ogg" {
		t.Errorf("audio message = %+v (audio %q)", m, m.Audio)
	}
	if d.last["ch1"] != "103" {
		t.Errorf("last id = %q", d.last["ch1"])
	}
	// Replies go to the originating channel when a bot token is configured.
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(sentReplies)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replies not sent: %+v", sentReplies)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	var sawTextReply bool
	for _, reply := range sentReplies {
		if reply["content"] == "reply to hello from alice" {
			sawTextReply = true
		}
	}
	mu.Unlock()
	if !sawTextReply {
		t.Errorf("text message reply missing from %v", sentReplies)
	}
	// Polling again finds nothing new.
	if err := d.pollChannel(ctx, "ch1", true, handle); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-handled:
		t.Errorf("duplicate message handled: %+v", msg)
	case <-time.After(60 * time.Millisecond):
	}

	// fetchMessages error path.
	mu.Lock()
	messages = nil
	mu.Unlock()
	bad := NewDiscord(config.DiscordConfig{BotToken: "wrong", BaseURL: srv.URL}, srv.Client())
	if _, err := bad.fetchMessages(ctx, "ch1", "limit=1"); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("fetch error = %v", err)
	}
	// Start validation.
	if err := NewDiscord(config.DiscordConfig{BotToken: "b"}, srv.Client()).Start(ctx, handle); err == nil {
		t.Error("Start without channels should fail")
	}
	if err := NewDiscord(config.DiscordConfig{ChannelIDs: []string{"c"}}, srv.Client()).Start(ctx, handle); err == nil {
		t.Error("Start without a token should fail")
	}
}

func TestDiscordStartLoop(t *testing.T) {
	var mu sync.Mutex
	served := false
	var replied bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			if r.URL.Query().Get("limit") == "1" {
				fmt.Fprint(w, `[{"id":"1","content":"old","author":{"id":"u","username":"u"}}]`)
				return
			}
			if !served {
				served = true
				fmt.Fprint(w, `[{"id":"2","content":"new message","author":{"id":"u","username":"u"}}]`)
				return
			}
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodPost:
			replied = true
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	d := NewDiscord(config.DiscordConfig{BotToken: "b", WebhookURL: srv.URL + "/hook", BaseURL: srv.URL, ChannelIDs: []string{"c1"}}, srv.Client())
	d.PollInterval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.Start(ctx, func(hctx context.Context, msg Inbound) (string, error) {
			return "got " + msg.Text, nil
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		ok := replied
		mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Start loop did not reply")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Start should return after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not stop")
	}
}

func TestWebhookAdapterHandler(t *testing.T) {
	var outMu sync.Mutex
	var outBodies [][]byte
	var outSigs []string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		outMu.Lock()
		outBodies = append(outBodies, raw)
		outSigs = append(outSigs, r.Header.Get("X-Trellis-Signature"))
		outMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	env := newProcEnv(t, map[string][]string{"webhook": {"*"}}, false)
	tr := &fakeTranscriber{text: "audio transcript"}
	cfg := config.Default()
	cfg.DataDir = env.cfg.DataDir
	cfg.Gateway.Allow = map[string][]string{"webhook": {"*"}}
	cfg.Gateway.Webhooks = map[string]config.WebhookConfig{
		"deploy": {Secret: "hooksecret", OutboundURL: receiver.URL + "/out"},
	}
	gw, err := NewGateway(cfg, env.proc.Runner, env.st, env.proc.Memory, tr, receiver.Client())
	if err != nil {
		t.Fatal(err)
	}
	h := gw.Handler()
	do := func(method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("GET", "/webhook/deploy", nil, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", rec.Code)
	}
	body := []byte(`{"chat_id":"ops","user_id":"u1","text":"run the deploy check"}`)
	if rec := do("POST", "/webhook/deploy", body, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no auth = %d", rec.Code)
	}
	if rec := do("POST", "/webhook/deploy", body, map[string]string{"X-Trellis-Token": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("bad token = %d", rec.Code)
	}
	if rec := do("POST", "/webhook/deploy", body, map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusOK {
		t.Errorf("token auth = %d %s", rec.Code, rec.Body.String())
	}
	rec := do("POST", "/webhook/deploy", body, map[string]string{"X-Trellis-Signature": Sign("hooksecret", body)})
	if rec.Code != http.StatusOK {
		t.Fatalf("signature auth = %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["reply"] != "Mock reply: run the deploy check" {
		t.Errorf("reply = %q", resp["reply"])
	}
	// Unauthorized webhook path does not exist.
	if rec := do("POST", "/webhook/unknown", body, map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusNotFound {
		t.Errorf("unknown hook = %d", rec.Code)
	}
	// Validation errors.
	if rec := do("POST", "/webhook/deploy", []byte(`{bad`), map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusBadRequest {
		t.Errorf("bad json = %d", rec.Code)
	}
	if rec := do("POST", "/webhook/deploy", []byte(`{"chat_id":"ops"}`), map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusBadRequest {
		t.Errorf("missing text = %d", rec.Code)
	}
	if rec := do("POST", "/webhook/deploy", []byte(`{"text":"hi","audio_base64":"!!!"}`), map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusBadRequest {
		t.Errorf("bad audio = %d", rec.Code)
	}
	// Audio-only payload is transcribed.
	audioBody := []byte(fmt.Sprintf(`{"user_id":"u2","audio_base64":%q,"audio_name":"memo.ogg"}`, base64.StdEncoding.EncodeToString([]byte("VOICE"))))
	rec = do("POST", "/webhook/deploy", audioBody, map[string]string{"X-Trellis-Token": "hooksecret"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Mock reply: audio transcript") {
		t.Errorf("audio hook = %d %s", rec.Code, rec.Body.String())
	}
	if tr.calls != 1 || string(tr.audio) != "VOICE" || tr.name != "memo.ogg" {
		t.Errorf("transcriber = %+v", tr)
	}
	// A handler error is returned in the JSON body with 200.
	failing := NewWebhookAdapter("deploy", config.WebhookConfig{Secret: "s"}, receiver.Client())
	fh := failing.WebhookHandler(func(ctx context.Context, msg Inbound) (string, error) {
		return "", fmt.Errorf("handler broke")
	})
	req := httptest.NewRequest("POST", "/webhook/deploy", strings.NewReader(`{"text":"x"}`))
	req.Header.Set("X-Trellis-Token", "s")
	rec = httptest.NewRecorder()
	fh.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "handler broke") {
		t.Errorf("handler error = %d %s", rec.Code, rec.Body.String())
	}
	// A default chat id is used when neither chat_id nor user_id is sent.
	var seen Inbound
	defaultHW := NewWebhookAdapter("deploy", config.WebhookConfig{Secret: "s"}, receiver.Client()).WebhookHandler(func(ctx context.Context, msg Inbound) (string, error) {
		seen = msg
		return "ok", nil
	})
	req = httptest.NewRequest("POST", "/webhook/deploy", strings.NewReader(`{"text":"anon","message_id":"m1"}`))
	req.Header.Set("X-Trellis-Token", "s")
	rec = httptest.NewRecorder()
	defaultHW.ServeHTTP(rec, req)
	if seen.ChatID != "webhook-default" || seen.UserID != "webhook-default" || seen.Platform != "webhook" || seen.MessageID != "m1" {
		t.Errorf("default inbound = %+v", seen)
	}
	// Oversized body is rejected.
	big := bytes.Repeat([]byte("a"), maxWebhookBody+10)
	if rec := do("POST", "/webhook/deploy", big, map[string]string{"X-Trellis-Token": "hooksecret"}); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body = %d", rec.Code)
	}
	// Outbound delivery signs the payload.
	if err := gw.Deliver(context.Background(), "webhook:deploy", "hello outbound"); err != nil {
		t.Fatalf("deliver webhook: %v", err)
	}
	outMu.Lock()
	if len(outBodies) != 1 {
		t.Fatalf("outbound bodies = %d", len(outBodies))
	}
	ob, osig := outBodies[0], outSigs[0]
	outMu.Unlock()
	if !VerifySignature("hooksecret", ob, osig) {
		t.Errorf("outbound signature invalid: %s", osig)
	}
	var outPayload map[string]string
	_ = json.Unmarshal(ob, &outPayload)
	if outPayload["text"] != "hello outbound" || outPayload["chat_id"] != "deploy" {
		t.Errorf("outbound payload = %v", outPayload)
	}
	// Webhook without an outbound URL cannot send.
	noOut := NewWebhookAdapter("x", config.WebhookConfig{Secret: "s"}, receiver.Client())
	if err := noOut.Send(context.Background(), "x", "hi"); err == nil {
		t.Error("Send without outbound URL should fail")
	}
	// Outbound HTTP error surfaces.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer badSrv.Close()
	badOut := NewWebhookAdapter("x", config.WebhookConfig{Secret: "s", OutboundURL: badSrv.URL}, badSrv.Client())
	if err := badOut.Send(context.Background(), "x", "hi"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("outbound error = %v", err)
	}
}

func TestDeliveryThroughAdapters(t *testing.T) {
	ft := &fakeTelegram{token: "T"}
	tgSrv := httptest.NewServer(ft.handler())
	defer tgSrv.Close()
	var dcMu sync.Mutex
	var dcBody map[string]any
	dcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		dcMu.Lock()
		_ = json.Unmarshal(raw, &dcBody)
		dcMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer dcSrv.Close()
	var whMu sync.Mutex
	var whText string
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		whMu.Lock()
		whText = body["text"]
		whMu.Unlock()
	}))
	defer whSrv.Close()

	cfg := config.GatewayConfig{
		Telegram: config.TelegramConfig{Token: "T", BaseURL: tgSrv.URL},
		Discord:  config.DiscordConfig{WebhookURL: dcSrv.URL + "/hook", BaseURL: dcSrv.URL},
		Webhooks: map[string]config.WebhookConfig{"alerts": {Secret: "s", OutboundURL: whSrv.URL + "/send"}},
	}
	d := NewDelivery(cfg, http.DefaultClient, "")
	ctx := context.Background()
	if err := d.Deliver(ctx, "telegram:555", "tg text"); err != nil {
		t.Fatalf("telegram delivery: %v", err)
	}
	if err := d.Deliver(ctx, "discord:777", "dc text"); err != nil {
		t.Fatalf("discord delivery: %v", err)
	}
	if err := d.Deliver(ctx, "webhook:alerts", "alert text"); err != nil {
		t.Fatalf("webhook delivery: %v", err)
	}
	ft.mu.Lock()
	if len(ft.sent) != 1 || ft.sent[0]["text"] != "tg text" || ft.sent[0]["chat_id"] != "555" {
		t.Errorf("telegram sent = %+v", ft.sent)
	}
	ft.mu.Unlock()
	dcMu.Lock()
	if dcBody["content"] != "dc text" {
		t.Errorf("discord body = %v", dcBody)
	}
	dcMu.Unlock()
	whMu.Lock()
	if whText != "alert text" {
		t.Errorf("webhook text = %q", whText)
	}
	whMu.Unlock()
	if err := d.Deliver(ctx, "webhook:other", "x"); err == nil {
		t.Error("missing outbound webhook should fail")
	}
}

func TestGatewayListenRunAndShutdown(t *testing.T) {
	env := newProcEnv(t, nil, false)
	cfg := config.Default()
	cfg.DataDir = env.cfg.DataDir
	cfg.Gateway.Addr = "127.0.0.1:0"
	gw, err := NewGateway(cfg, env.proc.Runner, env.st, env.proc.Memory, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gw.Addr() != "127.0.0.1:0" {
		t.Errorf("Addr before Listen = %q", gw.Addr())
	}
	if err := gw.Listen(); err != nil {
		t.Fatal(err)
	}
	addr := gw.Addr()
	if !strings.HasPrefix(addr, "127.0.0.1:") || strings.HasSuffix(addr, ":0") {
		t.Fatalf("bound address = %q", addr)
	}
	// Calling Listen twice keeps the same listener.
	if err := gw.Listen(); err != nil || gw.Addr() != addr {
		t.Errorf("second Listen = %v, %q", err, gw.Addr())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gw.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	var resp *http.Response
	for {
		resp, err = http.Get("http://" + addr + "/healthz")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Errorf("healthz = %d %s", resp.StatusCode, body)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v after cancel", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gateway did not shut down")
	}
}

func TestDispatch(t *testing.T) {
	run := func(ctx context.Context, h Handler, send func(context.Context, string, string) error, msg Inbound) {
		t.Helper()
		tr := &dispatchTracker{}
		dispatch(withDispatchTracker(ctx, tr), h, send, msg)
		tr.wg.Wait()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var sentTo, sentText string
	var sentCtxErr error
	// Even with a cancelled parent context, the reply is still sent.
	run(ctx, func(hctx context.Context, msg Inbound) (string, error) {
		return "reply after cancel", nil
	}, func(sctx context.Context, chatID, text string) error {
		sentTo, sentText, sentCtxErr = chatID, text, sctx.Err()
		return nil
	}, Inbound{ChatID: "chat-1"})
	if sentTo != "chat-1" || sentText != "reply after cancel" || sentCtxErr != nil {
		t.Errorf("dispatch send = %q %q %v", sentTo, sentText, sentCtxErr)
	}
	// Handler errors are sent as a friendly message.
	run(context.Background(), func(hctx context.Context, msg Inbound) (string, error) {
		return "", fmt.Errorf("boom")
	}, func(sctx context.Context, chatID, text string) error {
		sentText = text
		return nil
	}, Inbound{ChatID: "c"})
	if !strings.Contains(sentText, "Something went wrong: boom") {
		t.Errorf("error dispatch text = %q", sentText)
	}
	// Empty replies are not sent.
	sentText = ""
	run(context.Background(), func(hctx context.Context, msg Inbound) (string, error) {
		return "   ", nil
	}, func(sctx context.Context, chatID, text string) error {
		sentText = text
		return nil
	}, Inbound{ChatID: "c"})
	if sentText != "" {
		t.Errorf("empty reply was sent: %q", sentText)
	}
}
