package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"x-images-download/internal/config"
	"x-images-download/internal/downloader"
	"x-images-download/internal/extractor"
	"x-images-download/internal/formatting"
	"x-images-download/internal/models"
	"x-images-download/internal/telegram"
)

const (
	officialUploadLimitMB = 50
	maxMediaGroupSize     = 10
	defaultPollTimeout    = 30
	defaultInitBackoff    = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
	defaultShutdownGrace  = 15 * time.Second
	defaultMinJobTimeout  = 90 * time.Second
	defaultFallbackJobTTL = 120 * time.Second

	unauthorizedMessage = "⛔ 您没有权限使用此机器人。"

	helpText = "👋 <b>X-Images-Download</b>\n\n" +
		"直接粘贴推文或媒体链接，即可自动解析并直发纯媒体：\n" +
		"• <b>直发纯媒体、直接保存</b>：高清图片、多图相册与高清流式视频直接以 Telegram 原生媒体发送；GIF 自动转为 <code>.gif</code> 文件发送，可直接保存到相册（绝不打包压缩包）\n" +
		"• 支持链接：<code>x.com</code>、<code>twitter.com</code>、<code>t.co</code> 短链、" +
		"<code>pbs.twimg.com</code> / <code>video.twimg.com</code> 媒体直链\n" +
		"• 支持类型：高清图片、多图/图视混合相册、<code>.gif</code> 动图文件、高清 MP4 视频、引用推文媒体\n\n" +
		"<b>常用命令：</b>\n" +
		"• <code>/start</code>、<code>/help</code> — 显示本帮助说明\n" +
		"• <code>/dl &lt;链接&gt;</code> — 解析并下载指定链接的媒体（也支持回复包含链接的消息）"
)

type MediaExtractor interface {
	Extract(ctx context.Context, targetURL string) (*models.ExtractedTweet, error)
	Close()
}

type MediaDownloader interface {
	DownloadTweetMedia(ctx context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error)
	Close()
}

type TelegramAPI interface {
	GetMe(ctx context.Context) (*telegram.User, error)
	DeleteWebhook(ctx context.Context, dropPendingUpdates bool) error
	GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]telegram.Update, error)
	SendMessage(ctx context.Context, params telegram.SendMessageParams) (*telegram.Message, error)
	DeleteMessage(ctx context.Context, chatID int64, messageID int64) error
	SendChatAction(ctx context.Context, chatID int64, action telegram.ChatAction) error
	SendPhoto(ctx context.Context, params telegram.SendPhotoParams) (*telegram.Message, error)
	SendDocument(ctx context.Context, params telegram.SendDocumentParams) (*telegram.Message, error)
	SendVideo(ctx context.Context, params telegram.SendVideoParams) (*telegram.Message, error)
	SendVisualMediaGroup(ctx context.Context, chatID, replyToMessageID int64, items []telegram.VisualInputMedia) ([]telegram.Message, error)
	SendDocumentMediaGroup(ctx context.Context, chatID, replyToMessageID int64, items []telegram.DocumentInputMedia) ([]telegram.Message, error)
}

func isMessageAllowed(msg *telegram.Message, cfg config.Config) bool {
	if cfg.IsOpenAccess() {
		return true
	}
	if msg == nil || msg.From == nil {
		return false
	}
	return cfg.AllowsUserID(msg.From.ID)
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type Bot struct {
	cfg        config.Config
	api        TelegramAPI
	extractor  MediaExtractor
	downloader MediaDownloader
	logger     *slog.Logger

	mu          sync.RWMutex
	botUsername string

	pollTimeoutSec int
	initialBackoff time.Duration
	maxBackoff     time.Duration
	shutdownGrace  time.Duration
	jobTimeout     time.Duration
	sleepFn        func(ctx context.Context, d time.Duration) error
}

func New(
	cfg config.Config,
	api TelegramAPI,
	ext MediaExtractor,
	dl MediaDownloader,
	logger *slog.Logger,
) *Bot {
	if cfg.MaxConcurrentJobs <= 0 {
		cfg.MaxConcurrentJobs = config.DefaultMaxConcurrentJobs
	}
	if cfg.MaxURLsPerMessage <= 0 {
		cfg.MaxURLsPerMessage = config.DefaultMaxURLsPerMessage
	}
	if logger == nil {
		logger = slog.Default()
	}

	jobTimeout := defaultFallbackJobTTL
	if cfg.DownloadTimeout > 0 {
		jobTimeout = max(2*cfg.DownloadTimeout, defaultMinJobTimeout)
	}

	return &Bot{
		cfg:            cfg,
		api:            api,
		extractor:      ext,
		downloader:     dl,
		logger:         logger,
		pollTimeoutSec: defaultPollTimeout,
		initialBackoff: defaultInitBackoff,
		maxBackoff:     defaultMaxBackoff,
		shutdownGrace:  defaultShutdownGrace,
		jobTimeout:     jobTimeout,
		sleepFn:        defaultSleep,
	}
}

func (b *Bot) setBotUsername(username string) {
	b.mu.Lock()
	b.botUsername = strings.TrimLeft(strings.TrimSpace(username), "@")
	b.mu.Unlock()
}

func (b *Bot) getBotUsername() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.botUsername
}

func (b *Bot) Run(ctx context.Context) error {
	me, err := b.api.GetMe(ctx)
	if err != nil {
		return fmt.Errorf("telegram getMe failed: %w", err)
	}
	if me != nil {
		b.setBotUsername(me.Username)
		b.logger.Info("authenticated Telegram bot", "id", me.ID, "username", me.Username)
	}

	if err := b.api.DeleteWebhook(ctx, true); err != nil {
		return fmt.Errorf("telegram deleteWebhook failed: %w", err)
	}

	sem := make(chan struct{}, b.cfg.MaxConcurrentJobs)
	var wg sync.WaitGroup
	jobCtx, cancelJobs := context.WithCancel(context.Background())

	defer func() {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		timer := time.NewTimer(b.shutdownGrace)
		defer timer.Stop()

		select {
		case <-done:
			cancelJobs()
		case <-timer.C:
			b.logger.Warn("graceful drain timeout reached; cancelling remaining in-flight jobs")
			cancelJobs()
			<-done
		}
	}()

	sleep := b.sleepFn
	if sleep == nil {
		sleep = defaultSleep
	}

	var offset int64
	backoff := b.initialBackoff

	for {
		if ctx.Err() != nil {
			b.logger.Info("shutdown signal received; draining in-flight jobs")
			return nil
		}

		updates, err := b.api.GetUpdates(ctx, offset, b.pollTimeoutSec)
		if err != nil {
			if ctx.Err() != nil {
				b.logger.Info("polling stopped on shutdown; draining in-flight jobs")
				return nil
			}
			b.logger.Warn("getUpdates failed; backing off", "error", err, "backoff", backoff)
			if sleepErr := sleep(ctx, backoff); sleepErr != nil {
				return nil
			}
			backoff *= 2
			if backoff > b.maxBackoff {
				backoff = b.maxBackoff
			}
			continue
		}

		backoff = b.initialBackoff

		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return nil
			}

			wg.Add(1)
			go func(u telegram.Update) {
				defer wg.Done()
				defer func() { <-sem }()
				defer func() {
					if r := recover(); r != nil {
						b.logger.Error("panic recovered while handling update", "update_id", u.UpdateID, "panic", r)
					}
				}()

				updateCtx := jobCtx
				var cancel context.CancelFunc
				if b.jobTimeout > 0 {
					updateCtx, cancel = context.WithTimeout(jobCtx, b.jobTimeout)
					defer cancel()
				}
				b.handleUpdate(updateCtx, u)
			}(upd)
		}
	}
}

func (b *Bot) handleUpdate(ctx context.Context, update telegram.Update) {
	msg := update.Message
	if msg == nil || msg.Chat == nil || msg.Chat.Type != "private" {
		return
	}

	reqLogger := b.logger.With(
		"update_id", update.UpdateID,
		"chat_id", msg.Chat.ID,
		"message_id", msg.MessageID,
	)

	if !b.checkAccess(ctx, reqLogger, msg) {
		return
	}

	if cmd, targetBot, args, ok := parseCommand(msg.Text); ok {
		botName := b.getBotUsername()
		if targetBot != "" && botName != "" && !strings.EqualFold(targetBot, botName) {
			return
		}
		switch cmd {
		case "start", "help":
			b.handleStartOrHelp(ctx, reqLogger, msg)
		case "dl":
			b.handleCommandDownload(ctx, reqLogger, msg, args)
		}
		return
	}

	b.handleMessage(ctx, reqLogger, msg)
}

func (b *Bot) checkAccess(ctx context.Context, logger *slog.Logger, msg *telegram.Message) bool {
	if isMessageAllowed(msg, b.cfg) {
		return true
	}
	b.replyTextSafe(ctx, logger, msg.Chat.ID, msg.MessageID, unauthorizedMessage, telegram.ParseModeNone, false)
	return false
}

func (b *Bot) handleStartOrHelp(ctx context.Context, logger *slog.Logger, msg *telegram.Message) {
	b.replyTextSafe(ctx, logger, msg.Chat.ID, msg.MessageID, helpText, telegram.ParseModeHTML, true)
}

func (b *Bot) handleCommandDownload(ctx context.Context, logger *slog.Logger, msg *telegram.Message, argsText string) {
	targets := extractor.ExtractXTargets(argsText, b.cfg.MaxURLsPerMessage)
	if len(targets) == 0 {
		targets = extractor.ExtractXTargets(collectMessageText(msg), b.cfg.MaxURLsPerMessage)
	}
	if len(targets) == 0 && msg.ReplyToMessage != nil {
		targets = extractor.ExtractXTargets(collectMessageText(msg.ReplyToMessage), b.cfg.MaxURLsPerMessage)
	}

	if len(targets) == 0 {
		b.replyTextSafe(
			ctx,
			logger,
			msg.Chat.ID,
			msg.MessageID,
			"❓ 请在命令后附带 X / Twitter 链接，或回复一条包含链接的消息。\n示例：<code>/dl https://x.com/user/status/1234567890</code>",
			telegram.ParseModeHTML,
			false,
		)
		return
	}

	for _, targetURL := range targets {
		b.processTargetURL(ctx, logger, msg, targetURL)
	}
}

func (b *Bot) handleMessage(ctx context.Context, logger *slog.Logger, msg *telegram.Message) {
	if msg.Text == "" && msg.Caption == "" {
		return
	}

	targets := extractor.ExtractXTargets(collectMessageText(msg), b.cfg.MaxURLsPerMessage)
	if len(targets) == 0 {
		b.replyTextSafe(
			ctx,
			logger,
			msg.Chat.ID,
			msg.MessageID,
			"未识别到支持的 X / Twitter 链接。\n请直接发送推文或媒体链接，或发送 /help 查看使用说明。",
			telegram.ParseModeNone,
			false,
		)
		return
	}

	for _, targetURL := range targets {
		b.processTargetURL(ctx, logger, msg, targetURL)
	}
}

func (b *Bot) processTargetURL(
	ctx context.Context,
	logger *slog.Logger,
	msg *telegram.Message,
	targetURL string,
) {
	jobLogger := logger.With("url", targetURL)

	statusMsg, err := b.api.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:           msg.Chat.ID,
		Text:             "⏳ 正在解析并下载媒体...",
		ReplyToMessageID: msg.MessageID,
	})
	if err != nil {
		jobLogger.Debug("failed to send temporary status message", "error", err)
	}
	defer func() {
		if statusMsg == nil || statusMsg.MessageID == 0 {
			return
		}
		delCtx := ctx
		var cancel context.CancelFunc
		if delCtx.Err() != nil {
			delCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if delErr := b.api.DeleteMessage(delCtx, msg.Chat.ID, statusMsg.MessageID); delErr != nil {
			jobLogger.Debug("failed to delete temporary status message", "error", delErr)
		}
	}()

	tweet, err := b.extractor.Extract(ctx, targetURL)
	if err != nil {
		b.handleProcessingError(ctx, jobLogger, msg, err)
		return
	}

	tweetLogger := jobLogger.With("tweet_id", tweet.TweetID, "provider", tweet.Provider)
	tweetLogger.Debug("extracted tweet media", "media_count", len(tweet.Media))

	b.sendChatActionSafe(ctx, tweetLogger, msg.Chat.ID, chatActionForTweet(tweet))

	err = downloader.WithTempDownloadDir("x_images_download_", func(tempDir string) error {
		batch, dlErr := b.downloader.DownloadTweetMedia(ctx, tweet, tempDir)
		if dlErr != nil {
			return dlErr
		}
		if batch == nil || (len(batch.Downloaded) == 0 && len(batch.Oversized) == 0) {
			return models.ErrNoMediaFound
		}
		return sendExtractedMedia(
			ctx,
			b.api,
			msg.Chat.ID,
			msg.MessageID,
			batch,
		)
	})
	if err != nil {
		b.handleProcessingError(ctx, tweetLogger, msg, err)
	}
}

func chatActionForTweet(tweet *models.ExtractedTweet) telegram.ChatAction {
	if tweet != nil && len(tweet.Media) > 0 {
		allPhotos := true
		allGIFs := true
		for _, item := range tweet.Media {
			if item.MediaType != models.MediaTypePhoto {
				allPhotos = false
			}
			if item.MediaType != models.MediaTypeGIF {
				allGIFs = false
			}
		}
		if allPhotos {
			return telegram.ChatActionUploadPhoto
		}
		if allGIFs {
			return telegram.ChatActionUploadDocument
		}
	}
	return telegram.ChatActionUploadVideo
}

func (b *Bot) handleProcessingError(ctx context.Context, logger *slog.Logger, msg *telegram.Message, err error) {
	replyCtx := ctx
	var cancel context.CancelFunc
	if replyCtx.Err() != nil {
		replyCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}

	if errors.Is(err, models.ErrNoMediaFound) {
		b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "ℹ️ 该推文不包含可下载的图片、GIF 或视频媒体。", telegram.ParseModeNone, false)
		return
	}

	if errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("processing target URL timed out", "error", err)
		b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "⏱️ 处理超时，请稍后重试。", telegram.ParseModeNone, false)
		return
	}

	var extErr *models.ExtractionError
	if errors.As(err, &extErr) {
		logger.Warn("tweet extraction failed", "error", extErr)
		b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "❌ 推文解析失败，请确认链接有效且推文公开可访问。", telegram.ParseModeNone, false)
		return
	}

	var dlErr *models.DownloadError
	if errors.As(err, &dlErr) {
		logger.Warn("media download failed", "error", dlErr)
		b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "❌ 媒体下载失败，请稍后重试。", telegram.ParseModeNone, false)
		return
	}

	var apiErr *telegram.APIError
	if errors.As(err, &apiErr) {
		logger.Error("telegram error delivering media", "error", err)
		b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "❌ 发送媒体到 Telegram 时出错，请稍后重试。", telegram.ParseModeNone, false)
		return
	}

	logger.Error("unexpected error processing target URL", "error", err)
	b.replyTextSafe(replyCtx, logger, msg.Chat.ID, msg.MessageID, "❌ 处理链接时发生未知错误，请稍后重试。", telegram.ParseModeNone, false)
}

func (b *Bot) sendChatActionSafe(ctx context.Context, logger *slog.Logger, chatID int64, action telegram.ChatAction) {
	if err := b.api.SendChatAction(ctx, chatID, action); err != nil {
		logger.Debug("sendChatAction failed", "action", action, "error", err)
	}
}

func (b *Bot) replyTextSafe(
	ctx context.Context,
	logger *slog.Logger,
	chatID int64,
	replyToMsgID int64,
	text string,
	parseMode telegram.ParseMode,
	disablePreview bool,
) {
	params := telegram.SendMessageParams{
		ChatID:           chatID,
		Text:             text,
		ParseMode:        parseMode,
		ReplyToMessageID: replyToMsgID,
	}
	if disablePreview {
		params.LinkPreviewOptions = &telegram.LinkPreviewOptions{IsDisabled: true}
	}
	if _, err := b.api.SendMessage(ctx, params); err != nil {
		logger.Debug("sendMessage failed", "error", err)
	}
}

func sendExtractedMedia(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	batch *models.DownloadBatchResult,
) error {
	if batch == nil {
		return nil
	}

	var visuals []models.DownloadedMedia
	var gifs []models.DownloadedMedia
	for _, dl := range batch.Downloaded {
		switch dl.Item.MediaType {
		case models.MediaTypePhoto, models.MediaTypeVideo:
			visuals = append(visuals, dl)
		case models.MediaTypeGIF:
			gifs = append(gifs, dl)
		default:
			return fmt.Errorf("unsupported media type %q", dl.Item.MediaType)
		}
	}

	if err := sendVisualBatch(ctx, api, chatID, replyToMsgID, visuals); err != nil {
		return err
	}
	if err := sendGIFBatch(ctx, api, chatID, replyToMsgID, gifs); err != nil {
		return err
	}

	if len(batch.Oversized) > 0 {
		oversizedText := formatting.BuildOversizedMessage(batch.Oversized, officialUploadLimitMB)
		oversizedMarkup := formatting.BuildOversizedMarkup(batch.Oversized)
		if _, err := api.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:             chatID,
			Text:               oversizedText,
			ParseMode:          telegram.ParseModeHTML,
			ReplyToMessageID:   replyToMsgID,
			ReplyMarkup:        oversizedMarkup,
			LinkPreviewOptions: &telegram.LinkPreviewOptions{IsDisabled: true},
		}); err != nil {
			return err
		}
	}

	return nil
}

func sendVisualBatch(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	visuals []models.DownloadedMedia,
) error {
	switch len(visuals) {
	case 0:
		return nil
	case 1:
		return sendSingleVisual(ctx, api, chatID, replyToMsgID, visuals[0])
	default:
		for chunkStart := 0; chunkStart < len(visuals); chunkStart += maxMediaGroupSize {
			chunkEnd := chunkStart + maxMediaGroupSize
			if chunkEnd > len(visuals) {
				chunkEnd = len(visuals)
			}
			chunk := visuals[chunkStart:chunkEnd]
			if len(chunk) == 1 {
				if err := sendSingleVisual(ctx, api, chatID, replyToMsgID, chunk[0]); err != nil {
					return err
				}
				continue
			}
			if err := sendVisualMediaGroup(ctx, api, chatID, replyToMsgID, chunk); err != nil {
				return err
			}
		}
		return nil
	}
}

func sendGIFBatch(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	gifs []models.DownloadedMedia,
) error {
	switch len(gifs) {
	case 0:
		return nil
	case 1:
		return sendSingleGIF(ctx, api, chatID, replyToMsgID, gifs[0])
	default:
		for chunkStart := 0; chunkStart < len(gifs); chunkStart += maxMediaGroupSize {
			chunkEnd := chunkStart + maxMediaGroupSize
			if chunkEnd > len(gifs) {
				chunkEnd = len(gifs)
			}
			chunk := gifs[chunkStart:chunkEnd]
			if len(chunk) == 1 {
				if err := sendSingleGIF(ctx, api, chatID, replyToMsgID, chunk[0]); err != nil {
					return err
				}
				continue
			}
			if err := sendGIFMediaGroup(ctx, api, chatID, replyToMsgID, chunk); err != nil {
				return err
			}
		}
		return nil
	}
}

func sendSingleVisual(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	dl models.DownloadedMedia,
) error {
	filename := fileBaseName(dl.FilePath)
	switch dl.Item.MediaType {
	case models.MediaTypePhoto:
		_, err := api.SendPhoto(ctx, telegram.SendPhotoParams{
			ChatID:           chatID,
			FilePath:         dl.FilePath,
			Filename:         filename,
			ReplyToMessageID: replyToMsgID,
		})
		return err
	case models.MediaTypeVideo:
		_, err := api.SendVideo(ctx, telegram.SendVideoParams{
			ChatID:            chatID,
			FilePath:          dl.FilePath,
			Filename:          filename,
			ThumbnailPath:     dl.ThumbnailPath,
			Width:             nonNegInt(dl.Item.Width),
			Height:            nonNegInt(dl.Item.Height),
			Duration:          durationSecondsInt(dl.Item.DurationSeconds),
			SupportsStreaming: true,
			ReplyToMessageID:  replyToMsgID,
		})
		return err
	case models.MediaTypeGIF:
		return fmt.Errorf("GIF item %q must be delivered via document path", filename)
	default:
		return fmt.Errorf("unsupported visual media type %q", dl.Item.MediaType)
	}
}

func sendSingleGIF(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	dl models.DownloadedMedia,
) error {
	_, err := api.SendDocument(ctx, telegram.SendDocumentParams{
		ChatID:                      chatID,
		FilePath:                    dl.FilePath,
		Filename:                    fileBaseName(dl.FilePath),
		ThumbnailPath:               dl.ThumbnailPath,
		DisableContentTypeDetection: true,
		ReplyToMessageID:            replyToMsgID,
	})
	return err
}

func sendVisualMediaGroup(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	chunk []models.DownloadedMedia,
) error {
	items := make([]telegram.VisualInputMedia, 0, len(chunk))
	for _, dl := range chunk {
		switch dl.Item.MediaType {
		case models.MediaTypePhoto:
			items = append(items, telegram.NewPhotoInputMedia(dl.FilePath, fileBaseName(dl.FilePath)))
		case models.MediaTypeVideo:
			items = append(items, telegram.NewVideoInputMedia(telegram.VideoInputMediaParams{
				FilePath:          dl.FilePath,
				Filename:          fileBaseName(dl.FilePath),
				ThumbnailPath:     dl.ThumbnailPath,
				Width:             nonNegInt(dl.Item.Width),
				Height:            nonNegInt(dl.Item.Height),
				Duration:          durationSecondsInt(dl.Item.DurationSeconds),
				SupportsStreaming: true,
			}))
		case models.MediaTypeGIF:
			return fmt.Errorf("GIF item %q must be delivered via document group path", fileBaseName(dl.FilePath))
		default:
			return fmt.Errorf("unsupported visual media type %q", dl.Item.MediaType)
		}
	}
	_, err := api.SendVisualMediaGroup(ctx, chatID, replyToMsgID, items)
	return err
}

func sendGIFMediaGroup(
	ctx context.Context,
	api TelegramAPI,
	chatID int64,
	replyToMsgID int64,
	chunk []models.DownloadedMedia,
) error {
	items := make([]telegram.DocumentInputMedia, 0, len(chunk))
	for _, dl := range chunk {
		items = append(items, telegram.DocumentInputMedia{
			FilePath:                    dl.FilePath,
			Filename:                    fileBaseName(dl.FilePath),
			ThumbnailPath:               dl.ThumbnailPath,
			DisableContentTypeDetection: true,
		})
	}
	_, err := api.SendDocumentMediaGroup(ctx, chatID, replyToMsgID, items)
	return err
}

func fileBaseName(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Base(path)
}

func nonNegInt(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func durationSecondsInt(seconds float64) int {
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0
	}
	return int(math.Round(seconds))
}

func isValidBotCommandName(cmd string) bool {
	if cmd == "" || len(cmd) > 32 {
		return false
	}
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func parseCommand(text string) (cmd, targetBot, args string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", "", false
	}

	token := trimmed
	if idx := strings.IndexAny(trimmed, " \t\r\n"); idx >= 0 {
		token = trimmed[:idx]
		args = strings.TrimSpace(trimmed[idx+1:])
	}

	raw := strings.TrimPrefix(token, "/")
	if raw == "" {
		return "", "", "", false
	}
	if atIdx := strings.IndexByte(raw, '@'); atIdx >= 0 {
		cmd = strings.ToLower(raw[:atIdx])
		targetBot = raw[atIdx+1:]
	} else {
		cmd = strings.ToLower(raw)
	}
	if !isValidBotCommandName(cmd) {
		return "", "", "", false
	}
	return cmd, targetBot, args, true
}

func collectMessageText(msg *telegram.Message) string {
	if msg == nil {
		return ""
	}
	var parts []string
	if msg.Text != "" {
		parts = append(parts, msg.Text)
	}
	if msg.Caption != "" {
		parts = append(parts, msg.Caption)
	}
	for _, ent := range msg.Entities {
		if ent.URL != "" {
			parts = append(parts, ent.URL)
		}
	}
	for _, ent := range msg.CaptionEntities {
		if ent.URL != "" {
			parts = append(parts, ent.URL)
		}
	}
	return strings.Join(parts, "\n")
}
