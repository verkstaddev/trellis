package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/verkstaddev/trellis/internal/config"
)

const discordMaxMessage = 2000

// Discord sends messages through a webhook URL or the channel REST endpoint
// and reads channel messages by polling the REST API with a bot token.
type Discord struct {
	botToken     string
	webhookURL   string
	baseURL      string
	channelIDs   []string
	PollInterval time.Duration
	client       *http.Client

	last map[string]string
	seen map[string]bool
}

// NewDiscord builds a Discord adapter.
func NewDiscord(dc config.DiscordConfig, client *http.Client) *Discord {
	base := strings.TrimRight(strings.TrimSpace(dc.BaseURL), "/")
	if base == "" {
		base = "https://discord.com/api/v10"
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	interval := time.Duration(dc.PollSeconds) * time.Second
	if interval <= 0 {
		interval = 3 * time.Second
	}
	return &Discord{
		botToken: dc.BotToken, webhookURL: dc.WebhookURL, baseURL: base,
		channelIDs: dc.ChannelIDs, PollInterval: interval, client: client,
		last: map[string]string{}, seen: map[string]bool{},
	}
}

// Name returns "discord".
func (d *Discord) Name() string { return "discord" }

// Send posts a message, splitting long replies. A channel id with a bot token
// posts to that channel; otherwise the webhook URL is used.
func (d *Discord) Send(ctx context.Context, chatID, text string) error {
	chatID = strings.TrimSpace(chatID)
	useChannel := d.botToken != "" && chatID != ""
	if !useChannel && d.webhookURL == "" {
		if d.botToken != "" {
			return errors.New("discord: channel id is empty")
		}
		return errors.New("discord: no webhook_url or bot_token configured")
	}
	for _, chunk := range splitMessage(text, discordMaxMessage) {
		payload := map[string]any{"content": chunk, "allowed_mentions": map[string]any{"parse": []string{}}}
		if useChannel {
			u := d.baseURL + "/channels/" + chatID + "/messages"
			if err := d.post(ctx, u, map[string]string{"Authorization": "Bot " + d.botToken}, payload); err != nil {
				return err
			}
			continue
		}
		if err := d.post(ctx, d.webhookURL, nil, payload); err != nil {
			return err
		}
	}
	return nil
}

func (d *Discord) post(ctx context.Context, u string, headers map[string]string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Trellis/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("discord send: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

type discordMessage struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	Content   string `json:"content"`
	Author    struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Bot      bool   `json:"bot"`
	} `json:"author"`
	Attachments []struct {
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		URL         string `json:"url"`
		Size        int    `json:"size"`
	} `json:"attachments"`
}

func (d *Discord) fetchMessages(ctx context.Context, channelID string, query string) ([]discordMessage, error) {
	u := d.baseURL + "/channels/" + channelID + "/messages"
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if d.botToken != "" {
		req.Header.Set("Authorization", "Bot "+d.botToken)
	}
	req.Header.Set("User-Agent", "Trellis/1.0")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("discord fetch messages: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out []discordMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("discord decode messages: %w", err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (d *Discord) downloadAttachment(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("discord attachment download: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 25<<20))
}

func isAudioFile(name, contentType string) bool {
	if strings.HasPrefix(strings.ToLower(contentType), "audio/") {
		return true
	}
	low := strings.ToLower(name)
	for _, ext := range []string{".ogg", ".mp3", ".wav", ".m4a", ".flac", ".opus", ".webm"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

// pollChannel checks one channel. On the first successful check (or when
// process is false) it only records the newest message id so old history is
// not answered after a restart. A separate seen map tracks that baseline,
// because a channel with no messages yet also has an empty last id.
func (d *Discord) pollChannel(ctx context.Context, channelID string, process bool, handle Handler) error {
	last := d.last[channelID]
	if !process || !d.seen[channelID] {
		msgs, err := d.fetchMessages(ctx, channelID, "limit=1")
		if err != nil {
			return err
		}
		d.seen[channelID] = true
		if len(msgs) > 0 {
			d.last[channelID] = msgs[len(msgs)-1].ID
		}
		return nil
	}
	msgs, err := d.fetchMessages(ctx, channelID, "limit=50&after="+last)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if m.ID <= last {
			continue
		}
		d.last[channelID] = m.ID
		if m.Author.Bot {
			continue
		}
		text := strings.TrimSpace(m.Content)
		var audio []byte
		audioName := ""
		for _, att := range m.Attachments {
			if isAudioFile(att.Filename, att.ContentType) && att.URL != "" {
				data, derr := d.downloadAttachment(ctx, att.URL)
				if derr != nil {
					text += "\n[voice memo download failed: " + derr.Error() + "]"
					continue
				}
				audio = data
				audioName = att.Filename
				break
			}
		}
		if text == "" && len(audio) == 0 {
			continue
		}
		msg := Inbound{
			Platform: "discord", ChatID: channelID, UserID: m.Author.ID,
			Username: m.Author.Username, Text: text, Audio: audio, AudioName: audioName, MessageID: m.ID,
		}
		dispatch(ctx, handle, d.Send, msg)
	}
	return nil
}

// Start polls every configured channel until ctx is cancelled.
func (d *Discord) Start(ctx context.Context, handle Handler) error {
	if len(d.channelIDs) == 0 {
		return errors.New("discord: no channel_ids configured for polling")
	}
	if d.botToken == "" {
		return errors.New("discord: bot_token is required for polling")
	}
	for _, ch := range d.channelIDs {
		if err := d.pollChannel(ctx, ch, false, handle); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	interval := d.PollInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			for _, ch := range d.channelIDs {
				if err := d.pollChannel(ctx, ch, true, handle); err != nil && ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
	}
}
