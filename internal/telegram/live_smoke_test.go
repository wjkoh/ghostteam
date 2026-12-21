package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

// TestLiveTelegramBotAPIInteraction runs an opt-in live round-trip smoke test
// against https://api.telegram.org when GHOSTTEAM_LIVE_TG_TEST=1 is set.
// Skipped automatically during offline `go test ./...` so CI remains $0.00 and network-free.
//
// Required env vars when enabled:
//   - GHOSTTEAM_LIVE_TG_TEST=1
//   - TELEGRAM_BOT_TOKEN=<live bot token>
//   - TELEGRAM_SMOKE_CHAT_ID=<sandbox group or admin DM chat_id>
func TestLiveTelegramBotAPIInteraction(t *testing.T) {
	if os.Getenv("GHOSTTEAM_LIVE_TG_TEST") != "1" {
		t.Skip("set GHOSTTEAM_LIVE_TG_TEST=1 to run live Telegram Bot API smoke test")
	}
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	chatStr := strings.TrimSpace(os.Getenv("TELEGRAM_SMOKE_CHAT_ID"))
	if token == "" || chatStr == "" {
		t.Fatal("TELEGRAM_BOT_TOKEN and TELEGRAM_SMOKE_CHAT_ID are required when GHOSTTEAM_LIVE_TG_TEST=1")
	}
	chatID, err := strconv.ParseInt(chatStr, 10, 64)
	if err != nil || chatID == 0 {
		t.Fatalf("invalid TELEGRAM_SMOKE_CHAT_ID %q: %v", chatStr, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	httpCli := &http.Client{Timeout: 15 * time.Second}

	deleteMsg := func(msgID int) {
		if msgID <= 0 {
			return
		}
		delCtx, delCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer delCancel()
		payload, _ := json.Marshal(map[string]any{"chat_id": chatID, "message_id": msgID})
		req, _ := http.NewRequestWithContext(delCtx, http.MethodPost,
			fmt.Sprintf("https://api.telegram.org/bot%s/deleteMessage", token), bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpCli.Do(req)
		if err != nil {
			t.Errorf("deleteMessage(%d) transport error: %v", msgID, err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var delOut struct {
			OK          bool   `json:"ok"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&delOut); err != nil || !delOut.OK {
			t.Errorf("deleteMessage(%d) failed: status=%d out=%+v err=%v", msgID, resp.StatusCode, delOut, err)
		}
	}

	// 1. Verify live bot identity via getMe.
	reqMe, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://api.telegram.org/bot%s/getMe", token), nil)
	respMe, err := httpCli.Do(reqMe)
	if err != nil {
		t.Fatalf("getMe failed: %v", err)
	}
	defer func() { _ = respMe.Body.Close() }()
	var meOut struct {
		OK     bool `json:"ok"`
		Result struct {
			IsBot    bool   `json:"is_bot"`
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.NewDecoder(respMe.Body).Decode(&meOut); err != nil || !meOut.OK || !meOut.Result.IsBot {
		t.Fatalf("unexpected getMe response: %+v err=%v", meOut, err)
	}
	t.Logf("live bot verified: @%s", meOut.Result.Username)

	// 2. Send a real bilingual HTML message and assert Telegram parses bold, code, and text_link entities.
	htmlText := "<b>GhostTeam Live Smoke Test</b>\n" +
		"• <code>T1-SMOKE</code> 한국어와 English HTML 엔티티 검증 &amp; 링크 확인\n" +
		`<a href="https://example.com/smoke">Verified Link</a>`
	sendBody, _ := json.Marshal(map[string]any{
		"chat_id":                  chatID,
		"text":                     htmlText,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
		"disable_notification":     true,
	})
	reqSend, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token), bytes.NewReader(sendBody))
	reqSend.Header.Set("Content-Type", "application/json")
	respSend, err := httpCli.Do(reqSend)
	if err != nil {
		t.Fatalf("live sendMessage HTML failed: %v", err)
	}
	defer func() { _ = respSend.Body.Close() }()
	var sendOut struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			MessageID int    `json:"message_id"`
			Text      string `json:"text"`
			Entities  []struct {
				Type string `json:"type"`
				URL  string `json:"url"`
			} `json:"entities"`
		} `json:"result"`
	}
	if err := json.NewDecoder(respSend.Body).Decode(&sendOut); err != nil || !sendOut.OK || sendOut.Result.MessageID <= 0 {
		t.Fatalf("live HTML send rejected: status=%d out=%+v err=%v", respSend.StatusCode, sendOut, err)
	}
	t.Cleanup(func() { deleteMsg(sendOut.Result.MessageID) })

	types := map[string]bool{}
	for _, e := range sendOut.Result.Entities {
		types[e.Type] = true
	}
	for _, want := range []string{"bold", "code", "text_link"} {
		if !types[want] {
			t.Fatalf("expected Telegram to parse %q entity in live message, got entities=%+v text=%q", want, sendOut.Result.Entities, sendOut.Result.Text)
		}
	}
	if strings.Contains(sendOut.Result.Text, "<b>") || strings.Contains(sendOut.Result.Text, "<a ") {
		t.Fatalf("raw HTML leaked into live Telegram text: %q", sendOut.Result.Text)
	}

	// 3. Exercise real Client.SendMessage HTTP 400 fallback stripping against live api.telegram.org.
	wl := &config.Whitelist{
		TeamID:              "live-smoke",
		BotHandle:           "@smoke_bot",
		EmailAddress:        "smoke@example.com",
		GhostbookURL:        "https://book.example.com",
		AllowedEmailDomains: []string{"example.com"},
		MaxTelegramChars:    500,
		MaxDirectReplyChars: 2400,
		Users: []config.User{
			{TelegramID: 10001, DisplayName: "Smoke Admin", Tier: config.TierPilotAdmin},
		},
		ApprovalGatedGroups: []config.GroupChat{
			{ChatID: chatID, Name: "Live Smoke Sandbox", Mode: config.ModeApprovalGatedPost},
		},
	}
	if chatID > 0 {
		wl.Users = []config.User{{TelegramID: chatID, DisplayName: "Smoke Admin", Tier: config.TierPilotAdmin}}
		wl.ApprovalGatedGroups = nil
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "live_smoke.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cli := NewClient(token, policy.New(wl, st), st)
	var fallbackMsgID int
	var fallbackRenderedText string
	var got400 bool
	origRT := http.DefaultTransport
	cli.http = &http.Client{
		Timeout: 15 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := origRT.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode == http.StatusBadRequest {
				got400 = true
				return resp, nil
			}
			var buf bytes.Buffer
			if _, rErr := buf.ReadFrom(resp.Body); rErr == nil {
				_ = resp.Body.Close()
				var parsed struct {
					OK     bool `json:"ok"`
					Result struct {
						MessageID int    `json:"message_id"`
						Text      string `json:"text"`
					} `json:"result"`
				}
				if json.Unmarshal(buf.Bytes(), &parsed) == nil && parsed.OK {
					fallbackMsgID = parsed.Result.MessageID
					fallbackRenderedText = parsed.Result.Text
				}
				resp.Body = ioNopCloser(bytes.NewReader(buf.Bytes()))
			}
			return resp, nil
		}),
	}
	t.Cleanup(func() { deleteMsg(fallbackMsgID) })

	kind := policy.KindDirectReply
	adminPreApprove := false
	if chatID < 0 {
		kind = policy.KindGroupRecap
		adminPreApprove = true
	}
	dec, err := cli.SendMessage(ctx, policy.TelegramRequest{
		ChatID:          chatID,
		Kind:            kind,
		Text:            `<b>Live fallback &amp; <a href="https://example.com/fb">Smoke Link</a> without close`,
		ParseMode:       "HTML",
		AdminPreApprove: adminPreApprove,
	}, nil)
	if err != nil || !dec.Allow {
		t.Fatalf("live Client.SendMessage malformed HTML fallback failed: dec=%+v err=%v", dec, err)
	}
	if !got400 {
		t.Fatal("expected live Telegram API to reject malformed HTML with HTTP 400 on attempt 1")
	}
	if fallbackMsgID <= 0 || strings.Contains(fallbackRenderedText, "<b>") || strings.Contains(fallbackRenderedText, "<a ") || !strings.Contains(fallbackRenderedText, "Smoke Link: https://example.com/fb") {
		t.Fatalf("unexpected live fallback text (msg_id=%d): %q", fallbackMsgID, fallbackRenderedText)
	}

	// 4. Exercise real policy-gated Client.SendDocument with a minimal valid PDF against live api.telegram.org.
	var docMsgID int
	var docFileName string
	var docMimeType string
	cli.http = &http.Client{
		Timeout: 15 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := origRT.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			var buf bytes.Buffer
			if _, rErr := buf.ReadFrom(resp.Body); rErr == nil {
				_ = resp.Body.Close()
				var parsed struct {
					OK     bool `json:"ok"`
					Result struct {
						MessageID int `json:"message_id"`
						Document  struct {
							FileName string `json:"file_name"`
							MimeType string `json:"mime_type"`
						} `json:"document"`
					} `json:"result"`
				}
				if json.Unmarshal(buf.Bytes(), &parsed) == nil && parsed.OK {
					docMsgID = parsed.Result.MessageID
					docFileName = parsed.Result.Document.FileName
					docMimeType = parsed.Result.Document.MimeType
				}
				resp.Body = ioNopCloser(bytes.NewReader(buf.Bytes()))
			}
			return resp, nil
		}),
	}
	t.Cleanup(func() { deleteMsg(docMsgID) })

	validPDF := buildValidMinimalPDF("GhostTeam Live PDF Smoke Test")
	docDec, err := cli.SendDocument(ctx, policy.TelegramRequest{
		ChatID:          chatID,
		Kind:            kind,
		Text:            "<b>GhostTeam PDF Smoke</b>",
		ParseMode:       "HTML",
		AdminPreApprove: adminPreApprove,
	}, "ghostteam-smoke.pdf", validPDF)
	if err != nil || !docDec.Allow || docMsgID <= 0 {
		t.Fatalf("live Client.SendDocument failed: dec=%+v msg=%d err=%v", docDec, docMsgID, err)
	}
	if docFileName != "ghostteam-smoke.pdf" || docMimeType != "application/pdf" {
		t.Fatalf("unexpected live document metadata: file_name=%q mime_type=%q", docFileName, docMimeType)
	}
	t.Logf("live Telegram HTML entity parse (msg=%d) + 400->stripped fallback (msg=%d) + PDF sendDocument (msg=%d) verified and cleaned up.", sendOut.Result.MessageID, fallbackMsgID, docMsgID)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ioNopCloser(r *bytes.Reader) readCloser { return readCloser{r} }

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// buildValidMinimalPDF produces a standards-compliant 1-page PDF 1.4 with a valid xref table.
func buildValidMinimalPDF(label string) []byte {
	esc := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(label)
	stream := fmt.Sprintf("BT /F1 18 Tf 72 720 Td (%s) Tj ET\n", esc)
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream), stream),
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = buf.Len()
		buf.WriteString(obj)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}
