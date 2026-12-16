package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
)

func TestClientBlocksSilentGroupBeforeHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewClient("test-token", policy.New(wl, st), st)
	cli.SetBaseURL(srv.URL)

	_, err = cli.SendMessage(context.Background(), policy.TelegramRequest{
		ChatID: -1001000001,
		Kind:   policy.KindDirectReply,
		Text:   "should never send",
	}, nil)
	if !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls to Telegram API for blocked group, got %d", hits.Load())
	}

	// Admin DM succeeds and records event.
	dec, err := cli.SendMessage(context.Background(), policy.TelegramRequest{
		ChatID: 10001,
		Kind:   policy.KindDirectReply,
		Text:   "Admin check ok.",
	}, nil)
	if err != nil || !dec.Allow {
		t.Fatalf("expected admin DM sent, got dec=%+v err=%v", dec, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", hits.Load())
	}
}
