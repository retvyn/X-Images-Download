package formatting

import (
	"fmt"
	"html"
	"net/url"
	"strings"

	"x-images-download/internal/models"
	"x-images-download/internal/telegram"
)

func isHTTPURL(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return false
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

func formatFileSize(bytes int64) string {
	if bytes < 0 {
		return "未知大小"
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case bytes < kb:
		return fmt.Sprintf("%d B", bytes)
	case bytes < mb:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
	case bytes < gb:
		return fmt.Sprintf("%.2f MB", float64(bytes)/float64(mb))
	default:
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(gb))
	}
}

func mediaTypeLabel(mt models.MediaType) string {
	switch mt {
	case models.MediaTypePhoto:
		return "PHOTO"
	case models.MediaTypeGIF:
		return "GIF"
	case models.MediaTypeVideo:
		return "VIDEO"
	default:
		return "MEDIA"
	}
}

func BuildOversizedMarkup(oversized []models.OversizedMedia) *telegram.InlineKeyboardMarkup {
	var directURLs []string
	seen := make(map[string]struct{})
	addURL := func(raw string) {
		cleaned := strings.TrimSpace(raw)
		if !isHTTPURL(cleaned) {
			return
		}
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		directURLs = append(directURLs, cleaned)
	}

	for _, ov := range oversized {
		candidate := strings.TrimSpace(ov.BestURL)
		if candidate == "" {
			candidate = ov.Item.URL
		}
		addURL(candidate)
	}

	if len(directURLs) == 0 {
		return nil
	}

	buttons := make([]telegram.InlineKeyboardButton, 0, len(directURLs))
	for i, u := range directURLs {
		label := "📥 原画直链"
		if len(directURLs) > 1 {
			label = fmt.Sprintf("📥 原画直链 #%d", i+1)
		}
		buttons = append(buttons, telegram.InlineKeyboardButton{
			Text: label,
			URL:  u,
		})
	}

	var rows [][]telegram.InlineKeyboardButton
	for i := 0; i < len(buttons); i += 2 {
		end := i + 2
		if end > len(buttons) {
			end = len(buttons)
		}
		rows = append(rows, buttons[i:end])
	}

	return &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func BuildOversizedMessage(oversized []models.OversizedMedia, maxMB int) string {
	var sections []string

	sections = append(sections, fmt.Sprintf("⚠️ <b>有 %d 个媒体文件超过 Telegram %d MB 上传限制</b>", len(oversized), maxMB))

	if len(oversized) > 0 {
		details := make([]string, 0, len(oversized))
		for i, entry := range oversized {
			mediaLabel := mediaTypeLabel(entry.Item.MediaType)
			if entry.EstimatedSize > 0 {
				sizeText := html.EscapeString(formatFileSize(entry.EstimatedSize))
				details = append(details, fmt.Sprintf("• #%d (%s，约 %s)", i+1, mediaLabel, sizeText))
			} else {
				details = append(details, fmt.Sprintf("• #%d (%s)", i+1, mediaLabel))
			}
		}
		sections = append(sections, strings.Join(details, "\n"))
	}

	sections = append(sections, "请点击下方 <b>📥 原画直链</b> 按钮直接下载。")
	return strings.Join(sections, "\n\n")
}
