package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	officialBotAPIBaseURL = "https://api.telegram.org/bot"
	copyBufSize           = 64 * 1024
	maxAPIResponseLen     = 10 * 1024 * 1024
)

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, copyBufSize)
		return &buf
	},
}

// ParseMode specifies Telegram text/caption formatting mode.
type ParseMode string

const (
	ParseModeNone ParseMode = ""
	ParseModeHTML ParseMode = "HTML"
)

// ChatAction identifies a Telegram sendChatAction status indicator.
type ChatAction string

const (
	ChatActionUploadPhoto    ChatAction = "upload_photo"
	ChatActionUploadVideo    ChatAction = "upload_video"
	ChatActionUploadDocument ChatAction = "upload_document"
)

type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

type Chat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title,omitempty"`
	Username string `json:"username,omitempty"`
}

type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url,omitempty"`
}

type Message struct {
	MessageID       int64           `json:"message_id"`
	From            *User           `json:"from,omitempty"`
	Chat            *Chat           `json:"chat,omitempty"`
	Date            int64           `json:"date,omitempty"`
	Text            string          `json:"text,omitempty"`
	Caption         string          `json:"caption,omitempty"`
	Entities        []MessageEntity `json:"entities,omitempty"`
	CaptionEntities []MessageEntity `json:"caption_entities,omitempty"`
	ReplyToMessage  *Message        `json:"reply_to_message,omitempty"`
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message,omitempty"`
}

type InlineKeyboardButton struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type LinkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled,omitempty"`
}

type APIError struct {
	Method      string
	ErrorCode   int
	Description string
}

func (e *APIError) Error() string {
	if e.Method != "" {
		return fmt.Sprintf("telegram API %s error %d: %s", e.Method, e.ErrorCode, e.Description)
	}
	return fmt.Sprintf("telegram API error %d: %s", e.ErrorCode, e.Description)
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
}

type sanitizedError struct {
	msg string
	err error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.err }

type ClientOptions struct {
	Token           string
	DownloadTimeout time.Duration
	HTTPClient      *http.Client
}

type Client struct {
	token        string
	baseURL      string
	transport    *http.Transport
	pollClient   *http.Client
	apiClient    *http.Client
	uploadClient *http.Client
}

func NewClient(opts ClientOptions) (*Client, error) {
	return newClientWithBaseURL(opts, officialBotAPIBaseURL)
}

func newClientWithBaseURL(opts ClientOptions, baseURL string) (*Client, error) {
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("telegram bot token is required")
	}

	resolvedBaseURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if resolvedBaseURL == "" {
		resolvedBaseURL = officialBotAPIBaseURL
	}

	if opts.HTTPClient != nil {
		return &Client{
			token:        token,
			baseURL:      resolvedBaseURL,
			pollClient:   opts.HTTPClient,
			apiClient:    opts.HTTPClient,
			uploadClient: opts.HTTPClient,
		}, nil
	}

	transport := &http.Transport{
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}

	dlTimeout := opts.DownloadTimeout
	if dlTimeout <= 0 {
		dlTimeout = 60 * time.Second
	}

	apiTimeout := dlTimeout
	if apiTimeout < 30*time.Second {
		apiTimeout = 30 * time.Second
	}

	uploadTimeout := dlTimeout
	if uploadTimeout < 120*time.Second {
		uploadTimeout = 120 * time.Second
	}

	return &Client{
		token:     token,
		baseURL:   resolvedBaseURL,
		transport: transport,
		pollClient: &http.Client{
			Transport: transport,
		},
		apiClient: &http.Client{
			Transport: transport,
			Timeout:   apiTimeout,
		},
		uploadClient: &http.Client{
			Transport: transport,
			Timeout:   uploadTimeout,
		},
	}, nil
}

func (c *Client) Close() {
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

func (c *Client) endpoint(method string) string {
	return c.baseURL + c.token + "/" + method
}

func (c *Client) sanitizeErr(method string, err error) error {
	if err == nil {
		return nil
	}
	underlying := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		underlying = urlErr.Err
	}
	redacted := strings.ReplaceAll(err.Error(), c.token, "[REDACTED]")
	return &sanitizedError{
		msg: fmt.Sprintf("telegram %s request failed: %s", method, redacted),
		err: underlying,
	}
}

func (c *Client) decodeResponse(method string, resp *http.Response, out any) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseLen))
	if err != nil {
		return c.sanitizeErr(method, err)
	}

	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		if resp.StatusCode >= 400 {
			return &APIError{
				Method:      method,
				ErrorCode:   resp.StatusCode,
				Description: strings.TrimSpace(string(body)),
			}
		}
		return fmt.Errorf("telegram %s: decode response JSON: %w", method, err)
	}

	if !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &APIError{
			Method:      method,
			ErrorCode:   code,
			Description: env.Description,
		}
	}

	if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("telegram %s: decode result JSON: %w", method, err)
		}
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, client *http.Client, method string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("telegram %s: marshal request: %w", method, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(method), bodyReader)
	if err != nil {
		return c.sanitizeErr(method, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return c.sanitizeErr(method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return c.decodeResponse(method, resp, out)
}

func (c *Client) doMultipart(ctx context.Context, method string, writeParts func(mw *multipart.Writer) error, out any) error {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		err := writeParts(mw)
		if closeErr := mw.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		_ = pw.CloseWithError(err)
	}()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = pr.CloseWithError(ctx.Err())
	})
	defer func() {
		stopCancel()
		_ = pr.Close()
		<-writeDone
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(method), pr)
	if err != nil {
		return c.sanitizeErr(method, err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := c.uploadClient.Do(req)
	if err != nil {
		return c.sanitizeErr(method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return c.decodeResponse(method, resp, out)
}

func ensureReadableFile(fieldName, filePath string) error {
	if strings.TrimSpace(filePath) == "" {
		return fmt.Errorf("%s file path is empty", fieldName)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("stat %s (%s): %w", fieldName, filepath.Base(filePath), err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s (%s) is a directory", fieldName, filepath.Base(filePath))
	}
	return nil
}

func streamFilePart(mw *multipart.Writer, fieldName, filePath, filename string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open %s (%s): %w", fieldName, filepath.Base(filePath), err)
	}
	defer func() { _ = f.Close() }()

	if filename == "" {
		filename = filepath.Base(filePath)
	}
	part, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		return fmt.Errorf("create form file %s: %w", fieldName, err)
	}

	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)

	if _, err := io.CopyBuffer(part, f, *bufPtr); err != nil {
		return fmt.Errorf("stream %s: %w", fieldName, err)
	}
	return nil
}

func writeCommonMediaFields(
	mw *multipart.Writer,
	chatID int64,
	caption string,
	parseMode ParseMode,
	replyToMessageID int64,
	replyMarkup *InlineKeyboardMarkup,
) error {
	if err := mw.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
		return err
	}
	if caption != "" {
		if err := mw.WriteField("caption", caption); err != nil {
			return err
		}
	}
	if parseMode != ParseModeNone {
		if err := mw.WriteField("parse_mode", string(parseMode)); err != nil {
			return err
		}
	}
	if replyToMessageID != 0 {
		if err := mw.WriteField("reply_to_message_id", strconv.FormatInt(replyToMessageID, 10)); err != nil {
			return err
		}
		if err := mw.WriteField("allow_sending_without_reply", "true"); err != nil {
			return err
		}
	}
	if replyMarkup != nil {
		raw, err := json.Marshal(replyMarkup)
		if err != nil {
			return fmt.Errorf("marshal reply_markup: %w", err)
		}
		if err := mw.WriteField("reply_markup", string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) GetMe(ctx context.Context) (*User, error) {
	var user User
	if err := c.doJSON(ctx, c.apiClient, "getMe", nil, &user); err != nil {
		return nil, err
	}
	return &user, nil
}

func (c *Client) DeleteWebhook(ctx context.Context, dropPendingUpdates bool) error {
	payload := struct {
		DropPendingUpdates bool `json:"drop_pending_updates"`
	}{
		DropPendingUpdates: dropPendingUpdates,
	}
	return c.doJSON(ctx, c.apiClient, "deleteWebhook", payload, nil)
}

func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	if timeoutSec < 0 {
		timeoutSec = 0
	}
	reqTimeout := time.Duration(timeoutSec+15) * time.Second
	pollCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	payload := struct {
		Offset         int64    `json:"offset,omitempty"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{
		Offset:         offset,
		Timeout:        timeoutSec,
		AllowedUpdates: []string{"message"},
	}

	var updates []Update
	if err := c.doJSON(pollCtx, c.pollClient, "getUpdates", payload, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

type SendMessageParams struct {
	ChatID             int64
	Text               string
	ParseMode          ParseMode
	ReplyToMessageID   int64
	ReplyMarkup        *InlineKeyboardMarkup
	LinkPreviewOptions *LinkPreviewOptions
}

func (c *Client) SendMessage(ctx context.Context, params SendMessageParams) (*Message, error) {
	payload := struct {
		ChatID                   int64                 `json:"chat_id"`
		Text                     string                `json:"text"`
		ParseMode                ParseMode             `json:"parse_mode,omitempty"`
		ReplyToMessageID         int64                 `json:"reply_to_message_id,omitempty"`
		AllowSendingWithoutReply bool                  `json:"allow_sending_without_reply,omitempty"`
		ReplyMarkup              *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
		LinkPreviewOptions       *LinkPreviewOptions   `json:"link_preview_options,omitempty"`
	}{
		ChatID:                   params.ChatID,
		Text:                     params.Text,
		ParseMode:                params.ParseMode,
		ReplyToMessageID:         params.ReplyToMessageID,
		AllowSendingWithoutReply: params.ReplyToMessageID != 0,
		ReplyMarkup:              params.ReplyMarkup,
		LinkPreviewOptions:       params.LinkPreviewOptions,
	}

	var msg Message
	if err := c.doJSON(ctx, c.apiClient, "sendMessage", payload, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

func (c *Client) DeleteMessage(ctx context.Context, chatID int64, messageID int64) error {
	payload := struct {
		ChatID    int64 `json:"chat_id"`
		MessageID int64 `json:"message_id"`
	}{
		ChatID:    chatID,
		MessageID: messageID,
	}
	return c.doJSON(ctx, c.apiClient, "deleteMessage", payload, nil)
}

func (c *Client) SendChatAction(ctx context.Context, chatID int64, action ChatAction) error {
	payload := struct {
		ChatID int64      `json:"chat_id"`
		Action ChatAction `json:"action"`
	}{
		ChatID: chatID,
		Action: action,
	}
	return c.doJSON(ctx, c.apiClient, "sendChatAction", payload, nil)
}

type SendPhotoParams struct {
	ChatID           int64
	FilePath         string
	Filename         string
	Caption          string
	ParseMode        ParseMode
	ReplyToMessageID int64
	ReplyMarkup      *InlineKeyboardMarkup
}

func (c *Client) SendPhoto(ctx context.Context, params SendPhotoParams) (*Message, error) {
	if err := ensureReadableFile("photo", params.FilePath); err != nil {
		return nil, err
	}
	var msg Message
	err := c.doMultipart(ctx, "sendPhoto", func(mw *multipart.Writer) error {
		if err := writeCommonMediaFields(
			mw, params.ChatID, params.Caption, params.ParseMode, params.ReplyToMessageID, params.ReplyMarkup,
		); err != nil {
			return err
		}
		return streamFilePart(mw, "photo", params.FilePath, params.Filename)
	}, &msg)
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

type SendDocumentParams struct {
	ChatID                      int64
	FilePath                    string
	Filename                    string
	ThumbnailPath               string
	Caption                     string
	ParseMode                   ParseMode
	DisableContentTypeDetection bool
	ReplyToMessageID            int64
	ReplyMarkup                 *InlineKeyboardMarkup
}

func (c *Client) SendDocument(ctx context.Context, params SendDocumentParams) (*Message, error) {
	if err := ensureReadableFile("document", params.FilePath); err != nil {
		return nil, err
	}
	if params.ThumbnailPath != "" {
		if err := ensureReadableFile("thumbnail", params.ThumbnailPath); err != nil {
			return nil, err
		}
	}
	var msg Message
	err := c.doMultipart(ctx, "sendDocument", func(mw *multipart.Writer) error {
		if err := writeCommonMediaFields(
			mw, params.ChatID, params.Caption, params.ParseMode, params.ReplyToMessageID, params.ReplyMarkup,
		); err != nil {
			return err
		}
		if params.DisableContentTypeDetection {
			if err := mw.WriteField("disable_content_type_detection", "true"); err != nil {
				return err
			}
		}
		if params.ThumbnailPath != "" {
			if err := mw.WriteField("thumbnail", "attach://thumbnail"); err != nil {
				return err
			}
		}
		if err := streamFilePart(mw, "document", params.FilePath, params.Filename); err != nil {
			return err
		}
		if params.ThumbnailPath != "" {
			if err := streamFilePart(mw, "thumbnail", params.ThumbnailPath, ""); err != nil {
				return err
			}
		}
		return nil
	}, &msg)
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

type SendVideoParams struct {
	ChatID            int64
	FilePath          string
	Filename          string
	ThumbnailPath     string
	Width             int
	Height            int
	Duration          int
	SupportsStreaming bool
	Caption           string
	ParseMode         ParseMode
	ReplyToMessageID  int64
	ReplyMarkup       *InlineKeyboardMarkup
}

func (c *Client) SendVideo(ctx context.Context, params SendVideoParams) (*Message, error) {
	if err := ensureReadableFile("video", params.FilePath); err != nil {
		return nil, err
	}
	if params.ThumbnailPath != "" {
		if err := ensureReadableFile("thumbnail", params.ThumbnailPath); err != nil {
			return nil, err
		}
	}
	var msg Message
	err := c.doMultipart(ctx, "sendVideo", func(mw *multipart.Writer) error {
		if err := writeCommonMediaFields(
			mw, params.ChatID, params.Caption, params.ParseMode, params.ReplyToMessageID, params.ReplyMarkup,
		); err != nil {
			return err
		}
		if err := writeMediaDimensions(mw, params.Width, params.Height, params.Duration); err != nil {
			return err
		}
		if params.SupportsStreaming {
			if err := mw.WriteField("supports_streaming", "true"); err != nil {
				return err
			}
		}
		if err := streamFilePart(mw, "video", params.FilePath, params.Filename); err != nil {
			return err
		}
		if params.ThumbnailPath != "" {
			if err := streamFilePart(mw, "thumbnail", params.ThumbnailPath, ""); err != nil {
				return err
			}
		}
		return nil
	}, &msg)
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

func writeMediaDimensions(mw *multipart.Writer, width, height, duration int) error {
	if width > 0 {
		if err := mw.WriteField("width", strconv.Itoa(width)); err != nil {
			return err
		}
	}
	if height > 0 {
		if err := mw.WriteField("height", strconv.Itoa(height)); err != nil {
			return err
		}
	}
	if duration > 0 {
		if err := mw.WriteField("duration", strconv.Itoa(duration)); err != nil {
			return err
		}
	}
	return nil
}

// VideoInputMediaParams configures a video item inside a visual Telegram media group.
type VideoInputMediaParams struct {
	FilePath          string
	Filename          string
	ThumbnailPath     string
	Width             int
	Height            int
	Duration          int
	SupportsStreaming bool
}

// VisualInputMedia represents a photo or video item in a Telegram visual media group.
// Its fields are unexported so only valid photo or video entries can be constructed.
type VisualInputMedia struct {
	mediaType         string
	filePath          string
	filename          string
	thumbnailPath     string
	width             int
	height            int
	duration          int
	supportsStreaming bool
}

// NewPhotoInputMedia constructs a photo item for SendVisualMediaGroup.
func NewPhotoInputMedia(filePath, filename string) VisualInputMedia {
	return VisualInputMedia{
		mediaType: "photo",
		filePath:  filePath,
		filename:  filename,
	}
}

// NewVideoInputMedia constructs a video item for SendVisualMediaGroup.
func NewVideoInputMedia(params VideoInputMediaParams) VisualInputMedia {
	return VisualInputMedia{
		mediaType:         "video",
		filePath:          params.FilePath,
		filename:          params.Filename,
		thumbnailPath:     params.ThumbnailPath,
		width:             params.Width,
		height:            params.Height,
		duration:          params.Duration,
		supportsStreaming: params.SupportsStreaming,
	}
}

func (v VisualInputMedia) MediaType() string       { return v.mediaType }
func (v VisualInputMedia) FilePath() string        { return v.filePath }
func (v VisualInputMedia) Filename() string        { return v.filename }
func (v VisualInputMedia) ThumbnailPath() string   { return v.thumbnailPath }
func (v VisualInputMedia) Width() int              { return v.width }
func (v VisualInputMedia) Height() int             { return v.height }
func (v VisualInputMedia) Duration() int           { return v.duration }
func (v VisualInputMedia) SupportsStreaming() bool { return v.supportsStreaming }

// DocumentInputMedia represents a document item in a Telegram document media group.
type DocumentInputMedia struct {
	FilePath                    string
	Filename                    string
	ThumbnailPath               string
	DisableContentTypeDetection bool
}

type wireInputMedia struct {
	Type                        string `json:"type"`
	Media                       string `json:"media,omitempty"`
	Thumbnail                   string `json:"thumbnail,omitempty"`
	Width                       int    `json:"width,omitempty"`
	Height                      int    `json:"height,omitempty"`
	Duration                    int    `json:"duration,omitempty"`
	SupportsStreaming           bool   `json:"supports_streaming,omitempty"`
	DisableContentTypeDetection bool   `json:"disable_content_type_detection,omitempty"`
}

type mediaGroupAttachment struct {
	filePath      string
	filename      string
	thumbnailPath string
}

func (c *Client) SendVisualMediaGroup(
	ctx context.Context,
	chatID int64,
	replyToMessageID int64,
	items []VisualInputMedia,
) ([]Message, error) {
	if len(items) == 0 {
		return nil, errors.New("SendVisualMediaGroup requires at least one media item")
	}

	wireItems := make([]wireInputMedia, len(items))
	attachments := make([]mediaGroupAttachment, len(items))
	for i, item := range items {
		switch item.mediaType {
		case "photo", "video":
		default:
			return nil, fmt.Errorf("SendVisualMediaGroup item %d was not constructed with a valid visual media type", i)
		}
		if err := ensureReadableFile(fmt.Sprintf("media_%d", i), item.filePath); err != nil {
			return nil, err
		}
		w := wireInputMedia{
			Type:  item.mediaType,
			Media: fmt.Sprintf("attach://media_%d", i),
		}
		att := mediaGroupAttachment{
			filePath: item.filePath,
			filename: item.filename,
		}
		if item.mediaType == "video" {
			if item.width > 0 {
				w.Width = item.width
			}
			if item.height > 0 {
				w.Height = item.height
			}
			if item.duration > 0 {
				w.Duration = item.duration
			}
			w.SupportsStreaming = item.supportsStreaming
			if item.thumbnailPath != "" {
				if err := ensureReadableFile(fmt.Sprintf("thumb_%d", i), item.thumbnailPath); err != nil {
					return nil, err
				}
				w.Thumbnail = fmt.Sprintf("attach://thumb_%d", i)
				att.thumbnailPath = item.thumbnailPath
			}
		}
		wireItems[i] = w
		attachments[i] = att
	}

	return c.sendMediaGroupWire(ctx, chatID, replyToMessageID, wireItems, attachments)
}

func (c *Client) SendDocumentMediaGroup(
	ctx context.Context,
	chatID int64,
	replyToMessageID int64,
	items []DocumentInputMedia,
) ([]Message, error) {
	if len(items) == 0 {
		return nil, errors.New("SendDocumentMediaGroup requires at least one media item")
	}

	wireItems := make([]wireInputMedia, len(items))
	attachments := make([]mediaGroupAttachment, len(items))
	for i, item := range items {
		if err := ensureReadableFile(fmt.Sprintf("media_%d", i), item.FilePath); err != nil {
			return nil, err
		}
		w := wireInputMedia{
			Type:                        "document",
			Media:                       fmt.Sprintf("attach://media_%d", i),
			DisableContentTypeDetection: item.DisableContentTypeDetection,
		}
		att := mediaGroupAttachment{
			filePath: item.FilePath,
			filename: item.Filename,
		}
		if item.ThumbnailPath != "" {
			if err := ensureReadableFile(fmt.Sprintf("thumb_%d", i), item.ThumbnailPath); err != nil {
				return nil, err
			}
			w.Thumbnail = fmt.Sprintf("attach://thumb_%d", i)
			att.thumbnailPath = item.ThumbnailPath
		}
		wireItems[i] = w
		attachments[i] = att
	}

	return c.sendMediaGroupWire(ctx, chatID, replyToMessageID, wireItems, attachments)
}

func (c *Client) sendMediaGroupWire(
	ctx context.Context,
	chatID int64,
	replyToMessageID int64,
	wireItems []wireInputMedia,
	attachments []mediaGroupAttachment,
) ([]Message, error) {
	mediaJSON, err := json.Marshal(wireItems)
	if err != nil {
		return nil, fmt.Errorf("marshal sendMediaGroup media JSON: %w", err)
	}

	var msgs []Message
	err = c.doMultipart(ctx, "sendMediaGroup", func(mw *multipart.Writer) error {
		if err := mw.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
			return err
		}
		if replyToMessageID != 0 {
			if err := mw.WriteField("reply_to_message_id", strconv.FormatInt(replyToMessageID, 10)); err != nil {
				return err
			}
			if err := mw.WriteField("allow_sending_without_reply", "true"); err != nil {
				return err
			}
		}
		if err := mw.WriteField("media", string(mediaJSON)); err != nil {
			return err
		}

		for i, att := range attachments {
			mediaField := fmt.Sprintf("media_%d", i)
			if err := streamFilePart(mw, mediaField, att.filePath, att.filename); err != nil {
				return err
			}
			if wireItems[i].Thumbnail != "" && att.thumbnailPath != "" {
				thumbField := fmt.Sprintf("thumb_%d", i)
				if err := streamFilePart(mw, thumbField, att.thumbnailPath, ""); err != nil {
					return err
				}
			}
		}
		return nil
	}, &msgs)
	if err != nil {
		return nil, err
	}
	return msgs, nil
}
