package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/auzzybuilds/trellis/internal/config"
)

const maxWebhookBody = 1 << 20

// WebhookAdapter is a generic HTTP webhook platform. Inbound requests must
// carry a valid HMAC signature (X-Trellis-Signature: sha256=<hex>) or the
// shared secret token (X-Trellis-Token).
type WebhookAdapter struct {
	name   string
	cfg    config.WebhookConfig
	client *http.Client
}

// NewWebhookAdapter builds a named webhook adapter.
func NewWebhookAdapter(name string, wc config.WebhookConfig, client *http.Client) *WebhookAdapter {
	if client == nil {
		client = &http.Client{}
	}
	return &WebhookAdapter{name: name, cfg: wc, client: client}
}

// Name returns "webhook".
func (w *WebhookAdapter) Name() string { return "webhook" }

// WebhookPath returns the inbound path for this webhook.
func (w *WebhookAdapter) WebhookPath() string { return "/webhook/" + w.name }

type webhookRequest struct {
	ChatID      string `json:"chat_id"`
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	Text        string `json:"text"`
	AudioBase64 string `json:"audio_base64"`
	AudioName   string `json:"audio_name"`
	MessageID   string `json:"message_id"`
}

// Authorized checks the request signature or token against the secret.
func (w *WebhookAdapter) Authorized(r *http.Request, body []byte) bool {
	if w.cfg.Secret == "" {
		return false
	}
	if VerifySignature(w.cfg.Secret, body, r.Header.Get("X-Trellis-Signature")) {
		return true
	}
	return SecureEqual(w.cfg.Secret, r.Header.Get("X-Trellis-Token"))
}

// WebhookHandler verifies and processes one webhook call, returning the reply
// as JSON: {"reply": "..."}.
func (w *WebhookAdapter) WebhookHandler(handle Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(rw, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
		if err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "cannot read body"})
			return
		}
		if len(body) > maxWebhookBody {
			writeJSON(rw, http.StatusRequestEntityTooLarge, map[string]any{"error": "body too large"})
			return
		}
		if !w.Authorized(r, body) {
			writeJSON(rw, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		var req webhookRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
			return
		}
		var audio []byte
		if strings.TrimSpace(req.AudioBase64) != "" {
			audio, err = base64.StdEncoding.DecodeString(req.AudioBase64)
			if err != nil {
				writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "audio_base64 is not valid base64"})
				return
			}
		}
		if strings.TrimSpace(req.Text) == "" && len(audio) == 0 {
			writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "text or audio_base64 is required"})
			return
		}
		chatID := strings.TrimSpace(req.ChatID)
		if chatID == "" {
			chatID = strings.TrimSpace(req.UserID)
		}
		if chatID == "" {
			chatID = "webhook-default"
		}
		userID := strings.TrimSpace(req.UserID)
		if userID == "" {
			userID = chatID
		}
		name := req.AudioName
		if name == "" {
			name = "voice.ogg"
		}
		msg := Inbound{
			Platform: "webhook", ChatID: chatID, UserID: userID, Username: req.Username,
			Text: req.Text, Audio: audio, AudioName: name, MessageID: req.MessageID,
		}
		reply, herr := handle(r.Context(), msg)
		if herr != nil {
			writeJSON(rw, http.StatusOK, map[string]any{"reply": "", "error": herr.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"reply": reply})
	})
}

// Send posts a reply to the configured outbound URL, signed when a secret is
// set.
func (w *WebhookAdapter) Send(ctx context.Context, chatID, text string) error {
	if strings.TrimSpace(w.cfg.OutboundURL) == "" {
		return errors.New("webhook: outbound_url is not configured")
	}
	payload, err := json.Marshal(map[string]any{"chat_id": chatID, "text": text})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.OutboundURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if w.cfg.Secret != "" {
		req.Header.Set("X-Trellis-Signature", Sign(w.cfg.Secret, payload))
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("webhook send: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
