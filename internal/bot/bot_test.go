package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"x-images-download/internal/config"
	"x-images-download/internal/models"
	"x-images-download/internal/telegram"
)

type mockTelegramAPI struct {
	mu sync.Mutex

	meUser             *telegram.User
	getMeCalls         int
	deleteWHCalls      int
	getUpdatesFn       func(ctx context.Context, offset int64, timeoutSec int) ([]telegram.Update, error)
	sendDocumentFn     func(ctx context.Context, params telegram.SendDocumentParams) (*telegram.Message, error)
	nextMsgID          int64
	sentMessages       []telegram.SendMessageParams
	deletedMessages    []int64
	chatActions        []telegram.ChatAction
	sentPhotos         []telegram.SendPhotoParams
	sentDocuments      []telegram.SendDocumentParams
	sentVideos         []telegram.SendVideoParams
	sentVisualGroups   [][]telegram.VisualInputMedia
	sentDocumentGroups [][]telegram.DocumentInputMedia
}

func newMockAPI() *mockTelegramAPI {
	return &mockTelegramAPI{
		meUser:    &telegram.User{ID: 1, IsBot: true, FirstName: "X-Images-Download", Username: "x_images_download_bot"},
		nextMsgID: 100,
	}
}

func (m *mockTelegramAPI) GetMe(_ context.Context) (*telegram.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getMeCalls++
	return m.meUser, nil
}

func (m *mockTelegramAPI) DeleteWebhook(_ context.Context, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteWHCalls++
	return nil
}

func (m *mockTelegramAPI) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]telegram.Update, error) {
	if m.getUpdatesFn != nil {
		return m.getUpdatesFn(ctx, offset, timeoutSec)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (m *mockTelegramAPI) SendMessage(_ context.Context, params telegram.SendMessageParams) (*telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextMsgID++
	m.sentMessages = append(m.sentMessages, params)
	return &telegram.Message{MessageID: m.nextMsgID}, nil
}

func (m *mockTelegramAPI) DeleteMessage(_ context.Context, _ int64, messageID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedMessages = append(m.deletedMessages, messageID)
	return nil
}

func (m *mockTelegramAPI) SendChatAction(_ context.Context, _ int64, action telegram.ChatAction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chatActions = append(m.chatActions, action)
	return nil
}

func (m *mockTelegramAPI) SendPhoto(_ context.Context, params telegram.SendPhotoParams) (*telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentPhotos = append(m.sentPhotos, params)
	m.nextMsgID++
	return &telegram.Message{MessageID: m.nextMsgID}, nil
}

func (m *mockTelegramAPI) SendDocument(ctx context.Context, params telegram.SendDocumentParams) (*telegram.Message, error) {
	m.mu.Lock()
	m.sentDocuments = append(m.sentDocuments, params)
	fn := m.sendDocumentFn
	m.nextMsgID++
	id := m.nextMsgID
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	return &telegram.Message{MessageID: id}, nil
}

func (m *mockTelegramAPI) SendVideo(_ context.Context, params telegram.SendVideoParams) (*telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentVideos = append(m.sentVideos, params)
	m.nextMsgID++
	return &telegram.Message{MessageID: m.nextMsgID}, nil
}

func (m *mockTelegramAPI) SendVisualMediaGroup(_ context.Context, _, _ int64, items []telegram.VisualInputMedia) ([]telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make([]telegram.VisualInputMedia, len(items))
	copy(copied, items)
	m.sentVisualGroups = append(m.sentVisualGroups, copied)
	msgs := make([]telegram.Message, len(items))
	for i := range items {
		m.nextMsgID++
		msgs[i] = telegram.Message{MessageID: m.nextMsgID}
	}
	return msgs, nil
}

func (m *mockTelegramAPI) SendDocumentMediaGroup(_ context.Context, _, _ int64, items []telegram.DocumentInputMedia) ([]telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make([]telegram.DocumentInputMedia, len(items))
	copy(copied, items)
	m.sentDocumentGroups = append(m.sentDocumentGroups, copied)
	msgs := make([]telegram.Message, len(items))
	for i := range items {
		m.nextMsgID++
		msgs[i] = telegram.Message{MessageID: m.nextMsgID}
	}
	return msgs, nil
}

type mockExtractor struct {
	extractFn func(ctx context.Context, targetURL string) (*models.ExtractedTweet, error)
}

func (m *mockExtractor) Extract(ctx context.Context, targetURL string) (*models.ExtractedTweet, error) {
	if m.extractFn != nil {
		return m.extractFn(ctx, targetURL)
	}
	return &models.ExtractedTweet{TweetID: "1", Provider: "fxtwitter"}, nil
}
func (m *mockExtractor) Close() {}

type mockDownloader struct {
	downloadFn func(ctx context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error)
}

func (m *mockDownloader) DownloadTweetMedia(ctx context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error) {
	if m.downloadFn != nil {
		return m.downloadFn(ctx, tweet, destDir)
	}
	return &models.DownloadBatchResult{}, nil
}
func (m *mockDownloader) Close() {}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestIsMessageAllowedAndWhitelistEnforcement(t *testing.T) {
	openCfg := config.Config{}
	if !isMessageAllowed(&telegram.Message{From: &telegram.User{ID: 999}}, openCfg) ||
		!isMessageAllowed(&telegram.Message{From: nil}, openCfg) {
		t.Fatal("empty allowlist should allow everyone")
	}

	restrictedCfg := config.Config{
		AllowedUserIDs: map[int64]struct{}{100: {}},
	}
	if !isMessageAllowed(&telegram.Message{From: &telegram.User{ID: 100}}, restrictedCfg) {
		t.Fatal("user 100 should be allowed")
	}
	if isMessageAllowed(&telegram.Message{From: &telegram.User{ID: 200}}, restrictedCfg) ||
		isMessageAllowed(&telegram.Message{From: nil}, restrictedCfg) {
		t.Fatal("unauthorized or missing user should be denied")
	}

	api := newMockAPI()
	b := New(restrictedCfg, api, &mockExtractor{}, &mockDownloader{}, discardLogger())

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 1,
		Message: &telegram.Message{
			MessageID: 10,
			From:      &telegram.User{ID: 200},
			Chat:      &telegram.Chat{ID: 200, Type: "private"},
			Text:      "/start",
		},
	})
	if len(api.sentMessages) != 1 || api.sentMessages[0].Text != unauthorizedMessage {
		t.Fatalf("private unauthorized messages = %+v", api.sentMessages)
	}

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 2,
		Message: &telegram.Message{
			MessageID: 11,
			From:      &telegram.User{ID: 200},
			Chat:      &telegram.Chat{ID: -500, Type: "supergroup"},
			Text:      "/start",
		},
	})
	if len(api.sentMessages) != 1 {
		t.Fatalf("group unauthorized should be ignored, got %d messages", len(api.sentMessages))
	}
}

func TestSendExtractedMediaPureDelivery(t *testing.T) {
	t.Run("single photo uses SendPhoto with empty caption and nil ReplyMarkup", func(t *testing.T) {
		api := newMockAPI()
		batch := &models.DownloadBatchResult{
			Downloaded: []models.DownloadedMedia{
				{
					Item:     models.MediaItem{MediaType: models.MediaTypePhoto},
					FilePath: "/tmp/42_00.jpg",
				},
			},
		}
		if err := sendExtractedMedia(context.Background(), api, 1, 2, batch); err != nil {
			t.Fatalf("sendExtractedMedia: %v", err)
		}
		if len(api.sentPhotos) != 1 || len(api.sentDocuments) != 0 || len(api.sentVideos) != 0 || len(api.sentVisualGroups) != 0 || len(api.sentDocumentGroups) != 0 || len(api.sentMessages) != 0 {
			t.Fatalf("unexpected calls: photos=%d docs=%d videos=%d visGroups=%d docGroups=%d msgs=%d",
				len(api.sentPhotos), len(api.sentDocuments), len(api.sentVideos), len(api.sentVisualGroups), len(api.sentDocumentGroups), len(api.sentMessages))
		}
		p := api.sentPhotos[0]
		if p.FilePath != "/tmp/42_00.jpg" || p.Filename != "42_00.jpg" || p.Caption != "" || p.ParseMode != telegram.ParseModeNone || p.ReplyMarkup != nil {
			t.Errorf("unexpected photo params: %+v", p)
		}
	})

	t.Run("single GIF uses SendDocument with DisableContentTypeDetection and empty caption", func(t *testing.T) {
		api := newMockAPI()
		batch := &models.DownloadBatchResult{
			Downloaded: []models.DownloadedMedia{
				{
					Item: models.MediaItem{
						MediaType:       models.MediaTypeGIF,
						Width:           640,
						Height:          480,
						DurationSeconds: 3.6,
					},
					FilePath:      "/tmp/42_gif.gif",
					ThumbnailPath: "/tmp/42_gif_thumb.jpg",
				},
			},
		}
		if err := sendExtractedMedia(context.Background(), api, 1, 2, batch); err != nil {
			t.Fatalf("sendExtractedMedia: %v", err)
		}
		if len(api.sentDocuments) != 1 || len(api.sentVideos) != 0 || len(api.sentPhotos) != 0 || len(api.sentDocumentGroups) != 0 || len(api.sentMessages) != 0 {
			t.Fatalf("unexpected calls: docs=%d videos=%d photos=%d docGroups=%d msgs=%d",
				len(api.sentDocuments), len(api.sentVideos), len(api.sentPhotos), len(api.sentDocumentGroups), len(api.sentMessages))
		}
		d := api.sentDocuments[0]
		if d.FilePath != "/tmp/42_gif.gif" || d.Filename != "42_gif.gif" || d.ThumbnailPath != "/tmp/42_gif_thumb.jpg" ||
			!d.DisableContentTypeDetection || d.Caption != "" || d.ParseMode != telegram.ParseModeNone || d.ReplyMarkup != nil {
			t.Errorf("unexpected document params: %+v", d)
		}
	})

	t.Run("single video uses SendVideo with streaming metadata and empty caption", func(t *testing.T) {
		api := newMockAPI()
		batch := &models.DownloadBatchResult{
			Downloaded: []models.DownloadedMedia{
				{
					Item: models.MediaItem{
						MediaType:       models.MediaTypeVideo,
						Width:           1920,
						Height:          1080,
						DurationSeconds: 29.8,
					},
					FilePath:      "/tmp/42_hd.mp4",
					ThumbnailPath: "/tmp/42_thumb.jpg",
				},
			},
		}
		if err := sendExtractedMedia(context.Background(), api, 1, 2, batch); err != nil {
			t.Fatalf("sendExtractedMedia: %v", err)
		}
		if len(api.sentVideos) != 1 || len(api.sentPhotos) != 0 || len(api.sentDocuments) != 0 || len(api.sentMessages) != 0 {
			t.Fatalf("unexpected calls: videos=%d photos=%d docs=%d msgs=%d",
				len(api.sentVideos), len(api.sentPhotos), len(api.sentDocuments), len(api.sentMessages))
		}
		v := api.sentVideos[0]
		if !v.SupportsStreaming || v.FilePath != "/tmp/42_hd.mp4" || v.Filename != "42_hd.mp4" ||
			v.ThumbnailPath != "/tmp/42_thumb.jpg" || v.Width != 1920 || v.Height != 1080 || v.Duration != 30 ||
			v.Caption != "" || v.ParseMode != telegram.ParseModeNone || v.ReplyMarkup != nil {
			t.Errorf("unexpected video params: %+v", v)
		}
	})

	t.Run("multiple GIFs use SendDocumentMediaGroup with DisableContentTypeDetection and chunking", func(t *testing.T) {
		api := newMockAPI()
		batch := &models.DownloadBatchResult{
			Downloaded: []models.DownloadedMedia{
				{
					Item:          models.MediaItem{MediaType: models.MediaTypeGIF},
					FilePath:      "/tmp/42_00.gif",
					ThumbnailPath: "/tmp/42_00_thumb.jpg",
				},
				{
					Item:          models.MediaItem{MediaType: models.MediaTypeGIF},
					FilePath:      "/tmp/42_01.gif",
					ThumbnailPath: "/tmp/42_01_thumb.jpg",
				},
			},
		}
		if err := sendExtractedMedia(context.Background(), api, 1, 2, batch); err != nil {
			t.Fatalf("sendExtractedMedia multiple GIFs: %v", err)
		}
		if len(api.sentDocumentGroups) != 1 || len(api.sentDocuments) != 0 || len(api.sentPhotos) != 0 || len(api.sentVideos) != 0 || len(api.sentMessages) != 0 {
			t.Fatalf("unexpected calls: docGroups=%d docs=%d photos=%d videos=%d msgs=%d",
				len(api.sentDocumentGroups), len(api.sentDocuments), len(api.sentPhotos), len(api.sentVideos), len(api.sentMessages))
		}
		grp := api.sentDocumentGroups[0]
		if len(grp) != 2 {
			t.Fatalf("group len = %d, want 2", len(grp))
		}
		for i, item := range grp {
			if !item.DisableContentTypeDetection || item.ThumbnailPath == "" {
				t.Errorf("gif item[%d] = %+v", i, item)
			}
		}

		elevenGIFs := &models.DownloadBatchResult{
			Downloaded: make([]models.DownloadedMedia, 11),
		}
		for i := range elevenGIFs.Downloaded {
			elevenGIFs.Downloaded[i] = models.DownloadedMedia{
				Item:     models.MediaItem{MediaType: models.MediaTypeGIF},
				FilePath: fmt.Sprintf("/tmp/gif_%02d.gif", i),
			}
		}
		api2 := newMockAPI()
		if err := sendExtractedMedia(context.Background(), api2, 1, 2, elevenGIFs); err != nil {
			t.Fatalf("sendExtractedMedia 11 GIFs: %v", err)
		}
		if len(api2.sentDocumentGroups) != 1 || len(api2.sentDocumentGroups[0]) != 10 {
			t.Fatalf("expected 1 document media group of 10, got %d groups", len(api2.sentDocumentGroups))
		}
		if len(api2.sentDocuments) != 1 || !api2.sentDocuments[0].DisableContentTypeDetection || api2.sentDocuments[0].Caption != "" {
			t.Fatalf("expected 1 trailing SendDocument, got %+v", api2.sentDocuments)
		}
	})

	t.Run("unsupported media type returns error instead of falling through to SendVideo", func(t *testing.T) {
		api := newMockAPI()
		batch := &models.DownloadBatchResult{
			Downloaded: []models.DownloadedMedia{
				{Item: models.MediaItem{MediaType: "audio"}, FilePath: "/tmp/a.mp3"},
			},
		}
		if err := sendExtractedMedia(context.Background(), api, 1, 2, batch); err == nil {
			t.Fatal("expected error for unsupported media type")
		}
		if len(api.sentVideos) != 0 {
			t.Fatal("unsupported media type must not fall through to SendVideo")
		}
	})
}

func TestSendExtractedMediaMixedPartitioningAndChunking(t *testing.T) {
	batch := &models.DownloadBatchResult{
		Downloaded: []models.DownloadedMedia{
			{
				Item:     models.MediaItem{MediaType: models.MediaTypePhoto},
				FilePath: "/tmp/88_00.jpg",
			},
			{
				Item:     models.MediaItem{MediaType: models.MediaTypePhoto},
				FilePath: "/tmp/88_01.jpg",
			},
			{
				Item: models.MediaItem{
					MediaType:       models.MediaTypeGIF,
					Width:           500,
					Height:          500,
					DurationSeconds: 2.4,
				},
				FilePath:      "/tmp/88_02.gif",
				ThumbnailPath: "/tmp/88_02_thumb.jpg",
			},
			{
				Item: models.MediaItem{
					MediaType:       models.MediaTypeVideo,
					Width:           1280,
					Height:          720,
					DurationSeconds: 18.0,
				},
				FilePath:      "/tmp/88_03.mp4",
				ThumbnailPath: "/tmp/88_03_thumb.jpg",
			},
		},
	}

	api := newMockAPI()
	if err := sendExtractedMedia(context.Background(), api, 10, 20, batch); err != nil {
		t.Fatalf("sendExtractedMedia: %v", err)
	}
	if len(api.sentVisualGroups) != 1 {
		t.Fatalf("visual groups = %d, want 1", len(api.sentVisualGroups))
	}
	if len(api.sentDocuments) != 1 {
		t.Fatalf("documents = %d, want 1", len(api.sentDocuments))
	}
	if len(api.sentMessages) != 0 {
		t.Fatalf("unexpected text messages: %+v", api.sentMessages)
	}

	grp := api.sentVisualGroups[0]
	if len(grp) != 3 {
		t.Fatalf("visual group len = %d, want 3 (2 photos + 1 video)", len(grp))
	}
	if grp[0].MediaType() != "photo" || grp[0].FilePath() != "/tmp/88_00.jpg" || grp[0].Filename() != "88_00.jpg" {
		t.Errorf("item[0] = %+v", grp[0])
	}
	if grp[1].MediaType() != "photo" || grp[1].FilePath() != "/tmp/88_01.jpg" {
		t.Errorf("item[1] = %+v", grp[1])
	}
	if grp[2].MediaType() != "video" || !grp[2].SupportsStreaming() || grp[2].ThumbnailPath() != "/tmp/88_03_thumb.jpg" ||
		grp[2].Width() != 1280 || grp[2].Height() != 720 || grp[2].Duration() != 18 {
		t.Errorf("item[2] = %+v", grp[2])
	}

	gifDoc := api.sentDocuments[0]
	if gifDoc.FilePath != "/tmp/88_02.gif" || gifDoc.Filename != "88_02.gif" || gifDoc.ThumbnailPath != "/tmp/88_02_thumb.jpg" ||
		!gifDoc.DisableContentTypeDetection || gifDoc.Caption != "" || gifDoc.ParseMode != telegram.ParseModeNone || gifDoc.ReplyMarkup != nil {
		t.Errorf("gif document = %+v", gifDoc)
	}

	elevenBatch := &models.DownloadBatchResult{
		Downloaded: make([]models.DownloadedMedia, 11),
	}
	for i := range elevenBatch.Downloaded {
		elevenBatch.Downloaded[i] = models.DownloadedMedia{
			Item:     models.MediaItem{MediaType: models.MediaTypePhoto},
			FilePath: fmt.Sprintf("/tmp/88_%02d.jpg", i),
		}
	}
	api2 := newMockAPI()
	if err := sendExtractedMedia(context.Background(), api2, 10, 20, elevenBatch); err != nil {
		t.Fatalf("sendExtractedMedia 11 items: %v", err)
	}
	if len(api2.sentVisualGroups) != 1 || len(api2.sentVisualGroups[0]) != 10 {
		t.Fatalf("expected 1 media group of 10 items, got %d groups", len(api2.sentVisualGroups))
	}
	if len(api2.sentPhotos) != 1 {
		t.Fatalf("expected 1 trailing single SendPhoto, got %d", len(api2.sentPhotos))
	}
	if api2.sentPhotos[0].Caption != "" || api2.sentPhotos[0].ReplyMarkup != nil {
		t.Errorf("trailing single chunk photo should have empty caption and nil ReplyMarkup: %+v", api2.sentPhotos[0])
	}
}

func TestDLCommandChatActionsAndOversizedDirectLinks(t *testing.T) {
	t.Run("all-photo tweet sends upload_photo and SendPhoto plus oversized button", func(t *testing.T) {
		api := newMockAPI()
		ext := &mockExtractor{
			extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
				return &models.ExtractedTweet{
					TweetID:  "555",
					Provider: "fxtwitter",
					Media: []models.MediaItem{
						{MediaType: models.MediaTypePhoto, URL: "https://pbs.twimg.com/media/a.jpg?name=orig"},
					},
				}, nil
			},
		}
		dl := &mockDownloader{
			downloadFn: func(_ context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error) {
				if !strings.HasPrefix(filepath.Base(destDir), "x_images_download_") {
					t.Errorf("temp dir = %q, want prefix x_images_download_", destDir)
				}
				p := filepath.Join(destDir, "555_00.jpg")
				_ = os.WriteFile(p, []byte("photo-bytes"), 0o600)
				return &models.DownloadBatchResult{
					Downloaded: []models.DownloadedMedia{
						{Item: tweet.Media[0], FilePath: p},
					},
					Oversized: []models.OversizedMedia{
						{
							Item:          models.MediaItem{MediaType: models.MediaTypeVideo},
							BestURL:       "https://video.twimg.com/huge.mp4",
							EstimatedSize: 90 * 1024 * 1024,
						},
					},
				}, nil
			},
		}

		b := New(config.Config{}, api, ext, dl, discardLogger())
		b.setBotUsername("x_images_download_bot")

		b.handleUpdate(context.Background(), telegram.Update{
			UpdateID: 1,
			Message: &telegram.Message{
				MessageID: 50,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: 7, Type: "private"},
				Text:      "/dl@x_images_download_bot",
				ReplyToMessage: &telegram.Message{
					MessageID: 49,
					Text:      "看这张图 https://x.com/artist/status/555",
				},
			},
		})

		if len(api.chatActions) != 1 || api.chatActions[0] != telegram.ChatActionUploadPhoto {
			t.Errorf("chatActions = %v, want [upload_photo]", api.chatActions)
		}
		if len(api.sentPhotos) != 1 {
			t.Fatalf("expected 1 SendPhoto, got %d", len(api.sentPhotos))
		}
		if api.sentPhotos[0].Caption != "" || api.sentPhotos[0].ReplyMarkup != nil {
			t.Errorf("photo should have empty caption and nil ReplyMarkup: %+v", api.sentPhotos[0])
		}
		if len(api.deletedMessages) != 1 {
			t.Errorf("temporary status message not deleted, deletedMessages=%v", api.deletedMessages)
		}

		foundOversized := false
		for _, m := range api.sentMessages {
			if strings.Contains(m.Text, "超过 Telegram 50 MB 上传限制") && m.ReplyMarkup != nil {
				for _, row := range m.ReplyMarkup.InlineKeyboard {
					for _, btn := range row {
						if strings.Contains(btn.URL, "x.com") || strings.Contains(btn.Text, "推文") {
							t.Errorf("oversized markup should not contain tweet link button: %+v", btn)
						}
						if btn.Text == "📥 原画直链" && btn.URL == "https://video.twimg.com/huge.mp4" {
							foundOversized = true
						}
					}
				}
			}
		}
		if !foundOversized {
			t.Errorf("oversized direct-link message/button not found in %+v", api.sentMessages)
		}
	})

	t.Run("all-GIF tweet sends upload_document and SendDocument", func(t *testing.T) {
		api := newMockAPI()
		ext := &mockExtractor{
			extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
				return &models.ExtractedTweet{
					TweetID:  "557",
					Provider: "fxtwitter",
					Media: []models.MediaItem{
						{MediaType: models.MediaTypeGIF, URL: "https://video.twimg.com/tweet_video/g.mp4"},
					},
				}, nil
			},
		}
		dl := &mockDownloader{
			downloadFn: func(_ context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error) {
				p := filepath.Join(destDir, "557_00.gif")
				_ = os.WriteFile(p, []byte("GIF89a"), 0o600)
				return &models.DownloadBatchResult{
					Downloaded: []models.DownloadedMedia{
						{Item: tweet.Media[0], FilePath: p},
					},
				}, nil
			},
		}

		b := New(config.Config{}, api, ext, dl, discardLogger())
		b.handleUpdate(context.Background(), telegram.Update{
			UpdateID: 2,
			Message: &telegram.Message{
				MessageID: 52,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: 7, Type: "private"},
				Text:      "https://x.com/gifcreator/status/557",
			},
		})
		if len(api.chatActions) != 1 || api.chatActions[0] != telegram.ChatActionUploadDocument {
			t.Errorf("chatActions = %v, want [upload_document]", api.chatActions)
		}
		if len(api.sentDocuments) != 1 || !api.sentDocuments[0].DisableContentTypeDetection || api.sentDocuments[0].Caption != "" {
			t.Fatalf("expected 1 SendDocument with DisableContentTypeDetection and empty caption, got %+v", api.sentDocuments)
		}
	})

	t.Run("mixed photo and GIF tweet sends upload_video and separates photo from GIF document", func(t *testing.T) {
		api := newMockAPI()
		ext := &mockExtractor{
			extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
				return &models.ExtractedTweet{
					TweetID:  "556",
					Provider: "fxtwitter",
					Media: []models.MediaItem{
						{MediaType: models.MediaTypePhoto, URL: "https://pbs.twimg.com/media/a.jpg"},
						{MediaType: models.MediaTypeGIF, URL: "https://video.twimg.com/tweet_video/g.mp4"},
					},
				}, nil
			},
		}
		dl := &mockDownloader{
			downloadFn: func(_ context.Context, tweet *models.ExtractedTweet, destDir string) (*models.DownloadBatchResult, error) {
				p1 := filepath.Join(destDir, "556_00.jpg")
				p2 := filepath.Join(destDir, "556_01.gif")
				_ = os.WriteFile(p1, []byte("jpg"), 0o600)
				_ = os.WriteFile(p2, []byte("GIF89a"), 0o600)
				return &models.DownloadBatchResult{
					Downloaded: []models.DownloadedMedia{
						{Item: tweet.Media[0], FilePath: p1},
						{Item: tweet.Media[1], FilePath: p2},
					},
				}, nil
			},
		}

		b := New(config.Config{}, api, ext, dl, discardLogger())
		b.handleUpdate(context.Background(), telegram.Update{
			UpdateID: 3,
			Message: &telegram.Message{
				MessageID: 51,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: 7, Type: "private"},
				Text:      "https://x.com/creator/status/556",
			},
		})
		if len(api.chatActions) != 1 || api.chatActions[0] != telegram.ChatActionUploadVideo {
			t.Errorf("chatActions = %v, want [upload_video]", api.chatActions)
		}
		if len(api.sentPhotos) != 1 || len(api.sentDocuments) != 1 || len(api.sentVisualGroups) != 0 {
			t.Fatalf("expected 1 SendPhoto + 1 SendDocument + 0 media groups, got photos=%d docs=%d groups=%d",
				len(api.sentPhotos), len(api.sentDocuments), len(api.sentVisualGroups))
		}
		if !api.sentDocuments[0].DisableContentTypeDetection || api.sentDocuments[0].Caption != "" || api.sentPhotos[0].Caption != "" {
			t.Errorf("unexpected photo=%+v doc=%+v", api.sentPhotos[0], api.sentDocuments[0])
		}
	})
}

func TestProcessingErrorsRedactInternalsAndLogCorrelation(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	t.Run("download error does not leak temp paths or ffmpeg stderr to Telegram", func(t *testing.T) {
		logBuf.Reset()
		api := newMockAPI()
		ext := &mockExtractor{
			extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
				return &models.ExtractedTweet{
					TweetID:  "7001",
					Provider: "fxtwitter",
					Media:    []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: "https://video.twimg.com/tweet_video/x.mp4"}},
				}, nil
			},
		}
		dl := &mockDownloader{
			downloadFn: func(_ context.Context, _ *models.ExtractedTweet, _ string) (*models.DownloadBatchResult, error) {
				return nil, &models.DownloadError{
					Message: "failed to transcode /tmp/secret_x_images_download_999/7001_01.mp4",
					Err:     errors.New("ffmpeg stderr: codec internal failure"),
				}
			},
		}

		b := New(config.Config{}, api, ext, dl, logger)
		b.handleUpdate(context.Background(), telegram.Update{
			UpdateID: 77,
			Message: &telegram.Message{
				MessageID: 88,
				From:      &telegram.User{ID: 5},
				Chat:      &telegram.Chat{ID: 5, Type: "private"},
				Text:      "https://x.com/user/status/7001",
			},
		})

		if len(api.sentMessages) < 2 {
			t.Fatalf("expected status + error message, got %+v", api.sentMessages)
		}
		userErrMsg := api.sentMessages[len(api.sentMessages)-1].Text
		if userErrMsg != "❌ 媒体下载失败，请稍后重试。" {
			t.Fatalf("unexpected user error text: %q", userErrMsg)
		}
		if strings.Contains(userErrMsg, "/tmp/") || strings.Contains(userErrMsg, "ffmpeg") {
			t.Fatalf("user error message leaked internals: %q", userErrMsg)
		}

		logs := logBuf.String()
		for _, want := range []string{"update_id=77", "chat_id=5", "tweet_id=7001", "provider=fxtwitter", "/tmp/secret_x_images_download_999"} {
			if !strings.Contains(logs, want) {
				t.Errorf("internal logs missing %q:\n%s", want, logs)
			}
		}
	})

	t.Run("extraction error does not leak internal URLs to Telegram", func(t *testing.T) {
		logBuf.Reset()
		api := newMockAPI()
		ext := &mockExtractor{
			extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
				return nil, &models.ExtractionError{
					Message: "all providers failed: fxtwitter: dial tcp 10.0.0.1:443 refused",
				}
			},
		}

		b := New(config.Config{}, api, ext, &mockDownloader{}, logger)
		b.handleUpdate(context.Background(), telegram.Update{
			UpdateID: 78,
			Message: &telegram.Message{
				MessageID: 89,
				From:      &telegram.User{ID: 5},
				Chat:      &telegram.Chat{ID: 5, Type: "private"},
				Text:      "https://x.com/user/status/7002",
			},
		})

		userErrMsg := api.sentMessages[len(api.sentMessages)-1].Text
		if userErrMsg != "❌ 推文解析失败，请确认链接有效且推文公开可访问。" {
			t.Fatalf("unexpected user error text: %q", userErrMsg)
		}
		if !strings.Contains(logBuf.String(), "10.0.0.1") {
			t.Errorf("expected internal detail in logs: %s", logBuf.String())
		}
	})
}

func TestPerJobTimeoutCancelsHungUpdate(t *testing.T) {
	api := newMockAPI()
	delivered := false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	api.getUpdatesFn = func(pollCtx context.Context, _ int64, _ int) ([]telegram.Update, error) {
		if !delivered {
			delivered = true
			return []telegram.Update{
				{
					UpdateID: 1,
					Message: &telegram.Message{
						MessageID: 10,
						From:      &telegram.User{ID: 1},
						Chat:      &telegram.Chat{ID: 1, Type: "private"},
						Text:      "https://x.com/user/status/999",
					},
				},
			}, nil
		}
		<-pollCtx.Done()
		return nil, pollCtx.Err()
	}

	timedOut := make(chan struct{})
	ext := &mockExtractor{
		extractFn: func(jobCtx context.Context, _ string) (*models.ExtractedTweet, error) {
			<-jobCtx.Done()
			close(timedOut)
			return nil, &models.ExtractionError{Message: "cancelled", Err: jobCtx.Err()}
		},
	}

	b := New(config.Config{MaxConcurrentJobs: 1}, api, ext, &mockDownloader{}, discardLogger())
	b.jobTimeout = 80 * time.Millisecond
	b.shutdownGrace = 2 * time.Second

	runDone := make(chan error, 1)
	go func() {
		runDone <- b.Run(ctx)
	}()

	select {
	case <-timedOut:
	case <-time.After(2 * time.Second):
		t.Fatal("hung job was not cancelled by per-job timeout")
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}

	foundTimeoutMsg := false
	for _, m := range api.sentMessages {
		if strings.Contains(m.Text, "处理超时") {
			foundTimeoutMsg = true
			break
		}
	}
	if !foundTimeoutMsg {
		t.Fatalf("expected timeout reply to user, got %+v", api.sentMessages)
	}
}

func TestRunDeterministicExponentialBackoff(t *testing.T) {
	api := newMockAPI()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempt int
	api.getUpdatesFn = func(_ context.Context, _ int64, _ int) ([]telegram.Update, error) {
		attempt++
		switch attempt {
		case 1, 2, 3, 4:
			return nil, errors.New("temporary network outage")
		case 5:
			return nil, nil
		case 6:
			return nil, errors.New("second outage after reset")
		default:
			cancel()
			return nil, context.Canceled
		}
	}

	var sleeps []time.Duration
	b := New(config.Config{}, api, &mockExtractor{}, &mockDownloader{}, discardLogger())
	b.initialBackoff = 1 * time.Second
	b.maxBackoff = 5 * time.Second
	b.sleepFn = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	if err := b.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		5 * time.Second,
		1 * time.Second,
	}
	if !reflect.DeepEqual(sleeps, want) {
		t.Fatalf("backoff durations = %v, want %v", sleeps, want)
	}
}

func TestNonPrivateMessagesIgnored(t *testing.T) {
	var extractedURLs []string
	ext := &mockExtractor{
		extractFn: func(_ context.Context, targetURL string) (*models.ExtractedTweet, error) {
			extractedURLs = append(extractedURLs, targetURL)
			return nil, models.ErrNoMediaFound
		},
	}

	api := newMockAPI()
	b := New(config.Config{}, api, ext, &mockDownloader{}, discardLogger())
	b.setBotUsername("x_images_download_bot")

	updates := []telegram.Update{
		{UpdateID: 1, Message: nil},
		{UpdateID: 2, Message: &telegram.Message{MessageID: 1, Chat: nil, Text: "https://x.com/user/status/100"}},
		{
			UpdateID: 3,
			Message: &telegram.Message{
				MessageID: 2,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: -100, Type: "group"},
				Text:      "https://x.com/user/status/111",
			},
		},
		{
			UpdateID: 4,
			Message: &telegram.Message{
				MessageID: 3,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: -200, Type: "supergroup"},
				Text:      "@x_images_download_bot 帮我下载",
				ReplyToMessage: &telegram.Message{
					MessageID: 2,
					Text:      "https://x.com/user/status/222",
				},
			},
		},
		{
			UpdateID: 5,
			Message: &telegram.Message{
				MessageID: 4,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: -200, Type: "supergroup"},
				Text:      "/dl https://x.com/user/status/333",
			},
		},
		{
			UpdateID: 6,
			Message: &telegram.Message{
				MessageID: 5,
				From:      &telegram.User{ID: 7},
				Chat:      &telegram.Chat{ID: -200, Type: "supergroup"},
				Text:      "/start",
			},
		},
		{
			UpdateID: 7,
			Message: &telegram.Message{
				MessageID: 6,
				Chat:      &telegram.Chat{ID: -300, Type: "channel"},
				Text:      "https://x.com/user/status/444",
			},
		},
		{
			UpdateID: 8,
			Message: &telegram.Message{
				MessageID: 7,
				Chat:      &telegram.Chat{ID: 99, Type: ""},
				Text:      "https://x.com/user/status/555",
			},
		},
	}

	for _, upd := range updates {
		b.handleUpdate(context.Background(), upd)
	}

	if len(extractedURLs) != 0 {
		t.Fatalf("non-private updates should not trigger extraction, extracted=%v", extractedURLs)
	}
	if len(api.sentMessages) != 0 || len(api.chatActions) != 0 || len(api.sentPhotos) != 0 || len(api.sentVideos) != 0 || len(api.sentDocuments) != 0 || len(api.sentVisualGroups) != 0 || len(api.sentDocumentGroups) != 0 {
		t.Fatalf("non-private updates should produce zero API replies, sentMessages=%+v", api.sentMessages)
	}
}

func TestRunConcurrentBoundedSemaphoreAndGracefulDrain(t *testing.T) {
	const (
		maxJobs      = 3
		totalUpdates = 9
	)

	var active atomic.Int32
	var maxObserved atomic.Int32
	var completed atomic.Int32

	allDone := make(chan struct{})
	deliveredBatch := false

	api := newMockAPI()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	api.getUpdatesFn = func(pollCtx context.Context, _ int64, _ int) ([]telegram.Update, error) {
		if !deliveredBatch {
			deliveredBatch = true
			updates := make([]telegram.Update, totalUpdates)
			for i := 0; i < totalUpdates; i++ {
				updates[i] = telegram.Update{
					UpdateID: int64(i + 1),
					Message: &telegram.Message{
						MessageID: int64(100 + i),
						From:      &telegram.User{ID: 1},
						Chat:      &telegram.Chat{ID: 1, Type: "private"},
						Text:      "https://x.com/user/status/9000",
					},
				}
			}
			return updates, nil
		}
		<-pollCtx.Done()
		return nil, pollCtx.Err()
	}

	ext := &mockExtractor{
		extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
			cur := active.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			active.Add(-1)
			if completed.Add(1) == totalUpdates {
				close(allDone)
			}
			return nil, models.ErrNoMediaFound
		},
	}

	b := New(config.Config{MaxConcurrentJobs: maxJobs}, api, ext, &mockDownloader{}, discardLogger())
	b.initialBackoff = 5 * time.Millisecond
	b.shutdownGrace = 5 * time.Second

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- b.Run(ctx)
	}()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for concurrent updates (completed=%d)", completed.Load())
	}

	cancel()

	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("Run() returned unexpected error on graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run() did not exit cleanly after ctx cancel")
	}

	if api.getMeCalls != 1 || api.deleteWHCalls != 1 {
		t.Errorf("startup calls: getMe=%d deleteWebhook=%d, want 1 and 1", api.getMeCalls, api.deleteWHCalls)
	}
	if peak := maxObserved.Load(); peak > maxJobs {
		t.Errorf("max concurrent jobs = %d, exceeded MaxConcurrentJobs=%d", peak, maxJobs)
	}
	if peak := maxObserved.Load(); peak < 2 {
		t.Errorf("expected concurrent execution (>=2), got maxObserved=%d", peak)
	}
	if completed.Load() != totalUpdates {
		t.Errorf("completed = %d, want %d", completed.Load(), totalUpdates)
	}
}

func TestRunDrainsInFlightJobsOnCancel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	delivered := false

	api := newMockAPI()
	ctx, cancel := context.WithCancel(context.Background())

	api.getUpdatesFn = func(pollCtx context.Context, _ int64, _ int) ([]telegram.Update, error) {
		if !delivered {
			delivered = true
			return []telegram.Update{
				{
					UpdateID: 1,
					Message: &telegram.Message{
						MessageID: 10,
						From:      &telegram.User{ID: 1},
						Chat:      &telegram.Chat{ID: 1, Type: "private"},
						Text:      "https://x.com/user/status/777",
					},
				},
			}, nil
		}
		<-pollCtx.Done()
		return nil, pollCtx.Err()
	}

	ext := &mockExtractor{
		extractFn: func(_ context.Context, _ string) (*models.ExtractedTweet, error) {
			close(started)
			<-release
			finished.Store(true)
			return nil, models.ErrNoMediaFound
		},
	}

	b := New(config.Config{MaxConcurrentJobs: 2}, api, ext, &mockDownloader{}, discardLogger())
	b.shutdownGrace = 5 * time.Second

	runDone := make(chan error, 1)
	go func() {
		runDone <- b.Run(ctx)
	}()

	<-started
	cancel()

	select {
	case err := <-runDone:
		t.Fatalf("Run() returned prematurely before in-flight job drained (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run() did not finish after in-flight job completed")
	}

	if !finished.Load() {
		t.Fatal("in-flight job did not finish before Run() returned")
	}
}

func TestCommandsHelpDLAndEntities(t *testing.T) {
	api := newMockAPI()
	var gotURLs []string
	ext := &mockExtractor{
		extractFn: func(_ context.Context, targetURL string) (*models.ExtractedTweet, error) {
			gotURLs = append(gotURLs, targetURL)
			return nil, models.ErrNoMediaFound
		},
	}
	b := New(config.Config{}, api, ext, &mockDownloader{}, discardLogger())
	b.setBotUsername("x_images_download_bot")

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 1,
		Message: &telegram.Message{
			MessageID: 1,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "/start@x_images_download_bot",
		},
	})
	if len(api.sentMessages) != 1 {
		t.Fatalf("/start help reply = %+v", api.sentMessages)
	}
	reply := api.sentMessages[0].Text
	for _, want := range []string{"X-Images-Download", "高清图片", "多图相册", ".gif", "相册", "视频", "/start", "/help", "/dl"} {
		if !strings.Contains(reply, want) {
			t.Errorf("/start help missing %q: %s", want, reply)
		}
	}

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 2,
		Message: &telegram.Message{
			MessageID: 2,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "你好世界",
		},
	})
	if len(api.sentMessages) != 2 || !strings.Contains(api.sentMessages[1].Text, "未识别到支持") {
		t.Fatalf("private non-X prompt = %+v", api.sentMessages)
	}

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 3,
		Message: &telegram.Message{
			MessageID: 3,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "/dl 点击这里",
			Entities: []telegram.MessageEntity{
				{Type: "text_link", Offset: 4, Length: 4, URL: "https://x.com/entity/status/12345"},
			},
		},
	})
	if len(gotURLs) != 1 || gotURLs[0] != "https://x.com/entity/status/12345" {
		t.Fatalf("entity extracted URLs = %v, want [https://x.com/entity/status/12345]", gotURLs)
	}

	prevMsgs := len(api.sentMessages)
	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 4,
		Message: &telegram.Message{
			MessageID: 4,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "/dl",
		},
	})
	if len(api.sentMessages) != prevMsgs+1 || !strings.Contains(api.sentMessages[len(api.sentMessages)-1].Text, "/dl https://x.com") {
		t.Fatalf("missing usage reply for empty /dl: %+v", api.sentMessages[prevMsgs:])
	}

	prevURLs := len(gotURLs)
	prevMsgs = len(api.sentMessages)
	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 5,
		Message: &telegram.Message{
			MessageID: 5,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "/unknown https://x.com/entity/status/99999",
		},
	})
	if len(gotURLs) != prevURLs || len(api.sentMessages) != prevMsgs {
		t.Errorf("unsupported command should be ignored: urls=%v msgs=%d", gotURLs, len(api.sentMessages))
	}

	b.handleUpdate(context.Background(), telegram.Update{
		UpdateID: 6,
		Message: &telegram.Message{
			MessageID: 6,
			Chat:      &telegram.Chat{ID: 1, Type: "private"},
			Text:      "/help@otherbot",
		},
	})
	if len(api.sentMessages) != prevMsgs {
		t.Errorf("command targeting @otherbot should be ignored: msgs=%d", len(api.sentMessages))
	}
}
