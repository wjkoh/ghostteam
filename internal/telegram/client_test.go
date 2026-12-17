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

	// SendChatAction blocks silent group before HTTP and succeeds for admin DM.
	if err := cli.SendChatAction(context.Background(), -1001000001, "typing"); !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked on SendChatAction, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 0 extra HTTP calls for blocked group typing, got %d", hits.Load())
	}
	if err := cli.SendChatAction(context.Background(), 10001, "typing"); err != nil {
		t.Fatalf("SendChatAction admin DM failed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 total HTTP calls after admin typing, got %d", hits.Load())
	}
}

func TestClientGetFileAndDownloadVoice(t *testing.T) {
	voiceBytes := []byte("OggS-fake-opus-voice-note-20s")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/bottest-token/getFile":
			switch r.URL.Query().Get("file_id") {
			case "voice_ok":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"voice_ok","file_size":29,"file_path":"voice/file_42.oga"}}`))
			case "voice_traversal":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"voice_traversal","file_path":"../../etc/passwd"}}`))
			case "voice_too_big":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"voice_too_big","file_size":99999999,"file_path":"voice/huge.oga"}}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false,"description":"file not found"}`))
			}
		case r.URL.Path == "/file/bottest-token/voice/file_42.oga":
			w.Header().Set("Content-Type", "audio/ogg; codecs=opus")
			_, _ = w.Write(voiceBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg_voice.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewClient("test-token", policy.New(wl, st), st)
	cli.SetBaseURL(srv.URL)

	data, mimeType, err := cli.DownloadFile(context.Background(), "voice_ok")
	if err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if string(data) != string(voiceBytes) {
		t.Fatalf("unexpected voice bytes: got %q", string(data))
	}
	if mimeType != "audio/ogg" {
		t.Fatalf("expected audio/ogg, got %q", mimeType)
	}

	if _, _, err := cli.DownloadFile(context.Background(), "voice_traversal"); err == nil {
		t.Fatal("expected unsafe file_path to be rejected")
	}
	if _, _, err := cli.DownloadFile(context.Background(), "voice_too_big"); err == nil {
		t.Fatal("expected oversized voice file to be rejected")
	}
	if _, _, err := cli.DownloadFile(context.Background(), "missing"); err == nil {
		t.Fatal("expected ok=false getFile to return error")
	}
}
