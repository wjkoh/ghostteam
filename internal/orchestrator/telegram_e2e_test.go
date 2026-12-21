package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type recordedTGCall struct {
	ChatID    int64
	Text      string
	ParseMode string
	Status    int
}

type strictTelegramMock struct {
	mu    sync.Mutex
	calls []recordedTGCall
}

var (
	reTGHTMLTagName  = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)
	reTGHrefAttr     = regexp.MustCompile(`^a\s+href="[^"]+"$`)
	allowedTGHTMLSet = map[string]bool{
		"b": true, "strong": true, "i": true, "em": true,
		"u": true, "ins": true, "s": true, "strike": true, "del": true,
		"a": true, "code": true, "pre": true, "blockquote": true,
		"tg-spoiler": true, "tg-emoji": true,
	}
)

// validateStrictTelegramHTML mimics Telegram Bot API's HTML entity parser closely:
// rejects unclosed tags, mismatched closing tags, unsupported HTML tags, broken <a>
// attributes, raw unescaped '<', and >4096 UTF-16 code units.
func validateStrictTelegramHTML(s string) error {
	if len(utf16.Encode([]rune(s))) > 4096 {
		return fmt.Errorf("Bad Request: message is too long")
	}
	var stack []string
	for i := 0; i < len(s); {
		if s[i] == '<' {
			end := strings.IndexByte(s[i:], '>')
			if end < 0 {
				return fmt.Errorf("Bad Request: can't parse entities: unclosed '<' at byte offset %d", i)
			}
			inner := strings.TrimSpace(s[i+1 : i+end])
			if inner == "" {
				return fmt.Errorf("Bad Request: can't parse entities: empty tag at byte offset %d", i)
			}
			if strings.HasPrefix(inner, "/") {
				closeTag := strings.ToLower(strings.TrimSpace(inner[1:]))
				if len(stack) == 0 || stack[len(stack)-1] != closeTag {
					return fmt.Errorf("Bad Request: can't parse entities: unexpected end tag </%s>", closeTag)
				}
				stack = stack[:len(stack)-1]
				i += end + 1
				continue
			}
			fields := strings.Fields(inner)
			tag := strings.ToLower(fields[0])
			if !reTGHTMLTagName.MatchString(tag) || !allowedTGHTMLSet[tag] {
				return fmt.Errorf("Bad Request: can't parse entities: unsupported start tag %q", tag)
			}
			if tag == "a" && !reTGHrefAttr.MatchString(inner) {
				return fmt.Errorf("Bad Request: can't parse entities: malformed anchor tag <%s>", inner)
			}
			stack = append(stack, tag)
			i += end + 1
			continue
		}
		if s[i] == '>' {
			return fmt.Errorf("Bad Request: can't parse entities: unexpected '>' at byte offset %d", i)
		}
		i++
	}
	if len(stack) > 0 {
		return fmt.Errorf("Bad Request: can't parse entities: Unclosed start tag '%s'", stack[len(stack)-1])
	}
	return nil
}

func (m *strictTelegramMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var req struct {
				ChatID    int64  `json:"chat_id"`
				Text      string `json:"text"`
				ParseMode string `json:"parse_mode"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, `{"ok":false,"description":"bad json"}`, http.StatusBadRequest)
				return
			}
			status := http.StatusOK
			if strings.EqualFold(req.ParseMode, "HTML") {
				if err := validateStrictTelegramHTML(req.Text); err != nil {
					status = http.StatusBadRequest
					m.mu.Lock()
					m.calls = append(m.calls, recordedTGCall{
						ChatID: req.ChatID, Text: req.Text, ParseMode: req.ParseMode, Status: status,
					})
					m.mu.Unlock()
					http.Error(w, fmt.Sprintf(`{"ok":false,"description":%q}`, err.Error()), http.StatusBadRequest)
					return
				}
			}
			m.mu.Lock()
			m.calls = append(m.calls, recordedTGCall{
				ChatID: req.ChatID, Text: req.Text, ParseMode: req.ParseMode, Status: status,
			})
			msgID := len(m.calls)
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)
		case strings.HasSuffix(r.URL.Path, "/sendDocument"):
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, `{"ok":false,"description":"bad multipart"}`, http.StatusBadRequest)
				return
			}
			_, hdr, err := r.FormFile("document")
			if err != nil {
				http.Error(w, `{"ok":false,"description":"missing document"}`, http.StatusBadRequest)
				return
			}
			var chatID int64
			_, _ = fmt.Sscanf(r.FormValue("chat_id"), "%d", &chatID)
			m.mu.Lock()
			m.calls = append(m.calls, recordedTGCall{
				ChatID: chatID, Text: "doc:" + hdr.Filename, ParseMode: r.FormValue("parse_mode"), Status: http.StatusOK,
			})
			msgID := len(m.calls)
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func (m *strictTelegramMock) snapshot() []recordedTGCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedTGCall, len(m.calls))
	copy(out, m.calls)
	return out
}

type stubAgentLoop struct {
	reply string
}

func (s *stubAgentLoop) RunAgentLoop(_ context.Context, _ AgentLoopRequest) (AgentLoopResult, error) {
	return AgentLoopResult{Text: s.reply}, nil
}

// TestTelegramBotEndToEndRealClientStrictHTML exercises the complete Telegram bot
// interaction pipeline (HandleTelegramUpdate -> Orchestrator -> Policy -> real telegram.Client
// -> strict Telegram Bot API HTML validator) across deep links, long bilingual HTML
// truncation, malformed HTML fallback stripping, /board HTML, and silent-group blocking.
func TestTelegramBotEndToEndRealClientStrictHTML(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.MaxDirectReplyChars = 1200
	wl.ProductIntakeRepos = []string{"acme/app"}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -999004, Name: "Acme Release Room", Mode: config.ModeApprovalGatedPost},
	}
	wl.ReleaseWatches = []config.ReleaseWatchConfig{
		{Name: "Acme App", Repo: "acme/app", PreviewURL: "https://dev.acme.example"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "tg_e2e.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mock := &strictTelegramMock{}
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)

	pol := policy.New(wl, st)
	realTG := telegram.NewClient("test-token", pol, st)
	realTG.SetBaseURL(srv.URL)

	// Build a realistic >1200-rune Korean+English HTML answer with two trailing <a> links
	// that previously triggered mid-<a> truncation and leaked raw <b> tags in Telegram.
	longBilingualHTML := "<b>싱가포르 SFO 온보딩 반영 내용 및 법률 검토 항목</b>\n\n" +
		"<b>1. 온보딩에 반영된 핵심 내용</b>\n" +
		"• <b>SFA s305 기반 9단계 10주 온보딩:</b> D-70 실사부터 투자설명서 작성, D-14 판매사 통지 및 투자자 온보딩과 월렛 설정, D-5 MAS 온라인 통지, D-day 청약, D+1 수탁 및 세제 보고까지 설계했습니다.\n" +
		"• <b>싱가포르 엔티티 역할 분담:</b> 파인트리증권이 투자자 적격성 검증, 온보딩 AML, 실사 및 청약을 맡고, 현지 운용사가 자문과 VCC 펀드 운용을 담당합니다. 미국 법인은 상품 소싱과 소프트웨어를 공급합니다.\n" +
		"• <b>13O 및 13U 세제 적격 구조:</b> 승인된 펀드가 실제 수익증권 명의자로 직접 청약하며, 토큰화 상품은 펀드 명의 외부 수탁 계좌에 기록합니다.\n\n" +
		"<b>2. 아직 법률 및 규제 검토 중인 항목</b>\n" +
		"• <code>T1-001</code> <b>PB 단순 송금 허용 여부:</b> 싱가포르 SFO가 외부 미국 사모 딜에 투자할 때 지정 PB가 상품 등록 없이 단순 송금을 허용하는지 현지 로펌과 확인 중입니다.\n" +
		"• <code>T1-002</code> <b>EY Call 2 및 MAS 전환 회신:</b> 싱가포르 13O와 13U 구조화 및 2027년 6월 MAS SFO 면제 전환 관련 확정 회신을 기다리고 있습니다.\n" +
		"• <code>T1-003</code> <b>MAS 비자문 보호 문구:</b> 비자문 보호 문구와 Compare vs. My Holdings 카테고리 전용 폴백의 추가 수정 여부를 검토 중입니다.\n" +
		"• <b>미국 Reg D 506b 및 3c1 한도:</b> 비적격구매자 100명 한도를 플랫폼 단위로 적용할지 비히클 단위로 추적할지 미국 법률 자문과 확인할 예정입니다.\n\n" +
		`<a href="https://book.example.com/chapters/briefing-2026-12-14-us-sg-licensing-and-13o-13u-rails">Briefing: Dec 14 Licensing &amp; 13O/13U</a>` + "\n" +
		`<a href="https://book.example.com/chapters/04-zero-custody-and-rails">Chapter 4: Zero-Custody &amp; Licensing Rails</a>`
	// Force truncation squarely inside the second <a> link to reproduce the real mid-tag cut bug.
	wl.MaxDirectReplyChars = utf8.RuneCountInString(longBilingualHTML) - 20

	loop := &stubAgentLoop{reply: longBilingualHTML}
	gh := &fakeGitHubIssueClient{issues: make(map[int]builder.IssueSnapshot)}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  realTG,
		AgentLoop: loop,
		PRGitHub:  gh,
	})

	admin := wl.AdminUsers()[0]

	// 1. /start feedback_app uses live Telegram display name (never corporate Honorific) and passes strict API.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 1,
		Message: &telegram.Message{
			MessageID: 101,
			Chat:      telegram.Chat{ID: admin.TelegramID, Type: "private"},
			From:      &telegram.User{ID: admin.TelegramID, FirstName: "Alice", LastName: "Smith", Username: "alice_admin"},
			Text:      "/start feedback_app",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate /start: %v", err)
	}
	calls := mock.snapshot()
	if len(calls) != 1 || calls[0].Status != http.StatusOK {
		t.Fatalf("expected 1 clean 200 call for /start, got %+v", calls)
	}
	if !strings.Contains(calls[0].Text, "Hi Alice Smith!") || !strings.Contains(calls[0].Text, "https://dev.acme.example") {
		t.Fatalf("unexpected /start greeting: %q", calls[0].Text)
	}

	// 2. Long >1200-char bilingual HTML DM must truncate cleanly and succeed HTTP 200 on Attempt 1 (ZERO 400 fallback!).
	before := len(mock.snapshot())
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 2,
		Message: &telegram.Message{
			MessageID: 102,
			Chat:      telegram.Chat{ID: admin.TelegramID, Type: "private"},
			From:      &telegram.User{ID: admin.TelegramID, FirstName: "Alice", LastName: "Smith"},
			Text:      "이번 싱가포르 SFO 온보딩에 들어간 내용과 아직 법률 검토 중인 항목을 알려 줘.",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate long bilingual DM: %v", err)
	}
	dmCalls := mock.snapshot()[before:]
	if len(dmCalls) != 1 || dmCalls[0].Status != http.StatusOK || dmCalls[0].ParseMode != "HTML" {
		t.Fatalf("expected 1 clean HTML 200 send (zero 400 fallback retries), got %+v", dmCalls)
	}
	if strings.Contains(dmCalls[0].Text, "04-zero-custody") {
		t.Fatalf("expected truncated trailing <a> link to be dropped cleanly, got %q", dmCalls[0].Text)
	}

	// 3. Defense in depth: if LLM emits genuinely broken HTML under the char limit,
	// strict Telegram rejects with 400 and real telegram.Client strips tags before plain-text retry.
	loop.reply = `<b>Broken bold &amp; <a href="https://book.example.com/ch4">Chapter 4</a> without close`
	before = len(mock.snapshot())
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 3,
		Message: &telegram.Message{
			MessageID: 103,
			Chat:      telegram.Chat{ID: admin.TelegramID, Type: "private"},
			From:      &telegram.User{ID: admin.TelegramID, FirstName: "Alice"},
			Text:      "trigger malformed html",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate malformed HTML fallback: %v", err)
	}
	fbCalls := mock.snapshot()[before:]
	if len(fbCalls) != 2 || fbCalls[0].Status != http.StatusBadRequest || fbCalls[1].Status != http.StatusOK || fbCalls[1].ParseMode != "" {
		t.Fatalf("expected 400 -> stripped plain-text 200 fallback, got %+v", fbCalls)
	}
	if strings.Contains(fbCalls[1].Text, "<b>") || strings.Contains(fbCalls[1].Text, "<a ") || !strings.Contains(fbCalls[1].Text, "Chapter 4: https://book.example.com/ch4") {
		t.Fatalf("fallback leaked raw HTML or lost link URL: %q", fbCalls[1].Text)
	}

	// 4. /board HTML output passes strict Telegram HTML validation on first try.
	before = len(mock.snapshot())
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 4,
		Message: &telegram.Message{
			MessageID: 104,
			Chat:      telegram.Chat{ID: admin.TelegramID, Type: "private"},
			From:      &telegram.User{ID: admin.TelegramID, FirstName: "Alice"},
			Text:      "/board",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate /board: %v", err)
	}
	boardCalls := mock.snapshot()[before:]
	if len(boardCalls) != 1 || boardCalls[0].Status != http.StatusOK || boardCalls[0].ParseMode != "HTML" {
		t.Fatalf("expected /board to pass strict Telegram HTML validation on Attempt 1, got %+v", boardCalls)
	}

	// 5. Fail-closed silent group invariant: zero HTTP traffic ever reaches Telegram API.
	before = len(mock.snapshot())
	if _, err := realTG.SendMessage(ctx, policy.TelegramRequest{
		ChatID: wl.SilentGroupChats[0].ChatID,
		Kind:   policy.KindGroupRecap,
		Text:   "must never leave process",
	}, nil); err == nil {
		t.Fatal("expected silent group write error")
	}
	if len(mock.snapshot()) != before {
		t.Fatalf("silent group write sent unexpected HTTP request to Telegram API")
	}

	// 6. Approved group_post with PDF AttachmentPaths delivers HTML announcement + PDF via sendDocument.
	pdfPath := filepath.Join(t.TempDir(), "release-slides.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n%%EOF\n"), 0o600); err != nil {
		t.Fatalf("write sample pdf: %v", err)
	}
	metaJSON, _ := json.Marshal(GroupPostMeta{
		GroupName:       "Acme Release Room",
		SourceKind:      "release_announcement",
		AttachmentPaths: []string{pdfPath},
	})
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: -999004,
		Body:         "<b>Release v0.1.2 Live</b>\nAttached slide deck.",
		MetadataJSON: string(metaJSON),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	before = len(mock.snapshot())
	if _, err := orch.ReviewApproval(ctx, aprID, "approve", "", "", admin.TelegramID); err != nil {
		t.Fatalf("ReviewApproval group_post with PDF: %v", err)
	}
	postCalls := mock.snapshot()[before:]
	if len(postCalls) != 2 || postCalls[0].Status != http.StatusOK || postCalls[1].Text != "doc:release-slides.pdf" {
		t.Fatalf("expected HTML announcement + PDF sendDocument on approval, got %+v", postCalls)
	}

	// 7. notifyAdminsHTML with >limit HTML + trailing link truncates cleanly with zero 400 retries.
	before = len(mock.snapshot())
	orch.notifyAdminsHTML(ctx, longBilingualHTML)
	notifyCalls := mock.snapshot()[before:]
	if len(notifyCalls) != 1 || notifyCalls[0].Status != http.StatusOK || notifyCalls[0].ParseMode != "HTML" {
		t.Fatalf("expected notifyAdminsHTML to pass strict HTML validation on Attempt 1, got %+v", notifyCalls)
	}

	// 8. /goals HTML output passes strict Telegram HTML validation on Attempt 1.
	before = len(mock.snapshot())
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 5,
		Message: &telegram.Message{
			MessageID: 105,
			Chat:      telegram.Chat{ID: admin.TelegramID, Type: "private"},
			From:      &telegram.User{ID: admin.TelegramID, FirstName: "Alice"},
			Text:      "/goals",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate /goals: %v", err)
	}
	goalCalls := mock.snapshot()[before:]
	if len(goalCalls) != 1 || goalCalls[0].Status != http.StatusOK || goalCalls[0].ParseMode != "HTML" {
		t.Fatalf("expected /goals to pass strict HTML validation on Attempt 1, got %+v", goalCalls)
	}
}
