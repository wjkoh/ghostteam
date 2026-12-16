package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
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
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from,omitempty"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text,omitempty"`
	Caption   string `json:"caption,omitempty"`
	Voice     *Voice `json:"voice,omitempty"`
	Date      int64  `json:"date"`
}

type Voice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data"`
}

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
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
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return dec, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return dec, fmt.Errorf("telegram sendMessage status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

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
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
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
	resp, err := c.http.Do(httpReq)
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
