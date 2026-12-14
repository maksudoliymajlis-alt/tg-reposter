package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// APIError represents an error returned by the Telegram Bot API.
type APIError struct {
	Method      string
	ErrorCode   int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("telegram %s (%d): %s (retry_after=%ds)", e.Method, e.ErrorCode, e.Description, e.RetryAfter)
	}
	return fmt.Sprintf("telegram %s (%d): %s", e.Method, e.ErrorCode, e.Description)
}

// IsPermanentChatError reports whether the error indicates the bot cannot access or post to the target chat.
func (e *APIError) IsPermanentChatError() bool {
	if e == nil {
		return false
	}
	desc := strings.ToLower(e.Description)
	if e.ErrorCode == 403 {
		return true
	}
	if e.ErrorCode == 400 && (strings.Contains(desc, "chat not found") ||
		strings.Contains(desc, "not enough rights") ||
		strings.Contains(desc, "need administrator rights") ||
		strings.Contains(desc, "chat_write_forbidden") ||
		strings.Contains(desc, "have no rights to send")) {
		return true
	}
	return false
}

// Client is a lightweight pure-stdlib Telegram Bot API client.
type Client struct {
	token      string
	baseURL    string
	fileURL    string
	httpClient *http.Client
}

// NewClient constructs a Client with an IPv4-preferring transport for embedded Linux compatibility.
func NewClient(token string) *Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &Client{
		token:   token,
		baseURL: "https://api.telegram.org/bot" + token + "/",
		fileURL: "https://api.telegram.org/file/bot" + token + "/",
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   45 * time.Second,
		},
	}
}

// NewTestClient constructs a Client pointing at a custom Bot API base URL (intended for tests).
func NewTestClient(token, baseURL string) *Client {
	c := NewClient(token)
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	c.baseURL = baseURL + "bot" + token + "/"
	c.fileURL = baseURL + "file/bot" + token + "/"
	return c
}

// ProbeTLS verifies TLS connectivity to api.telegram.org without requiring a valid bot token.
func ProbeTLS(ctx context.Context) error {
	c := NewClient("0:probe")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

func (c *Client) call(ctx context.Context, method string, payload any, out any) error {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", method, err)
		}
	} else {
		bodyBytes = []byte("{}")
	}

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+method, bytes.NewReader(bodyBytes))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("telegram %s: %s", method, c.redactToken(err.Error()))
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read %s response: %w", method, readErr)
		}

		var apiResp APIResponse
		if err := json.Unmarshal(raw, &apiResp); err != nil {
			return fmt.Errorf("decode %s (%d): %w", method, resp.StatusCode, err)
		}
		if apiResp.OK {
			if out != nil && len(apiResp.Result) > 0 {
				if err := json.Unmarshal(apiResp.Result, out); err != nil {
					return fmt.Errorf("decode %s result: %w", method, err)
				}
			}
			return nil
		}

		apiErr := &APIError{
			Method:      method,
			ErrorCode:   apiResp.ErrorCode,
			Description: apiResp.Description,
		}
		if apiResp.Parameters != nil {
			apiErr.RetryAfter = apiResp.Parameters.RetryAfter
		}
		if apiErr.ErrorCode == 429 && apiErr.RetryAfter > 0 && apiErr.RetryAfter <= 30 && attempt < 2 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(apiErr.RetryAfter+1) * time.Second):
				continue
			}
		}
		return apiErr
	}
	return errors.New("telegram call exhausted retries")
}

// GetMe returns basic information about the bot.
func (c *Client) GetMe(ctx context.Context) (*User, error) {
	var u User
	if err := c.call(ctx, "getMe", nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// GetUpdates fetches updates via long polling.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message", "channel_post", "edited_channel_post", "callback_query", "my_chat_member"},
	}
	var updates []Update
	if err := c.call(ctx, "getUpdates", payload, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

// GetChat resolves a channel/chat by numeric ID or @username.
func (c *Client) GetChat(ctx context.Context, chatID any) (*Chat, error) {
	var ch Chat
	if err := c.call(ctx, "getChat", map[string]any{"chat_id": chatID}, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// GetChatMember checks a user's/bot's membership and rights in a chat.
func (c *Client) GetChatMember(ctx context.Context, chatID any, userID int64) (*ChatMember, error) {
	var m ChatMember
	if err := c.call(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": userID}, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// SendMessageParams holds parameters for sendMessage.
type SendMessageParams struct {
	ChatID             int64                 `json:"chat_id"`
	Text               string                `json:"text"`
	ParseMode          string                `json:"parse_mode,omitempty"`
	Entities           []MessageEntity       `json:"entities,omitempty"`
	LinkPreviewOptions *LinkPreviewOptions   `json:"link_preview_options,omitempty"`
	ReplyMarkup        *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

// SendMessage sends a text message.
func (c *Client) SendMessage(ctx context.Context, p SendMessageParams) (*Message, error) {
	var msg Message
	if err := c.call(ctx, "sendMessage", p, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// EditMessageTextParams holds parameters for editMessageText.
type EditMessageTextParams struct {
	ChatID             int64                 `json:"chat_id"`
	MessageID          int64                 `json:"message_id"`
	Text               string                `json:"text"`
	ParseMode          string                `json:"parse_mode,omitempty"`
	Entities           []MessageEntity       `json:"entities,omitempty"`
	LinkPreviewOptions *LinkPreviewOptions   `json:"link_preview_options,omitempty"`
	ReplyMarkup        *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

// EditMessageText edits a sent text message.
func (c *Client) EditMessageText(ctx context.Context, p EditMessageTextParams) (*Message, error) {
	var msg Message
	if err := c.call(ctx, "editMessageText", p, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// EditMessageCaptionParams holds parameters for editMessageCaption.
type EditMessageCaptionParams struct {
	ChatID          int64                 `json:"chat_id"`
	MessageID       int64                 `json:"message_id"`
	Caption         string                `json:"caption"`
	CaptionEntities []MessageEntity       `json:"caption_entities,omitempty"`
	ReplyMarkup     *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

// EditMessageCaption edits a media message caption.
func (c *Client) EditMessageCaption(ctx context.Context, p EditMessageCaptionParams) (*Message, error) {
	var msg Message
	if err := c.call(ctx, "editMessageCaption", p, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// EditMessageReplyMarkup updates only the inline keyboard of a message.
func (c *Client) EditMessageReplyMarkup(ctx context.Context, chatID, messageID int64, markup *InlineKeyboardMarkup) error {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	return c.call(ctx, "editMessageReplyMarkup", payload, nil)
}

// CopyMessageParams holds parameters for copyMessage.
type CopyMessageParams struct {
	ChatID          int64                 `json:"chat_id"`
	FromChatID      int64                 `json:"from_chat_id"`
	MessageID       int64                 `json:"message_id"`
	OverrideCaption bool                  `json:"-"`
	Caption         string                `json:"-"`
	CaptionEntities []MessageEntity       `json:"-"`
	ReplyMarkup     *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

// CopyMessage copies any single message without the "Forwarded from" header.
func (c *Client) CopyMessage(ctx context.Context, p CopyMessageParams) (int64, error) {
	payload := map[string]any{
		"chat_id":      p.ChatID,
		"from_chat_id": p.FromChatID,
		"message_id":   p.MessageID,
	}
	if p.OverrideCaption {
		payload["caption"] = p.Caption
		if len(p.CaptionEntities) > 0 {
			payload["caption_entities"] = p.CaptionEntities
		}
	}
	if p.ReplyMarkup != nil {
		payload["reply_markup"] = p.ReplyMarkup
	}
	var res MessageIDResponse
	if err := c.call(ctx, "copyMessage", payload, &res); err != nil {
		return 0, err
	}
	return res.MessageID, nil
}

// SendMediaGroup sends an album of 2..10 media items by existing file_id.
func (c *Client) SendMediaGroup(ctx context.Context, chatID int64, media []InputMedia) ([]Message, error) {
	payload := map[string]any{
		"chat_id": chatID,
		"media":   media,
	}
	var msgs []Message
	if err := c.call(ctx, "sendMediaGroup", payload, &msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// DeleteMessage deletes a message in a chat.
func (c *Client) DeleteMessage(ctx context.Context, chatID, messageID int64) error {
	return c.call(ctx, "deleteMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}, nil)
}

// AnswerCallbackQuery answers a callback query to clear the loading indicator.
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string, showAlert bool) error {
	return c.call(ctx, "answerCallbackQuery", map[string]any{
		"callback_query_id": id,
		"text":              text,
		"show_alert":        showAlert,
	}, nil)
}

// DownloadFileBytes downloads a Telegram file directly into RAM (bounded by maxBytes).
func (c *Client) DownloadFileBytes(ctx context.Context, fileID string, maxBytes int64) ([]byte, string, error) {
	var f File
	if err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, "", err
	}
	if f.FilePath == "" {
		return nil, "", errors.New("telegram getFile returned empty file_path")
	}
	if maxBytes > 0 && f.FileSize > maxBytes {
		return nil, "", fmt.Errorf("file too large: %d > %d", f.FileSize, maxBytes)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileURL+f.FilePath, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", errors.New(c.redactToken(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download file http %d", resp.StatusCode)
	}
	limit := maxBytes
	if limit <= 0 {
		limit = 2 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("downloaded file exceeded %d bytes", limit)
	}
	mime := mimeFromPath(f.FilePath)
	return data, mime, nil
}

func (c *Client) redactToken(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, "<redacted>")
}

func mimeFromPath(p string) string {
	lower := strings.ToLower(p)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}
