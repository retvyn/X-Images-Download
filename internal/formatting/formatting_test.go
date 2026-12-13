package formatting

import (
	"strings"
	"testing"

	"x-images-download/internal/models"
)

func TestFormatFileSize(t *testing.T) {
	sizes := []struct {
		bytes int64
		want  string
	}{
		{-1, "未知大小"},
		{0, "0 B"},
		{512, "512 B"},
		{1536, "1.5 KB"},
		{52 * 1024 * 1024, "52.00 MB"},
		{2 * 1024 * 1024 * 1024, "2.00 GB"},
	}
	for _, tc := range sizes {
		if got := formatFileSize(tc.bytes); got != tc.want {
			t.Errorf("formatFileSize(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}

func TestBuildOversizedMarkup(t *testing.T) {
	t.Run("empty or invalid urls returns nil", func(t *testing.T) {
		if got := BuildOversizedMarkup(nil); got != nil {
			t.Fatalf("nil oversized = %#v, want nil", got)
		}
		if got := BuildOversizedMarkup([]models.OversizedMedia{
			{BestURL: "ftp://example.com/file.mp4"},
			{BestURL: "   ", Item: models.MediaItem{URL: "not-a-url"}},
		}); got != nil {
			t.Fatalf("invalid urls = %#v, want nil", got)
		}
	})

	t.Run("single oversized url uses unlabeled button", func(t *testing.T) {
		markup := BuildOversizedMarkup([]models.OversizedMedia{
			{BestURL: "https://video.twimg.com/hd.mp4"},
		})
		if markup == nil || len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 1 {
			t.Fatalf("unexpected markup: %#v", markup)
		}
		btn := markup.InlineKeyboard[0][0]
		if btn.Text != "📥 原画直链" || btn.URL != "https://video.twimg.com/hd.mp4" {
			t.Errorf("button = %+v", btn)
		}
	})

	t.Run("fallback to item url deduplicates and wraps 2 per row", func(t *testing.T) {
		markup := BuildOversizedMarkup([]models.OversizedMedia{
			{BestURL: "https://video.twimg.com/1.mp4"},
			{BestURL: " https://video.twimg.com/1.mp4 "},
			{BestURL: "", Item: models.MediaItem{URL: "https://video.twimg.com/2.mp4"}},
			{BestURL: "https://video.twimg.com/3.mp4"},
		})
		if markup == nil || len(markup.InlineKeyboard) != 2 {
			t.Fatalf("unexpected rows: %#v", markup)
		}
		if len(markup.InlineKeyboard[0]) != 2 || len(markup.InlineKeyboard[1]) != 1 {
			t.Fatalf("unexpected row widths: %#v", markup.InlineKeyboard)
		}
		if markup.InlineKeyboard[0][0].Text != "📥 原画直链 #1" || markup.InlineKeyboard[0][0].URL != "https://video.twimg.com/1.mp4" {
			t.Errorf("row[0][0] = %+v", markup.InlineKeyboard[0][0])
		}
		if markup.InlineKeyboard[0][1].Text != "📥 原画直链 #2" || markup.InlineKeyboard[0][1].URL != "https://video.twimg.com/2.mp4" {
			t.Errorf("row[0][1] = %+v", markup.InlineKeyboard[0][1])
		}
		if markup.InlineKeyboard[1][0].Text != "📥 原画直链 #3" || markup.InlineKeyboard[1][0].URL != "https://video.twimg.com/3.mp4" {
			t.Errorf("row[1][0] = %+v", markup.InlineKeyboard[1][0])
		}
		for _, row := range markup.InlineKeyboard {
			for _, btn := range row {
				if strings.Contains(btn.Text, "推文") {
					t.Errorf("unexpected source tweet button: %+v", btn)
				}
			}
		}
	})
}

func TestBuildOversizedMessage(t *testing.T) {
	oversized := []models.OversizedMedia{
		{
			Item:          models.MediaItem{MediaType: models.MediaTypeVideo},
			BestURL:       "https://video.twimg.com/big.mp4",
			EstimatedSize: 75 * 1024 * 1024,
		},
		{
			Item:          models.MediaItem{MediaType: models.MediaTypeGIF},
			BestURL:       "https://video.twimg.com/tweet_video/big.mp4",
			EstimatedSize: 55 * 1024 * 1024,
		},
		{
			Item:          models.MediaItem{MediaType: models.MediaTypePhoto},
			BestURL:       "https://pbs.twimg.com/media/big.png",
			EstimatedSize: 0,
		},
		{
			Item:          models.MediaItem{MediaType: ""},
			BestURL:       "https://pbs.twimg.com/media/unknown.bin",
			EstimatedSize: 0,
		},
	}

	msg := BuildOversizedMessage(oversized, 50)
	for _, want := range []string{
		"⚠️ <b>有 4 个媒体文件超过 Telegram 50 MB 上传限制</b>",
		"• #1 (VIDEO，约 75.00 MB)",
		"• #2 (GIF，约 55.00 MB)",
		"• #3 (PHOTO)",
		"• #4 (MEDIA)",
		"请点击下方 <b>📥 原画直链</b> 按钮直接下载。",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("oversized message missing %q\ngot: %s", want, msg)
		}
	}
	if strings.Contains(msg, "@") {
		t.Errorf("oversized message should not include author handle: %s", msg)
	}
}
