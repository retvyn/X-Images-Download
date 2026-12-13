package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"x-images-download/internal/config"
	"x-images-download/internal/downloader"
	"x-images-download/internal/extractor"
	"x-images-download/internal/telegram"
)

type hostRewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (h *hostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("X-Orig-Host", req.URL.Host)
	cloned.URL.Scheme = h.target.Scheme
	cloned.URL.Host = h.target.Host
	return h.base.RoundTrip(cloned)
}

func TestFullPipelineEndToEndInProcess(t *testing.T) {
	photoBytes := []byte("\xff\xd8\xff\xe0E2E_JPEG_PHOTO_PAYLOAD")
	gifMP4Bytes := []byte("E2E_SILENT_MP4_SOURCE")
	transcodedGIFBytes := []byte("GIF89aE2E_TRANSCODED_ANIMATED_GIF")

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Orig-Host")
		switch origHost {
		case "t.co":
			if r.URL.Path == "/e2eShort" {
				w.Header().Set("Location", "https://x.com/e2euser/status/424242")
				w.WriteHeader(http.StatusFound)
				return
			}
		case "api.fxtwitter.com":
			if r.URL.Path == "/i/status/424242" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"code": 200,
					"tweet": {
						"id": "424242",
						"media": {
							"all": [
								{"type": "photo", "url": "https://pbs.twimg.com/media/E2EPIC.jpg", "width": 800, "height": 600},
								{"type": "video", "url": "https://video.twimg.com/tweet_video/E2EGIF.mp4", "width": 320, "height": 240, "variants": [{"bitrate": 0, "content_type": "video/mp4", "url": "https://video.twimg.com/tweet_video/E2EGIF.mp4"}]},
								{"type": "video", "url": "https://video.twimg.com/ext_tw_video/424242/pu/vid/1920x1080/huge.mp4", "width": 1920, "height": 1080, "variants": [{"bitrate": 8000000, "content_type": "video/mp4", "url": "https://video.twimg.com/ext_tw_video/424242/pu/vid/1920x1080/huge.mp4"}]}
							]
						}
					}
				}`))
				return
			}
		case "pbs.twimg.com":
			if strings.HasPrefix(r.URL.Path, "/media/E2EPIC") {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(photoBytes)))
				_, _ = w.Write(photoBytes)
				return
			}
		case "video.twimg.com":
			switch r.URL.Path {
			case "/tweet_video/E2EGIF.mp4":
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(gifMP4Bytes)))
				_, _ = w.Write(gifMP4Bytes)
				return
			case "/ext_tw_video/424242/pu/vid/1920x1080/huge.mp4":
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", 80*1024*1024))
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstreamSrv.Close()

	var (
		mu              sync.Mutex
		gotPhoto        []byte
		gotDoc          []byte
		gotDocFields    map[string]string
		sentTexts       []string
		deletedMsgIDs   []int64
		gotChatActions  []string
		deliveredUpdate bool
	)
	pipelineFinished := make(chan struct{})
	stopTGServer := make(chan struct{})
	var finishOnce sync.Once

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		w.Header().Set("Content-Type", "application/json")

		switch method {
		case "getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"E2EBot","username":"e2ebot"}}`))
		case "deleteWebhook":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "getUpdates":
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			first := !deliveredUpdate
			deliveredUpdate = true
			mu.Unlock()
			if first {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":101,"message":{"message_id":500,"from":{"id":42,"first_name":"Alice"},"chat":{"id":42,"type":"private"},"text":"check https://t.co/e2eShort"}}]}`))
				return
			}
			select {
			case <-stopTGServer:
			case <-r.Context().Done():
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case "sendChatAction":
			var body struct {
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotChatActions = append(gotChatActions, body.Action)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "sendMessage":
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sentTexts = append(sentTexts, body.Text)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":601}}`))
		case "deleteMessage":
			var body struct {
				MessageID int64 `json:"message_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			deletedMsgIDs = append(deletedMsgIDs, body.MessageID)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			finishOnce.Do(func() { close(pipelineFinished) })
		case "sendPhoto", "sendDocument":
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				t.Errorf("ParseMediaType(%s): %v", method, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			fields := make(map[string]string)
			files := make(map[string][]byte)
			for {
				p, nextErr := mr.NextPart()
				if errors.Is(nextErr, io.EOF) {
					break
				}
				if nextErr != nil {
					t.Errorf("NextPart(%s): %v", method, nextErr)
					break
				}
				data, _ := io.ReadAll(p)
				if p.FileName() != "" {
					files[p.FormName()] = data
				} else {
					fields[p.FormName()] = string(data)
				}
			}
			mu.Lock()
			if method == "sendPhoto" {
				gotPhoto = files["photo"]
			} else {
				gotDoc = files["document"]
				gotDocFields = fields
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":701}}`))
		default:
			t.Errorf("unexpected Telegram API method: %s", method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		close(stopTGServer)
		tgSrv.Close()
	}()

	upstreamURL, err := url.Parse(upstreamSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tgURL, err := url.Parse(tgSrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	upstreamHTTP := &http.Client{
		Transport: &hostRewriteTransport{target: upstreamURL, base: upstreamSrv.Client().Transport},
	}
	tgHTTP := &http.Client{
		Transport: &hostRewriteTransport{target: tgURL, base: tgSrv.Client().Transport},
	}

	tgClient, err := telegram.NewClient(telegram.ClientOptions{
		Token:      "12345:E2E_TOKEN",
		HTTPClient: tgHTTP,
	})
	if err != nil {
		t.Fatalf("telegram.NewClient: %v", err)
	}
	defer tgClient.Close()

	ext, err := extractor.New(extractor.Options{
		HTTPClient: upstreamHTTP,
	})
	if err != nil {
		t.Fatalf("extractor.New: %v", err)
	}
	defer ext.Close()

	dl, err := downloader.New(downloader.Options{
		HTTPClient:       upstreamHTTP,
		MaxFileSizeBytes: 50 * 1024 * 1024,
		TranscodeGIF: func(_ context.Context, mp4Path, gifPath string, _ int64) error {
			src, readErr := os.ReadFile(mp4Path)
			if readErr != nil {
				return readErr
			}
			if !bytes.Equal(src, gifMP4Bytes) {
				return fmt.Errorf("unexpected mp4 input: %q", src)
			}
			return os.WriteFile(gifPath, transcodedGIFBytes, 0o600)
		},
	})
	if err != nil {
		t.Fatalf("downloader.New: %v", err)
	}
	defer dl.Close()

	cfg := config.Config{
		TelegramBotToken:  config.SecretToken("12345:E2E_TOKEN"),
		AllowedUserIDs:    map[int64]struct{}{42: {}},
		DownloadTimeout:   30 * time.Second,
		MaxURLsPerMessage: 5,
		MaxConcurrentJobs: 2,
		LogLevel:          config.LogLevelOff,
	}

	b := New(cfg, tgClient, ext, dl, discardLogger())
	b.shutdownGrace = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- b.Run(ctx)
	}()

	select {
	case <-pipelineFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for full E2E pipeline to finish")
	}

	cancel()
	select {
	case runErr := <-runErrCh:
		if runErr != nil {
			t.Fatalf("Bot.Run exited with error: %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Bot.Run did not shut down cleanly")
	}

	mu.Lock()
	defer mu.Unlock()

	if !bytes.Equal(gotPhoto, photoBytes) {
		t.Errorf("uploaded photo bytes = %q, want %q", gotPhoto, photoBytes)
	}
	if !bytes.Equal(gotDoc, transcodedGIFBytes) {
		t.Errorf("uploaded GIF doc bytes = %q, want %q", gotDoc, transcodedGIFBytes)
	}
	if gotDocFields["disable_content_type_detection"] != "true" {
		t.Errorf("GIF sendDocument missing disable_content_type_detection=true: %+v", gotDocFields)
	}
	if len(gotChatActions) != 1 || gotChatActions[0] != "upload_video" {
		t.Errorf("chat actions = %v, want [upload_video]", gotChatActions)
	}
	if len(deletedMsgIDs) != 1 || deletedMsgIDs[0] != 601 {
		t.Errorf("deleted status messages = %v, want [601]", deletedMsgIDs)
	}
	foundOversized := false
	for _, txt := range sentTexts {
		if strings.Contains(txt, "超过 Telegram 50 MB 上传限制") {
			foundOversized = true
		}
	}
	if !foundOversized {
		t.Errorf("expected oversized warning message in %v", sentTexts)
	}
}
