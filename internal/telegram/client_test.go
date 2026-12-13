package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedMultipart struct {
	path          string
	contentLength int64
	fields        map[string]string
	files         map[string][]byte
	filenames     map[string]string
}

func captureMultipartRequest(t *testing.T, r *http.Request) capturedMultipart {
	t.Helper()
	res := capturedMultipart{
		path:          r.URL.Path,
		contentLength: r.ContentLength,
		fields:        make(map[string]string),
		files:         make(map[string][]byte),
		filenames:     make(map[string]string),
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		t.Errorf("unexpected Content-Type: %q (%v)", r.Header.Get("Content-Type"), err)
		return res
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Errorf("NextPart: %v", err)
			break
		}
		data, err := io.ReadAll(part)
		if err != nil {
			t.Errorf("ReadAll part %s: %v", part.FormName(), err)
			break
		}
		if part.FileName() != "" {
			res.files[part.FormName()] = data
			res.filenames[part.FormName()] = part.FileName()
		} else {
			res.fields[part.FormName()] = string(data)
		}
	}
	return res
}

func TestGetMeDeleteWebhookAndGetUpdates(t *testing.T) {
	var seenPaths []string
	var getUpdatesPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"X-Images-Download","username":"x_images_download_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/deleteWebhook"):
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["drop_pending_updates"] != true {
				t.Errorf("drop_pending_updates = %v, want true", req["drop_pending_updates"])
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_ = json.NewDecoder(r.Body).Decode(&getUpdatesPayload)
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":42,"message":{"message_id":7,"chat":{"id":100,"type":"private"},"text":"hi"}}]}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "SECRET_TOKEN_123",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatalf("newClientWithBaseURL: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	me, err := client.GetMe(ctx)
	if err != nil {
		t.Fatalf("GetMe: %v", err)
	}
	if me.Username != "x_images_download_bot" || me.FirstName != "X-Images-Download" || me.ID != 999 {
		t.Errorf("GetMe = %+v", me)
	}

	if err := client.DeleteWebhook(ctx, true); err != nil {
		t.Fatalf("DeleteWebhook: %v", err)
	}

	updates, err := client.GetUpdates(ctx, 41, 30)
	if err != nil {
		t.Fatalf("GetUpdates: %v", err)
	}
	if len(updates) != 1 || updates[0].UpdateID != 42 || updates[0].Message.Text != "hi" {
		t.Fatalf("GetUpdates = %+v", updates)
	}

	allowed, ok := getUpdatesPayload["allowed_updates"].([]any)
	if !ok || len(allowed) != 1 || allowed[0] != "message" {
		t.Errorf("allowed_updates = %#v, want [\"message\"]", getUpdatesPayload["allowed_updates"])
	}
	if seenPaths[0] != "/botSECRET_TOKEN_123/getMe" {
		t.Errorf("path = %q, want /botSECRET_TOKEN_123/getMe", seenPaths[0])
	}
}

func TestSendPhotoStreamingMultipart(t *testing.T) {
	tmpDir := t.TempDir()
	photoPath := filepath.Join(tmpDir, "photo.jpg")
	photoPayload := bytes.Repeat([]byte("JPEG_PHOTO_STREAM_"), 8000)
	if err := os.WriteFile(photoPath, photoPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	var got capturedMultipart
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captureMultipartRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":71}}`))
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "TOKEN_PHOTO",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	msg, err := client.SendPhoto(context.Background(), SendPhotoParams{
		ChatID:           12345,
		FilePath:         photoPath,
		Filename:         "tweet_00.jpg",
		Caption:          "<b>Photo</b>",
		ParseMode:        ParseModeHTML,
		ReplyToMessageID: 99,
		ReplyMarkup: &InlineKeyboardMarkup{
			InlineKeyboard: [][]InlineKeyboardButton{
				{{Text: "📥 原画直链", URL: "https://pbs.twimg.com/media/1.jpg"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("SendPhoto: %v", err)
	}
	if msg.MessageID != 71 {
		t.Errorf("MessageID = %d, want 71", msg.MessageID)
	}
	if got.path != "/botTOKEN_PHOTO/sendPhoto" {
		t.Errorf("path = %q, want /botTOKEN_PHOTO/sendPhoto", got.path)
	}
	if got.contentLength != -1 {
		t.Errorf("ContentLength = %d, want -1 (chunked io.Pipe streaming)", got.contentLength)
	}
	if got.fields["chat_id"] != "12345" ||
		got.fields["caption"] != "<b>Photo</b>" ||
		got.fields["parse_mode"] != "HTML" ||
		got.fields["reply_to_message_id"] != "99" ||
		got.fields["allow_sending_without_reply"] != "true" ||
		!strings.Contains(got.fields["reply_markup"], "https://pbs.twimg.com/media/1.jpg") {
		t.Errorf("unexpected fields: %+v", got.fields)
	}
	if !bytes.Equal(got.files["photo"], photoPayload) {
		t.Errorf("photo payload mismatch: got %d bytes, want %d", len(got.files["photo"]), len(photoPayload))
	}
	if got.filenames["photo"] != "tweet_00.jpg" {
		t.Errorf("photo filename = %q, want tweet_00.jpg", got.filenames["photo"])
	}
}

func TestSendDocumentStreamingMultipart(t *testing.T) {
	tmpDir := t.TempDir()
	docPath := filepath.Join(tmpDir, "loop.gif")
	thumbPath := filepath.Join(tmpDir, "loop_thumb.jpg")

	docPayload := bytes.Repeat([]byte("GIF89a_STREAM_"), 6000)
	thumbPayload := []byte("\xff\xd8\xff\xe0DOC_THUMB")
	if err := os.WriteFile(docPath, docPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thumbPath, thumbPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	var got capturedMultipart
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captureMultipartRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":72}}`))
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "TOKEN_DOC",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	msg, err := client.SendDocument(context.Background(), SendDocumentParams{
		ChatID:                      54321,
		FilePath:                    docPath,
		Filename:                    "tweet_gif.gif",
		ThumbnailPath:               thumbPath,
		DisableContentTypeDetection: true,
		ReplyToMessageID:            88,
	})
	if err != nil {
		t.Fatalf("SendDocument: %v", err)
	}
	if msg.MessageID != 72 {
		t.Errorf("MessageID = %d, want 72", msg.MessageID)
	}
	if got.path != "/botTOKEN_DOC/sendDocument" {
		t.Errorf("path = %q, want /botTOKEN_DOC/sendDocument", got.path)
	}
	if got.contentLength != -1 {
		t.Errorf("ContentLength = %d, want -1 (chunked io.Pipe streaming)", got.contentLength)
	}
	if got.fields["chat_id"] != "54321" ||
		got.fields["disable_content_type_detection"] != "true" ||
		got.fields["thumbnail"] != "attach://thumbnail" ||
		got.fields["reply_to_message_id"] != "88" ||
		got.fields["allow_sending_without_reply"] != "true" {
		t.Errorf("unexpected fields: %+v", got.fields)
	}
	if _, hasCaption := got.fields["caption"]; hasCaption {
		t.Errorf("unexpected caption field: %+v", got.fields)
	}
	if _, hasMarkup := got.fields["reply_markup"]; hasMarkup {
		t.Errorf("unexpected reply_markup field: %+v", got.fields)
	}
	if !bytes.Equal(got.files["document"], docPayload) {
		t.Errorf("document payload mismatch: got %d bytes, want %d", len(got.files["document"]), len(docPayload))
	}
	if got.filenames["document"] != "tweet_gif.gif" {
		t.Errorf("document filename = %q, want tweet_gif.gif", got.filenames["document"])
	}
	if !bytes.Equal(got.files["thumbnail"], thumbPayload) {
		t.Errorf("thumbnail payload mismatch")
	}

	_, err = client.SendDocument(context.Background(), SendDocumentParams{
		ChatID:   54321,
		FilePath: docPath,
	})
	if err != nil {
		t.Fatalf("SendDocument without optional fields: %v", err)
	}
	if _, hasDetect := got.fields["disable_content_type_detection"]; hasDetect {
		t.Errorf("disable_content_type_detection should be omitted when false: %+v", got.fields)
	}
	if _, hasThumb := got.fields["thumbnail"]; hasThumb {
		t.Errorf("thumbnail field should be omitted when ThumbnailPath empty: %+v", got.fields)
	}
}

func TestSendVideoStreamingMultipart(t *testing.T) {
	tmpDir := t.TempDir()
	videoPath := filepath.Join(tmpDir, "clip.mp4")
	thumbPath := filepath.Join(tmpDir, "clip_thumb.jpg")

	videoPayload := bytes.Repeat([]byte("HD_VIDEO_STREAM_"), 10000)
	thumbPayload := []byte("\xff\xd8\xff\xe0VIDEO_THUMB")
	if err := os.WriteFile(videoPath, videoPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thumbPath, thumbPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	var got capturedMultipart
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captureMultipartRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "TOKEN_VID",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	msg, err := client.SendVideo(context.Background(), SendVideoParams{
		ChatID:            12345,
		FilePath:          videoPath,
		Filename:          "tweet_00.mp4",
		ThumbnailPath:     thumbPath,
		Width:             1920,
		Height:            1080,
		Duration:          42,
		SupportsStreaming: true,
		Caption:           "<b>HD Video</b>",
		ParseMode:         ParseModeHTML,
		ReplyToMessageID:  99,
		ReplyMarkup: &InlineKeyboardMarkup{
			InlineKeyboard: [][]InlineKeyboardButton{
				{{Text: "📥 原画直链", URL: "https://video.twimg.com/hd.mp4"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("SendVideo: %v", err)
	}
	if msg.MessageID != 77 {
		t.Errorf("MessageID = %d, want 77", msg.MessageID)
	}
	if got.path != "/botTOKEN_VID/sendVideo" {
		t.Errorf("path = %q, want /botTOKEN_VID/sendVideo", got.path)
	}
	if got.contentLength != -1 {
		t.Errorf("ContentLength = %d, want -1 (chunked io.Pipe streaming)", got.contentLength)
	}
	if got.fields["chat_id"] != "12345" ||
		got.fields["width"] != "1920" ||
		got.fields["height"] != "1080" ||
		got.fields["duration"] != "42" ||
		got.fields["supports_streaming"] != "true" ||
		got.fields["caption"] != "<b>HD Video</b>" ||
		got.fields["parse_mode"] != "HTML" ||
		got.fields["reply_to_message_id"] != "99" ||
		got.fields["allow_sending_without_reply"] != "true" ||
		!strings.Contains(got.fields["reply_markup"], "https://video.twimg.com/hd.mp4") {
		t.Errorf("unexpected fields: %+v", got.fields)
	}
	if !bytes.Equal(got.files["video"], videoPayload) {
		t.Errorf("video payload mismatch: got %d bytes, want %d", len(got.files["video"]), len(videoPayload))
	}
	if got.filenames["video"] != "tweet_00.mp4" {
		t.Errorf("video filename = %q, want tweet_00.mp4", got.filenames["video"])
	}
	if !bytes.Equal(got.files["thumbnail"], thumbPayload) {
		t.Errorf("thumbnail payload mismatch")
	}
}

func TestSendVisualMediaGroupStreamingAttachParts(t *testing.T) {
	tmpDir := t.TempDir()
	photoPath := filepath.Join(tmpDir, "00.jpg")
	videoPath := filepath.Join(tmpDir, "01.mp4")
	thumbPath := filepath.Join(tmpDir, "01_thumb.jpg")

	photoBytes := []byte("JPEG_ORIGINAL_BYTES_0")
	videoBytes := bytes.Repeat([]byte("MP4_BYTES_1"), 8000)
	thumbBytes := []byte("THUMB_BYTES_1")

	for p, b := range map[string][]byte{
		photoPath: photoBytes,
		videoPath: videoBytes,
		thumbPath: thumbBytes,
	} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var got capturedMultipart
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captureMultipartRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":10},{"message_id":11}]}`))
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "TOKEN_GRP",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	photoItem := NewPhotoInputMedia(photoPath, "00_photo.jpg")
	videoItem := NewVideoInputMedia(VideoInputMediaParams{
		FilePath:          videoPath,
		Filename:          "01_video.mp4",
		ThumbnailPath:     thumbPath,
		Width:             1280,
		Height:            720,
		Duration:          15,
		SupportsStreaming: true,
	})
	if photoItem.MediaType() != "photo" || photoItem.FilePath() != photoPath || photoItem.Filename() != "00_photo.jpg" {
		t.Fatalf("unexpected photo item accessors: %+v", photoItem)
	}
	if videoItem.MediaType() != "video" || videoItem.ThumbnailPath() != thumbPath ||
		videoItem.Width() != 1280 || videoItem.Height() != 720 || videoItem.Duration() != 15 || !videoItem.SupportsStreaming() {
		t.Fatalf("unexpected video item accessors: %+v", videoItem)
	}

	msgs, err := client.SendVisualMediaGroup(context.Background(), 555, 88, []VisualInputMedia{
		photoItem,
		videoItem,
	})
	if err != nil {
		t.Fatalf("SendVisualMediaGroup: %v", err)
	}
	if len(msgs) != 2 || msgs[0].MessageID != 10 || msgs[1].MessageID != 11 {
		t.Fatalf("msgs = %+v", msgs)
	}
	if got.path != "/botTOKEN_GRP/sendMediaGroup" {
		t.Errorf("path = %q, want /botTOKEN_GRP/sendMediaGroup", got.path)
	}
	if got.contentLength != -1 {
		t.Errorf("ContentLength = %d, want -1 (streamed io.Pipe)", got.contentLength)
	}
	if got.fields["chat_id"] != "555" ||
		got.fields["reply_to_message_id"] != "88" ||
		got.fields["allow_sending_without_reply"] != "true" {
		t.Errorf("unexpected fields: %+v", got.fields)
	}

	var decoded []map[string]any
	if err := json.Unmarshal([]byte(got.fields["media"]), &decoded); err != nil {
		t.Fatalf("unmarshal media json %q: %v", got.fields["media"], err)
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded len = %d, want 2", len(decoded))
	}
	if decoded[0]["type"] != "photo" || decoded[0]["media"] != "attach://media_0" {
		t.Errorf("item 0 = %+v", decoded[0])
	}
	if _, hasThumb := decoded[0]["thumbnail"]; hasThumb {
		t.Errorf("photo item should not have thumbnail field: %+v", decoded[0])
	}
	if decoded[1]["type"] != "video" ||
		decoded[1]["media"] != "attach://media_1" ||
		decoded[1]["thumbnail"] != "attach://thumb_1" ||
		decoded[1]["width"] != float64(1280) ||
		decoded[1]["height"] != float64(720) ||
		decoded[1]["duration"] != float64(15) ||
		decoded[1]["supports_streaming"] != true {
		t.Errorf("item 1 = %+v", decoded[1])
	}
	if !bytes.Equal(got.files["media_0"], photoBytes) || got.filenames["media_0"] != "00_photo.jpg" {
		t.Errorf("media_0 mismatch (filename=%q)", got.filenames["media_0"])
	}
	if !bytes.Equal(got.files["media_1"], videoBytes) || got.filenames["media_1"] != "01_video.mp4" {
		t.Errorf("media_1 mismatch (filename=%q)", got.filenames["media_1"])
	}
	if !bytes.Equal(got.files["thumb_1"], thumbBytes) {
		t.Errorf("thumb_1 mismatch")
	}

	if _, err := client.SendVisualMediaGroup(context.Background(), 555, 88, nil); err == nil {
		t.Errorf("SendVisualMediaGroup accepted empty slice, want error")
	}
	if _, err := client.SendVisualMediaGroup(context.Background(), 555, 88, []VisualInputMedia{{}}); err == nil {
		t.Errorf("SendVisualMediaGroup accepted zero-value VisualInputMedia, want error")
	}
}

func TestSendDocumentMediaGroupStreamingAttachParts(t *testing.T) {
	tmpDir := t.TempDir()
	gif0Path := filepath.Join(tmpDir, "00.gif")
	thumb0Path := filepath.Join(tmpDir, "00_thumb.jpg")
	gif1Path := filepath.Join(tmpDir, "01.gif")

	gif0Bytes := bytes.Repeat([]byte("GIF89a_DOC_0_"), 4000)
	thumb0Bytes := []byte("\xff\xd8\xff\xe0GIF_THUMB_0")
	gif1Bytes := bytes.Repeat([]byte("GIF89a_DOC_1_"), 4000)

	for p, b := range map[string][]byte{
		gif0Path:   gif0Bytes,
		thumb0Path: thumb0Bytes,
		gif1Path:   gif1Bytes,
	} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var got capturedMultipart
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captureMultipartRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":20},{"message_id":21}]}`))
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "TOKEN_DOCGRP",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	msgs, err := client.SendDocumentMediaGroup(context.Background(), 777, 99, []DocumentInputMedia{
		{
			FilePath:                    gif0Path,
			Filename:                    "00_loop.gif",
			ThumbnailPath:               thumb0Path,
			DisableContentTypeDetection: true,
		},
		{
			FilePath:                    gif1Path,
			Filename:                    "01_loop.gif",
			DisableContentTypeDetection: true,
		},
	})
	if err != nil {
		t.Fatalf("SendDocumentMediaGroup: %v", err)
	}
	if len(msgs) != 2 || msgs[0].MessageID != 20 || msgs[1].MessageID != 21 {
		t.Fatalf("msgs = %+v", msgs)
	}
	if got.path != "/botTOKEN_DOCGRP/sendMediaGroup" {
		t.Errorf("path = %q, want /botTOKEN_DOCGRP/sendMediaGroup", got.path)
	}
	if got.contentLength != -1 {
		t.Errorf("ContentLength = %d, want -1 (streamed io.Pipe)", got.contentLength)
	}

	var decoded []map[string]any
	if err := json.Unmarshal([]byte(got.fields["media"]), &decoded); err != nil {
		t.Fatalf("unmarshal media json %q: %v", got.fields["media"], err)
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded len = %d, want 2", len(decoded))
	}
	if decoded[0]["type"] != "document" ||
		decoded[0]["media"] != "attach://media_0" ||
		decoded[0]["thumbnail"] != "attach://thumb_0" ||
		decoded[0]["disable_content_type_detection"] != true {
		t.Errorf("doc item 0 = %+v", decoded[0])
	}
	if decoded[1]["type"] != "document" ||
		decoded[1]["media"] != "attach://media_1" ||
		decoded[1]["disable_content_type_detection"] != true {
		t.Errorf("doc item 1 = %+v", decoded[1])
	}
	if _, hasThumb := decoded[1]["thumbnail"]; hasThumb {
		t.Errorf("doc item 1 should not have thumbnail: %+v", decoded[1])
	}
	if _, hasCaption := decoded[0]["caption"]; hasCaption {
		t.Errorf("doc item 0 should not have caption: %+v", decoded[0])
	}
	if !bytes.Equal(got.files["media_0"], gif0Bytes) || got.filenames["media_0"] != "00_loop.gif" {
		t.Errorf("media_0 mismatch (filename=%q)", got.filenames["media_0"])
	}
	if !bytes.Equal(got.files["thumb_0"], thumb0Bytes) {
		t.Errorf("thumb_0 mismatch")
	}
	if !bytes.Equal(got.files["media_1"], gif1Bytes) || got.filenames["media_1"] != "01_loop.gif" {
		t.Errorf("media_1 mismatch (filename=%q)", got.filenames["media_1"])
	}

	if _, err := client.SendDocumentMediaGroup(context.Background(), 777, 99, nil); err == nil {
		t.Errorf("SendDocumentMediaGroup accepted empty slice, want error")
	}
}

func TestAPIError400BadRequestAndTokenRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: DOCUMENT_INVALID"}`))
	}))
	defer srv.Close()

	secretToken := "987654321:SUPER_SECRET_BOT_TOKEN"
	client, err := newClientWithBaseURL(ClientOptions{
		Token:      secretToken,
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	tmpFile := filepath.Join(t.TempDir(), "loop.gif")
	if err := os.WriteFile(tmpFile, []byte("GIF89a"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = client.SendDocument(context.Background(), SendDocumentParams{
		ChatID:                      1,
		FilePath:                    tmpFile,
		DisableContentTypeDetection: true,
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != 400 || !strings.Contains(apiErr.Description, "DOCUMENT_INVALID") {
		t.Errorf("unexpected APIError: %#v", apiErr)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Errorf("error string leaked bot token: %q", err.Error())
	}

	srv.Close()
	_, netErr := client.GetMe(context.Background())
	if netErr == nil {
		t.Fatal("expected network error against closed server")
	}
	if strings.Contains(netErr.Error(), secretToken) {
		t.Errorf("network error leaked bot token: %q", netErr.Error())
	}
}

func TestMultipartContextCancellationNoGoroutineLeak(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "big.mp4")
	if err := os.WriteFile(tmpFile, bytes.Repeat([]byte("A"), 2*1024*1024), 0o600); err != nil {
		t.Fatal(err)
	}

	reqStarted := make(chan struct{})
	releaseServer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-releaseServer
	}))
	defer func() {
		close(releaseServer)
		srv.Close()
	}()

	secretToken := "111:CANCEL_SECRET_TOKEN"
	client, err := newClientWithBaseURL(ClientOptions{
		Token:      secretToken,
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeGoroutines := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := client.SendVideo(ctx, SendVideoParams{
			ChatID:            42,
			FilePath:          tmpFile,
			SupportsStreaming: true,
		})
		errCh <- err
	}()

	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upload request to reach test server")
	}

	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancellation error, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected context.Canceled in chain, got: %v", err)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("cancellation error leaked secret token: %q", err.Error())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SendVideo did not abort promptly after context cancellation (possible pipe deadlock)")
	}

	if err := os.Remove(tmpFile); err != nil {
		t.Errorf("failed to remove file after cancelled upload: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= beforeGoroutines+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("goroutine count grew after cancelled upload: before=%d after=%d", beforeGoroutines, runtime.NumGoroutine())
}

func TestNewClientOfficialEndpointAndTimeouts(t *testing.T) {
	if _, err := NewClient(ClientOptions{Token: "   "}); err == nil {
		t.Fatal("expected error for empty token")
	}

	client, err := NewClient(ClientOptions{
		Token:           "123:abc",
		DownloadTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	if client.baseURL != officialBotAPIBaseURL {
		t.Errorf("baseURL = %q, want %q", client.baseURL, officialBotAPIBaseURL)
	}
	if got := client.endpoint("sendVideo"); got != "https://api.telegram.org/bot123:abc/sendVideo" {
		t.Errorf("endpoint = %q", got)
	}
	if client.apiClient.Timeout != 60*time.Second {
		t.Errorf("api timeout = %v, want 60s", client.apiClient.Timeout)
	}
	if client.uploadClient.Timeout != 120*time.Second {
		t.Errorf("upload timeout = %v, want 120s", client.uploadClient.Timeout)
	}
}

func TestSendMessageDeleteChatActionMediaAndMissingFile(t *testing.T) {
	tmpDir := t.TempDir()
	photoPath := filepath.Join(tmpDir, "pic.jpg")
	if err := os.WriteFile(photoPath, []byte("JPG_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "deleteMessage", "sendChatAction":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":123}}`))
		}
	}))
	defer srv.Close()

	client, err := newClientWithBaseURL(ClientOptions{
		Token:      "SECRET_ALL_METHODS",
		HTTPClient: srv.Client(),
	}, srv.URL+"/bot")
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := client.SendMessage(ctx, SendMessageParams{
		ChatID:             1,
		Text:               "hello",
		ParseMode:          ParseModeHTML,
		ReplyToMessageID:   2,
		LinkPreviewOptions: &LinkPreviewOptions{IsDisabled: true},
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if err := client.DeleteMessage(ctx, 1, 123); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}
	if err := client.SendChatAction(ctx, 1, ChatActionUploadPhoto); err != nil {
		t.Fatalf("SendChatAction(upload_photo): %v", err)
	}
	if err := client.SendChatAction(ctx, 1, ChatActionUploadVideo); err != nil {
		t.Fatalf("SendChatAction(upload_video): %v", err)
	}
	if _, err := client.SendPhoto(ctx, SendPhotoParams{
		ChatID:   1,
		FilePath: photoPath,
		Caption:  "photo",
	}); err != nil {
		t.Fatalf("SendPhoto: %v", err)
	}

	for _, call := range []struct {
		name string
		fn   func() error
	}{
		{"SendPhoto", func() error {
			_, err := client.SendPhoto(ctx, SendPhotoParams{ChatID: 1, FilePath: filepath.Join(tmpDir, "missing.jpg")})
			return err
		}},
		{"SendDocument", func() error {
			_, err := client.SendDocument(ctx, SendDocumentParams{ChatID: 1, FilePath: filepath.Join(tmpDir, "missing.gif")})
			return err
		}},
		{"SendVideo", func() error {
			_, err := client.SendVideo(ctx, SendVideoParams{ChatID: 1, FilePath: filepath.Join(tmpDir, "missing.mp4")})
			return err
		}},
	} {
		err := call.fn()
		if err == nil {
			t.Fatalf("%s: expected error for missing file", call.name)
		}
		if strings.Contains(err.Error(), "SECRET_ALL_METHODS") {
			t.Errorf("%s missing file error leaked token: %q", call.name, err.Error())
		}
	}

	wantMethods := []string{"sendMessage", "deleteMessage", "sendChatAction", "sendChatAction", "sendPhoto"}
	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	if len(gotMethods) != len(wantMethods) {
		t.Fatalf("methods = %v, want %v", gotMethods, wantMethods)
	}
	for i, want := range wantMethods {
		if gotMethods[i] != want {
			t.Errorf("methods[%d] = %q, want %q", i, gotMethods[i], want)
		}
	}
}
