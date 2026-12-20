package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/config"
)

// TestDiscordEmptyChannelBaseline checks that the first message posted into a
// channel that had no messages at startup is still processed. Previously the
// empty last id made every poll look like a baseline poll.
func TestDiscordEmptyChannelBaseline(t *testing.T) {
	var mu sync.Mutex
	posted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet:
			mu.Lock()
			has := posted
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if !has || !strings.Contains(r.URL.RawQuery, "after=") {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_, _ = w.Write([]byte(`[{"id":"201","channel_id":"ch1","content":"first message","author":{"id":"u1","username":"alice"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := NewDiscord(config.DiscordConfig{
		WebhookURL: srv.URL + "/webhook", BaseURL: srv.URL,
		ChannelIDs: []string{"ch1"}, PollSeconds: 1,
	}, srv.Client())
	ctx := context.Background()
	handled := make(chan Inbound, 2)
	handle := func(hctx context.Context, msg Inbound) (string, error) {
		handled <- msg
		return "got: " + msg.Text, nil
	}
	// Baseline against the empty channel.
	if err := d.pollChannel(ctx, "ch1", false, handle); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	mu.Lock()
	posted = true
	mu.Unlock()
	if err := d.pollChannel(ctx, "ch1", true, handle); err != nil {
		t.Fatalf("poll: %v", err)
	}
	select {
	case msg := <-handled:
		if msg.Text != "first message" || msg.MessageID != "201" {
			t.Errorf("handled = %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first message in an empty channel was dropped")
	}
}
