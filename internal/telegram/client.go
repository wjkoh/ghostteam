package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	maxDownloadBytes       = 20 << 20 // 20 MiB ceiling matches Telegram Bot API download limit.
	maxUploadDocumentBytes = 50 << 20 // 50 MiB ceiling matches Telegram Bot API sendDocument limit.
)

type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type InlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message,omitempty"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

type Message struct {
	MessageID       int64           `json:"message_id"`
	From            *User           `json:"from,omitempty"`
	Chat            Chat            `json:"chat"`
	ReplyToMessage  *Message        `json:"reply_to_message,omitempty"`
	ForwardDate     int64           `json:"forward_date,omitempty"`
	Text            string          `json:"text,omitempty"`
	Caption         string          `json:"caption,omitempty"`
	Entities        []MessageEntity `json:"entities,omitempty"`
	CaptionEntities []MessageEntity `json:"caption_entities,omitempty"`
	Voice           *Voice          `json:"voice,omitempty"`
	Audio           *Audio          `json:"audio,omitempty"`
	Document        *Document       `json:"document,omitempty"`
	Photo           []PhotoSize     `json:"photo,omitempty"`
	Date            int64           `json:"date"`
}

type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url,omitempty"`
}

type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
}

type PhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size,omitempty"`
}

type Audio struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Duration int    `json:"duration,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
}

type Voice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
}

type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	FilePath     string `json:"file_path,omitempty"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data"`
}

type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

type Chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
}

type Sender interface {
	SendMessage(ctx context.Context, req policy.TelegramRequest, markup *InlineKeyboardMarkup) (policy.Decision, error)
	AnswerCallback(ctx context.Context, callbackID, text string) error
}

// DocumentSender uploads policy-gated files (e.g., release PDFs) via Telegram sendDocument.
type DocumentSender interface {
	SendDocument(ctx context.Context, req policy.TelegramRequest, filename string, data []byte) (policy.Decision, error)
}

type FileDownloader interface {
	DownloadFile(ctx context.Context, fileID string) ([]byte, string, error)
}

type ChatActionSender interface {
	SendChatAction(ctx context.Context, chatID int64, action string) error
}

// MessageEditor updates an existing bot message and its inline keyboard in place (for instant button click feedback).
type MessageEditor interface {
	EditMessageText(ctx context.Context, chatID, messageID int64, text, parseMode string, markup *InlineKeyboardMarkup) error
}

// ChatMemberChecker checks whether a specific Telegram user currently belongs to a given group chat.
type ChatMemberChecker interface {
	IsChatMember(ctx context.Context, chatID, userID int64) (bool, error)
}

type Client struct {
	baseURL string
	token   string
	http    *http.Client
	policy  *policy.Engine
	store   *store.Store
}

func NewClient(token string, pol *policy.Engine, st *store.Store) *Client {
	return &Client{
		baseURL: "https://api.telegram.org",
		token:   strings.TrimSpace(token),
		http:    &http.Client{Timeout: 35 * time.Second},
		policy:  pol,
		store:   st,
	}
}

func (c *Client) SetBaseURL(u string) {
	c.baseURL = strings.TrimRight(u, "/")
}

func (c *Client) doHTTP(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if c.token != "" && strings.Contains(err.Error(), c.token) {
			return nil, errors.New(strings.ReplaceAll(err.Error(), c.token, "[REDACTED]"))
		}
		return nil, err
	}
	return resp, nil
}

func (c *Client) SendMessage(ctx context.Context, req policy.TelegramRequest, markup *InlineKeyboardMarkup) (policy.Decision, error) {
	dec, err := c.policy.CheckTelegramSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if !dec.Allow {
		return dec, nil
	}
	if c.token == "" {
		return dec, errors.New("telegram: bot token not configured")
	}

	payload := map[string]any{
		"chat_id": req.ChatID,
		"text":    req.Text,
	}
	if req.ParseMode != "" {
		payload["parse_mode"] = req.ParseMode
		payload["disable_web_page_preview"] = true
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return dec, err
	}

	url := fmt.Sprintf("%s/bot%s/sendMessage", c.baseURL, c.token)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return dec, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return dec, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		// If Telegram rejects HTML formatting, strip tags cleanly and retry once as plain text so raw HTML never leaks.
		if resp.StatusCode == http.StatusBadRequest && req.ParseMode != "" {
			delete(payload, "parse_mode")
			if strings.EqualFold(req.ParseMode, "HTML") {
				payload["text"] = stripTelegramHTML(req.Text)
			}
			if plainBody, mErr := json.Marshal(payload); mErr == nil {
				if retryReq, rErr := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(plainBody)); rErr == nil {
					retryReq.Header.Set("Content-Type", "application/json")
					if retryResp, dErr := c.doHTTP(retryReq); dErr == nil {
						defer func() { _ = retryResp.Body.Close() }()
						if retryResp.StatusCode >= 200 && retryResp.StatusCode < 300 {
							body = plainBody
							goto recordSent
						}
					}
				}
			}
		}
		return dec, fmt.Errorf("telegram sendMessage status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

recordSent:
	if req.Kind == policy.KindProactiveQuestion && dec.DayKey != "" {
		_ = c.store.RecordOutbound(ctx, req.ChatID, "telegram", string(req.Kind), dec.DayKey)
	}
	_, _ = c.store.RecordEvent(ctx, store.Event{
		Channel:     "telegram",
		Direction:   "outbound",
		ChatID:      req.ChatID,
		UserID:      req.ChatID,
		PayloadJSON: string(body),
	})
	return dec, nil
}

// SendDocument uploads a file (such as a release PDF) through Telegram's sendDocument endpoint.
// Every upload passes through policy.Engine before any network call so silent-group locks,
// never_dm blocks, approval gates, snoozes, and /pause invariants can never be bypassed.
func (c *Client) SendDocument(ctx context.Context, req policy.TelegramRequest, filename string, data []byte) (policy.Decision, error) {
	dec, err := c.policy.CheckTelegramSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if !dec.Allow {
		return dec, nil
	}
	if c.token == "" {
		return dec, errors.New("telegram: bot token not configured")
	}
	cleanName := filepath.Base(strings.TrimSpace(filename))
	if cleanName == "" || cleanName == "." || cleanName == string(filepath.Separator) {
		return dec, errors.New("telegram: document filename is required")
	}
	if len(data) == 0 {
		return dec, errors.New("telegram: document payload is empty")
	}
	if len(data) > maxUploadDocumentBytes {
		return dec, fmt.Errorf("telegram: document exceeds 50 MiB Bot API limit (%d bytes)", len(data))
	}

	postDoc := func(caption, parseMode string) (int, []byte, error) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if err := mw.WriteField("chat_id", strconv.FormatInt(req.ChatID, 10)); err != nil {
			return 0, nil, err
		}
		if caption != "" {
			if err := mw.WriteField("caption", caption); err != nil {
				return 0, nil, err
			}
			if parseMode != "" {
				if err := mw.WriteField("parse_mode", parseMode); err != nil {
					return 0, nil, err
				}
			}
		}
		part, err := mw.CreateFormFile("document", cleanName)
		if err != nil {
			return 0, nil, err
		}
		if _, err := part.Write(data); err != nil {
			return 0, nil, err
		}
		if err := mw.Close(); err != nil {
			return 0, nil, err
		}

		endpoint := fmt.Sprintf("%s/bot%s/sendDocument", c.baseURL, c.token)
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
		if err != nil {
			return 0, nil, err
		}
		httpReq.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := c.doHTTP(httpReq)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return resp.StatusCode, raw, nil
	}

	caption := req.Text
	parseMode := req.ParseMode
	status, raw, err := postDoc(caption, parseMode)
	if err != nil {
		return dec, err
	}
	if status < 200 || status >= 300 {
		if status == http.StatusBadRequest && parseMode != "" {
			if strings.EqualFold(parseMode, "HTML") {
				caption = stripTelegramHTML(caption)
			}
			parseMode = ""
			retryStatus, retryRaw, rErr := postDoc(caption, "")
			if rErr == nil && retryStatus >= 200 && retryStatus < 300 {
				goto recordDocSent
			}
			if rErr != nil {
				return dec, rErr
			}
			return dec, fmt.Errorf("telegram sendDocument retry status %d: %s", retryStatus, strings.TrimSpace(string(retryRaw)))
		}
		return dec, fmt.Errorf("telegram sendDocument status %d: %s", status, strings.TrimSpace(string(raw)))
	}

recordDocSent:
	if req.Kind == policy.KindProactiveQuestion && dec.DayKey != "" {
		_ = c.store.RecordOutbound(ctx, req.ChatID, "telegram", string(req.Kind), dec.DayKey)
	}
	auditPayload, _ := json.Marshal(map[string]any{
		"chat_id":    req.ChatID,
		"filename":   cleanName,
		"bytes":      len(data),
		"caption":    caption,
		"parse_mode": parseMode,
	})
	_, _ = c.store.RecordEvent(ctx, store.Event{
		Channel:     "telegram",
		Direction:   "outbound",
		ChatID:      req.ChatID,
		UserID:      req.ChatID,
		PayloadJSON: string(auditPayload),
	})
	return dec, nil
}

var (
	reAnchorTag = regexp.MustCompile(`(?is)<a\s+[^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reAnyTag    = regexp.MustCompile(`(?s)<[^>]*>?`)
)

// stripTelegramHTML converts Telegram HTML into readable plain text for HTTP 400 fallback retries.
func stripTelegramHTML(s string) string {
	out := reAnchorTag.ReplaceAllStringFunc(s, func(match string) string {
		m := reAnchorTag.FindStringSubmatch(match)
		if len(m) != 3 {
			return match
		}
		href := strings.TrimSpace(html.UnescapeString(m[1]))
		label := strings.TrimSpace(html.UnescapeString(reAnyTag.ReplaceAllString(m[2], "")))
		if label == "" || label == href {
			return href
		}
		return label + ": " + href
	})
	out = reAnyTag.ReplaceAllString(out, "")
	return strings.TrimSpace(html.UnescapeString(out))
}

func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string) error {
	if c.token == "" || callbackID == "" {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/bot%s/answerCallbackQuery", c.baseURL, c.token)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return nil
}

// EditMessageText updates a previously sent bot message and its inline keyboard in place
// (passing an empty InlineKeyboardMarkup clears buttons once answered). Fail-closed via policy.Engine.
func (c *Client) EditMessageText(ctx context.Context, chatID, messageID int64, text, parseMode string, markup *InlineKeyboardMarkup) error {
	if c.token == "" || chatID == 0 || messageID <= 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	kind := policy.KindDirectReply
	adminPreApprove := false
	if chatID < 0 {
		kind = policy.KindGroupRecap
		adminPreApprove = true
	}
	dec, err := c.policy.CheckTelegramSend(ctx, policy.TelegramRequest{
		ChatID:          chatID,
		Kind:            kind,
		Text:            text,
		AdminPreApprove: adminPreApprove,
	})
	if err != nil {
		return err
	}
	if !dec.Allow {
		return nil
	}
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
		payload["disable_web_page_preview"] = true
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/editMessageText", c.baseURL, c.token)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("telegram editMessageText status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// SendChatAction emits a Telegram chat action (e.g. "typing") strictly through policy.Engine
// so silent groups, never_dm users, unknown users, and /pause remain fail-closed.
func (c *Client) SendChatAction(ctx context.Context, chatID int64, action string) error {
	dec, err := c.policy.CheckTelegramSend(ctx, policy.TelegramRequest{
		ChatID: chatID,
		Kind:   policy.KindDirectReply,
		Text:   action,
	})
	if err != nil {
		return err
	}
	if !dec.Allow || c.token == "" {
		return nil
	}
	action = strings.TrimSpace(action)
	if action == "" {
		action = "typing"
	}
	body, err := json.Marshal(map[string]any{
		"chat_id": chatID,
		"action":  action,
	})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendChatAction", c.baseURL, c.token)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	return nil
}

func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	if c.token == "" {
		return nil, errors.New("telegram: bot token not configured")
	}
	url := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=%d", c.baseURL, c.token, offset, timeoutSec)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var envelope struct {
		OK     bool     `json:"ok"`
		Result []Update `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, err
	}
	if !envelope.OK {
		return nil, errors.New("telegram getUpdates returned ok=false")
	}
	return envelope.Result, nil
}

func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	if c.token == "" {
		return File{}, errors.New("telegram: bot token not configured")
	}
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return File{}, errors.New("telegram: file_id is required")
	}
	endpoint := fmt.Sprintf("%s/bot%s/getFile?file_id=%s", c.baseURL, c.token, url.QueryEscape(fileID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return File{}, err
	}
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return File{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return File{}, fmt.Errorf("telegram getFile status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var envelope struct {
		OK          bool   `json:"ok"`
		Description string `json:"description,omitempty"`
		Result      File   `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&envelope); err != nil {
		return File{}, err
	}
	if !envelope.OK {
		return File{}, fmt.Errorf("telegram getFile ok=false: %s", strings.TrimSpace(envelope.Description))
	}
	fp := strings.TrimSpace(envelope.Result.FilePath)
	if fp == "" {
		return File{}, errors.New("telegram getFile returned empty file_path")
	}
	if strings.HasPrefix(fp, "/") || strings.Contains(fp, "..") || strings.Contains(fp, "://") {
		return File{}, fmt.Errorf("telegram getFile rejected unsafe file_path %q", fp)
	}
	envelope.Result.FilePath = fp
	return envelope.Result, nil
}

func (c *Client) DownloadFile(ctx context.Context, fileID string) ([]byte, string, error) {
	f, err := c.GetFile(ctx, fileID)
	if err != nil {
		return nil, "", err
	}
	if f.FileSize > maxDownloadBytes {
		return nil, "", fmt.Errorf("telegram file %q exceeds %d-byte ceiling (%d bytes)", f.FileID, maxDownloadBytes, f.FileSize)
	}

	segments := strings.Split(f.FilePath, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	downloadURL := fmt.Sprintf("%s/file/bot%s/%s", c.baseURL, c.token, strings.Join(segments, "/"))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.doHTTP(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, "", fmt.Errorf("telegram file download status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxDownloadBytes {
		return nil, "", fmt.Errorf("telegram file %q exceeded %d-byte download ceiling", f.FileID, maxDownloadBytes)
	}
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if idx := strings.IndexByte(contentType, ';'); idx >= 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = inferTelegramMimeType(f.FilePath, data)
	}
	return data, contentType, nil
}

func inferTelegramMimeType(filePath string, data []byte) string {
	switch strings.ToLower(path.Ext(strings.TrimSpace(filePath))) {
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".txt":
		return "text/plain"
	case ".md", ".markdown":
		return "text/markdown"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}
	if strings.Contains(strings.ToLower(filePath), "voice/") {
		return "audio/ogg"
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if idx := strings.IndexByte(detected, ';'); idx >= 0 {
			detected = strings.TrimSpace(detected[:idx])
		}
		if detected != "" && detected != "application/octet-stream" {
			return detected
		}
	}
	return "audio/ogg"
}

// IsChatMember queries Telegram getChatMember to verify whether userID is an active member of chatID.
func (c *Client) IsChatMember(ctx context.Context, chatID, userID int64) (bool, error) {
	if c.token == "" {
		return false, errors.New("telegram: bot token not configured")
	}
	endpoint := fmt.Sprintf("%s/bot%s/getChatMember?chat_id=%d&user_id=%d",
		c.baseURL, c.token, chatID, userID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.doHTTP(req)
	if err != nil {
		return false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusBadRequest {
		return false, nil
	}
	if resp.StatusCode >= 300 {
		return false, fmt.Errorf("telegram getChatMember status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		OK     bool `json:"ok"`
		Result struct {
			Status string `json:"status"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false, err
	}
	if !parsed.OK {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Result.Status)) {
	case "creator", "administrator", "member", "restricted":
		return true, nil
	default:
		return false, nil
	}
}
