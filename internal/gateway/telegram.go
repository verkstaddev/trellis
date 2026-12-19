package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/store"
)

const telegramMaxMessage = 4000

// Telegram is the Telegram Bot API adapter. It reads updates by long polling,
// or receives them as webhooks when Poll is false and WebhookSecret is set.
type Telegram struct {
	token         string
	baseURL       string
	poll          bool
	webhookSecret string
	client        *http.Client
	offset        int64
	pollTimeout   int
	store         *store.Store
}

// NewTelegram builds a Telegram adapter. baseURL defaults to the public Bot
// API and can point at a fake server in tests.
func NewTelegram(tc config.TelegramConfig, client *http.Client) *Telegram {
	base := strings.TrimRight(strings.TrimSpace(tc.BaseURL), "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	return &Telegram{token: tc.Token, baseURL: base, poll: tc.Poll, webhookSecret: tc.WebhookSecret, client: client, pollTimeout: 1}
}

// UseStore makes the polling offset persistent, so a restart does not
// replay updates Telegram still has queued.
func (t *Telegram) UseStore(st *store.Store) { t.store = st }

func (t *Telegram) offsetKey() string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(t.token + "|" + t.baseURL))
	return fmt.Sprintf("telegram:offset:%x", h.Sum64())
}

// Name returns "telegram".
func (t *Telegram) Name() string { return "telegram" }

// WebhookPath returns the HTTP path for Telegram webhook updates.
func (t *Telegram) WebhookPath() string { return "/webhook/telegram" }

func (t *Telegram) apiURL(method string) string {
	return t.baseURL + "/bot" + t.token + "/" + method
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	MessageID int64    `json:"message_id"`
	From      *tgUser  `json:"from"`
	Chat      tgChat   `json:"chat"`
	Text      string   `json:"text"`
	Caption   string   `json:"caption"`
	Voice     *tgVoice `json:"voice"`
	Audio     *tgVoice `json:"audio"`
	Document  *tgDoc   `json:"document"`
}

type tgDoc struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
}

type tgUser struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type tgVoice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
	FileName string `json:"file_name"`
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

func (t *Telegram) call(ctx context.Context, method string, query url.Values, payload any) (json.RawMessage, error) {
	u := t.apiURL(method)
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var tr tgResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, fmt.Errorf("telegram %s: HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if !tr.OK {
		return nil, fmt.Errorf("telegram %s failed: %s", method, firstNonEmpty(tr.Description, fmt.Sprintf("HTTP %d", resp.StatusCode)))
	}
	return tr.Result, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Send posts a text message, splitting long replies.
func (t *Telegram) Send(ctx context.Context, chatID, text string) error {
	if t.token == "" {
		return errors.New("telegram: token is empty")
	}
	for _, chunk := range splitMessage(text, telegramMaxMessage) {
		payload := map[string]any{"chat_id": chatID, "text": chunk}
		if _, err := t.call(ctx, "sendMessage", nil, payload); err != nil {
			return err
		}
	}
	return nil
}

func (t *Telegram) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	q := url.Values{}
	if offset > 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	q.Set("timeout", strconv.Itoa(t.pollTimeout))
	raw, err := t.call(ctx, "getUpdates", q, nil)
	if err != nil {
		return nil, err
	}
	var out []tgUpdate
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("telegram getUpdates decode: %w", err)
	}
	return out, nil
}

func (t *Telegram) downloadFile(ctx context.Context, fileID string) ([]byte, error) {
	q := url.Values{"file_id": {fileID}}
	raw, err := t.call(ctx, "getFile", q, nil)
	if err != nil {
		return nil, err
	}
	var info struct {
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.FilePath == "" {
		return nil, errors.New("telegram getFile returned no file_path")
	}
	segs := strings.Split(info.FilePath, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	fileURL := t.baseURL + "/file/bot" + t.token + "/" + strings.Join(segs, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("telegram file download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 25<<20))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// toInbound converts an update. It returns nil for updates that carry no
// usable message. Voice memos are downloaded and attached as audio.
func (t *Telegram) toInbound(ctx context.Context, u tgUpdate) *Inbound {
	m := u.Message
	if m == nil || m.From == nil || m.From.IsBot {
		return nil
	}
	in := &Inbound{
		Platform:  "telegram",
		ChatID:    strconv.FormatInt(m.Chat.ID, 10),
		UserID:    strconv.FormatInt(m.From.ID, 10),
		Username:  m.From.Username,
		Text:      m.Text,
		MessageID: strconv.FormatInt(m.MessageID, 10),
	}
	if in.Text == "" {
		in.Text = m.Caption
	}
	voice := m.Voice
	name := "voice.ogg"
	if voice == nil && m.Audio != nil {
		voice = m.Audio
		name = m.Audio.FileName
		if name == "" {
			name = "audio.mp3"
		}
	}
	if voice == nil && m.Document != nil && strings.HasPrefix(strings.ToLower(m.Document.MimeType), "audio/") {
		voice = &tgVoice{FileID: m.Document.FileID, FileName: m.Document.FileName}
		name = m.Document.FileName
		if name == "" {
			name = "audio"
		}
	}
	if voice != nil && voice.FileID != "" {
		if voice.FileName != "" {
			name = voice.FileName
		}
		data, err := t.downloadFile(ctx, voice.FileID)
		if err != nil {
			note := "[voice memo received, but download failed: " + err.Error() + "]"
			if in.Text != "" {
				in.Text += "\n" + note
			} else {
				in.Text = note
			}
		} else {
			in.Audio = data
			in.AudioName = name
		}
	}
	if in.Text == "" && len(in.Audio) == 0 {
		return nil
	}
	return in
}

// Start polls getUpdates until ctx is cancelled.
func (t *Telegram) Start(ctx context.Context, handle Handler) error {
	if t.token == "" {
		return errors.New("telegram: token is empty")
	}
	key := t.offsetKey()
	if t.store != nil {
		if v, err := t.store.GetKV(key); err == nil && v != "" {
			if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n > t.offset {
				t.offset = n
			}
		}
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		updates, err := t.getUpdates(ctx, t.offset)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		for _, u := range updates {
			if u.UpdateID >= t.offset {
				t.offset = u.UpdateID + 1
			}
			in := t.toInbound(ctx, u)
			if in == nil {
				continue
			}
			msg := *in
			dispatch(ctx, handle, t.Send, msg)
		}
		if len(updates) > 0 && t.store != nil {
			_ = t.store.SetKV(key, strconv.FormatInt(t.offset, 10))
		}
		if len(updates) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(30 * time.Millisecond):
			}
		}
	}
}

// WebhookHandler verifies the Telegram secret token header, accepts one
// update and processes it in the background.
func (t *Telegram) WebhookHandler(handle Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !SecureEqual(t.webhookSecret, r.Header.Get("X-Telegram-Bot-Api-Secret-Token")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var u tgUpdate
		if err := json.Unmarshal(raw, &u); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// Acknowledge quickly; downloading voice and running the agent can take
		// longer than Telegram's webhook timeout.
		if in := t.toInbound(r.Context(), u); in != nil {
			msg := *in
			dispatch(context.WithoutCancel(r.Context()), handle, t.Send, msg)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
}
