package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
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

func TestClientGetUpdatesCallbackHTMLFallbackAndMimeInference(t *testing.T) {
	var sendCalls atomic.Int32
	var gotCallbackText string
	var gotFallbackText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottest-token/getUpdates":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":42,"message":{"message_id":1,"chat":{"id":10001,"type":"private"},"from":{"id":10001},"text":"hello"}}]}`))
		case "/bottest-token/sendMessage":
			n := sendCalls.Add(1)
			if n == 1 {
				http.Error(w, `{"ok":false,"description":"Bad Request: can't parse entities"}`, http.StatusBadRequest)
				return
			}
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotFallbackText = body.Text
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":9}}`))
		case "/bottest-token/answerCallbackQuery":
			gotCallbackText = "acked"
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "/bottest-token/editMessageText":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":9}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg_more.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewClient("test-token", policy.New(wl, st), st)
	cli.SetBaseURL(srv.URL)

	updates, err := cli.GetUpdates(context.Background(), 0, 1)
	if err != nil || len(updates) != 1 || updates[0].UpdateID != 42 {
		t.Fatalf("GetUpdates: updates=%+v err=%v", updates, err)
	}

	// HTML parse failure strips raw tags cleanly and retries once as plain text.
	dec, err := cli.SendMessage(context.Background(), policy.TelegramRequest{
		ChatID:    10001,
		Kind:      policy.KindDirectReply,
		Text:      `<b>Unclosed tag &amp; <a href="https://example.com/a">Link A</a>`,
		ParseMode: "HTML",
	}, nil)
	if err != nil || !dec.Allow || sendCalls.Load() != 2 {
		t.Fatalf("expected HTML 400 fallback retry to succeed, dec=%+v calls=%d err=%v", dec, sendCalls.Load(), err)
	}
	if strings.Contains(gotFallbackText, "<b>") || strings.Contains(gotFallbackText, "<a ") || !strings.Contains(gotFallbackText, "Link A: https://example.com/a") {
		t.Fatalf("expected stripped plain-text fallback without raw HTML, got %q", gotFallbackText)
	}

	if err := cli.AnswerCallback(context.Background(), "cb_1", "Saved"); err != nil || gotCallbackText != "acked" {
		t.Fatalf("AnswerCallback: err=%v got=%q", err, gotCallbackText)
	}
	if err := cli.EditMessageText(context.Background(), -1001000001, 9, "blocked silent edit", "", nil); !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected silent group EditMessageText blocked, got %v", err)
	}
	if err := cli.EditMessageText(context.Background(), 10001, 9, "Updated ✅", "", &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}); err != nil {
		t.Fatalf("EditMessageText admin DM failed: %v", err)
	}

	cases := map[string]string{
		"documents/memo.pdf":   "application/pdf",
		"photos/screen.png":    "image/png",
		"photos/snap.jpg":      "image/jpeg",
		"documents/deck.pptx":  "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"documents/spec.docx":  "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"documents/sheet.xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"documents/notes.md":   "text/markdown",
		"documents/data.csv":   "text/csv",
		"voice/clip.oga":       "audio/ogg",
	}
	for path, want := range cases {
		if got := inferTelegramMimeType(path, nil); got != want {
			t.Fatalf("inferTelegramMimeType(%q)=%q want %q", path, got, want)
		}
	}
}

func TestClientIsChatMember(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottest-token/getChatMember" {
			http.NotFound(w, r)
			return
		}
		uid := r.URL.Query().Get("user_id")
		w.Header().Set("Content-Type", "application/json")
		switch uid {
		case "10001":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"creator"}}`))
		case "10002":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"member"}}`))
		case "10003":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"left"}}`))
		case "10004":
			http.Error(w, `{"ok":false,"description":"Bad Request: user not found"}`, http.StatusBadRequest)
		default:
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cli := NewClient("test-token", nil, nil)
	cli.SetBaseURL(srv.URL)

	for uid, want := range map[int64]bool{10001: true, 10002: true, 10003: false, 10004: false} {
		got, err := cli.IsChatMember(context.Background(), -99020, uid)
		if err != nil || got != want {
			t.Fatalf("IsChatMember(%d) = (%v, %v), want (%v, nil)", uid, got, err, want)
		}
	}
	if _, err := cli.IsChatMember(context.Background(), -99020, 99999); err == nil {
		t.Fatal("expected error on 500 getChatMember response")
	}
	unconfigured := NewClient("", nil, nil)
	if _, err := unconfigured.IsChatMember(context.Background(), -99020, 10001); err == nil {
		t.Fatal("expected error when bot token unset")
	}
}

func TestClientRedactsBotTokenFromTransportErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	closedURL := srv.URL
	srv.Close() // Force immediate connection-refused *url.Error embedding full request URL.

	secretTok := "123456789:AAFakeSecretBotTokenValueXYZ"
	cli := NewClient(secretTok, nil, nil)
	cli.SetBaseURL(closedURL)

	_, err := cli.GetUpdates(context.Background(), 0, 1)
	if err == nil {
		t.Fatal("expected transport error on closed server")
	}
	if strings.Contains(err.Error(), secretTok) {
		t.Fatalf("telegram client leaked raw bot token in error: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in sanitized error, got %q", err.Error())
	}
}

func TestClientSendDocumentPolicyAndHTMLFallback(t *testing.T) {
	var docCalls atomic.Int32
	var gotFilename string
	var gotCaption string
	var gotData []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottest-token/sendDocument" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		n := docCalls.Add(1)
		if r.FormValue("parse_mode") == "HTML" && strings.Contains(r.FormValue("caption"), "<b>Unclosed") {
			http.Error(w, `{"ok":false,"description":"Bad Request: can't parse entities"}`, http.StatusBadRequest)
			return
		}
		gotCaption = r.FormValue("caption")
		f, hdr, err := r.FormFile("document")
		if err != nil {
			http.Error(w, "missing document", http.StatusBadRequest)
			return
		}
		defer func() { _ = f.Close() }()
		gotFilename = hdr.Filename
		var buf [64]byte
		nr, _ := f.Read(buf[:])
		gotData = append([]byte(nil), buf[:nr]...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + string(rune('0'+n)) + `}}`))
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -100999888, Name: "Acme Release Room", Mode: config.ModeApprovalGatedPost},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg_doc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewClient("test-token", policy.New(wl, st), st)
	cli.SetBaseURL(srv.URL)
	pdfBytes := []byte("%PDF-1.4\n%smoke\n%%EOF\n")

	// 1. Silent group is blocked fail-closed BEFORE any HTTP call.
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID:          wl.SilentGroupChats[0].ChatID,
		Kind:            policy.KindGroupRecap,
		AdminPreApprove: true,
	}, "deck.pdf", pdfBytes); !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected silent group block, got %v", err)
	}
	if docCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for blocked silent group, got %d", docCalls.Load())
	}

	// 2. Approval-gated group without AdminPreApprove is blocked fail-closed.
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID: -100999888,
		Kind:   policy.KindGroupRecap,
	}, "deck.pdf", pdfBytes); !errors.Is(err, policy.ErrGroupApprovalRequired) {
		t.Fatalf("expected group approval block, got %v", err)
	}
	if docCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls without AdminPreApprove, got %d", docCalls.Load())
	}

	// 3. Approved group upload with malformed HTML caption retries cleanly with stripped plain text.
	dec, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID:          -100999888,
		Kind:            policy.KindGroupRecap,
		Text:            `<b>Unclosed &amp; <a href="https://example.com/deck">Slide Deck</a>`,
		ParseMode:       "HTML",
		AdminPreApprove: true,
	}, "/tmp/nested/release-v0.1.1.pdf", pdfBytes)
	if err != nil || !dec.Allow || docCalls.Load() != 2 {
		t.Fatalf("expected approved SendDocument with HTML fallback retry, dec=%+v calls=%d err=%v", dec, docCalls.Load(), err)
	}
	if gotFilename != "release-v0.1.1.pdf" {
		t.Fatalf("expected sanitized basename filename, got %q", gotFilename)
	}
	if string(gotData) != string(pdfBytes) {
		t.Fatalf("uploaded PDF payload mismatch: got %q", string(gotData))
	}
	if strings.Contains(gotCaption, "<b>") || !strings.Contains(gotCaption, "Slide Deck: https://example.com/deck") {
		t.Fatalf("expected stripped plain-text caption without raw HTML, got %q", gotCaption)
	}

	// 4. never_dm_observer_only user is blocked fail-closed with 0 additional HTTP calls.
	beforeCalls := docCalls.Load()
	var observerID int64
	for _, u := range wl.Users {
		if u.Tier == config.TierNeverDM {
			observerID = u.TelegramID
			break
		}
	}
	if observerID == 0 {
		t.Fatal("expected never_dm_observer_only user in whitelist.example.json")
	}
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID: observerID,
		Kind:   policy.KindDirectReply,
	}, "deck.pdf", pdfBytes); !errors.Is(err, policy.ErrUserNeverDM) {
		t.Fatalf("expected never_dm block on SendDocument, got %v", err)
	}

	// 5. Validation guards: empty filename, empty payload, and >50 MiB payload fail before HTTP.
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID: -100999888, Kind: policy.KindGroupRecap, AdminPreApprove: true,
	}, "   ", pdfBytes); err == nil {
		t.Fatal("expected error for blank filename")
	}
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID: -100999888, Kind: policy.KindGroupRecap, AdminPreApprove: true,
	}, "deck.pdf", nil); err == nil {
		t.Fatal("expected error for empty payload")
	}
	if _, err := cli.SendDocument(context.Background(), policy.TelegramRequest{
		ChatID: -100999888, Kind: policy.KindGroupRecap, AdminPreApprove: true,
	}, "huge.pdf", make([]byte, maxUploadDocumentBytes+1)); err == nil {
		t.Fatal("expected error for >50 MiB payload")
	}
	if docCalls.Load() != beforeCalls {
		t.Fatalf("expected 0 HTTP calls for policy/validation rejections, got %d extra", docCalls.Load()-beforeCalls)
	}
}

func TestBuildValidMinimalPDFHasValidXrefStructure(t *testing.T) {
	pdf := buildValidMinimalPDF("Smoke Test (v1)")
	s := string(pdf)
	for _, token := range []string{"%PDF-1.4\n", "/Type /Catalog", "/Type /Pages", "/Type /Page", "/MediaBox", "xref\n0 6\n", "startxref\n", "%%EOF\n"} {
		if !strings.Contains(s, token) {
			t.Fatalf("generated PDF missing required structure token %q", token)
		}
	}
	// Verify every xref byte offset points directly to its corresponding "N 0 obj" header.
	xrefStart := strings.Index(s, "xref\n0 6\n")
	if xrefStart < 0 {
		t.Fatal("missing xref table")
	}
	lines := strings.Split(s[xrefStart:], "\n")
	for objNum := 1; objNum <= 5; objNum++ {
		entry := lines[2+objNum]
		var off int
		if _, err := fmt.Sscanf(entry, "%10d", &off); err != nil {
			t.Fatalf("parse xref entry %q: %v", entry, err)
		}
		wantPrefix := fmt.Sprintf("%d 0 obj", objNum)
		if off <= 0 || off+len(wantPrefix) > len(s) || s[off:off+len(wantPrefix)] != wantPrefix {
			t.Fatalf("xref offset %d for obj %d points to %q, want %q", off, objNum, s[off:min(len(s), off+12)], wantPrefix)
		}
	}
}
