package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"x-images-download/internal/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockClient(fn roundTripFunc) *http.Client {
	return &http.Client{Transport: fn}
}

type chunkedReader struct {
	chunks [][]byte
	idx    int
	off    int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for c.idx < len(c.chunks) {
		cur := c.chunks[c.idx]
		if c.off >= len(cur) {
			c.idx++
			c.off = 0
			continue
		}
		n := copy(p, cur[c.off:])
		c.off += n
		return n, nil
	}
	return 0, io.EOF
}

func (c *chunkedReader) Close() error { return nil }

type repeatByteReader struct {
	b         byte
	remaining int64
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = r.b
	}
	r.remaining -= int64(n)
	return n, nil
}

func TestVideoDowngradesViaContentLength(t *testing.T) {
	tmpDir := t.TempDir()
	hdURL := "https://video.twimg.com/ext_tw_video/1/pu/vid/1920x1080/hd.mp4"
	sdURL := "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/sd.mp4"
	thumbURL := "https://pbs.twimg.com/ext_tw_video_thumb/1/img/thumb.jpg"

	sdPayload := bytes.Repeat([]byte("V"), 4096)
	thumbPayload := bytes.Repeat([]byte("T"), 512)

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case hdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {fmt.Sprintf("%d", 60*1024*1024)}},
				ContentLength: 60 * 1024 * 1024,
				Body:          io.NopCloser(strings.NewReader("should-not-be-saved")),
			}, nil
		case sdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {"4096"}},
				ContentLength: 4096,
				Body:          io.NopCloser(bytes.NewReader(sdPayload)),
			}, nil
		case thumbURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"image/jpeg"}, "Content-Length": {"512"}},
				ContentLength: 512,
				Body:          io.NopCloser(bytes.NewReader(thumbPayload)),
			}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	dl, err := New(Options{
		HTTPClient:       client,
		MaxFileSizeBytes: 50 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer dl.Close()

	tweet := &models.ExtractedTweet{
		TweetID: "12345",
		Media: []models.MediaItem{
			{
				MediaType:    models.MediaTypeVideo,
				URL:          hdURL,
				FallbackURLs: []string{sdURL},
				ThumbnailURL: thumbURL,
			},
		},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
		t.Fatalf("unexpected batch counts: downloaded=%d oversized=%d", len(batch.Downloaded), len(batch.Oversized))
	}

	got := batch.Downloaded[0]
	wantPath := filepath.Join(tmpDir, "12345_01.mp4")
	if got.FilePath != wantPath {
		t.Fatalf("FilePath = %q, want %q", got.FilePath, wantPath)
	}
	data, err := os.ReadFile(got.FilePath)
	if err != nil || !bytes.Equal(data, sdPayload) {
		t.Fatalf("video file content mismatch: err=%v len=%d", err, len(data))
	}
	wantThumb := filepath.Join(tmpDir, "12345_01_thumb.jpg")
	if got.ThumbnailPath != wantThumb {
		t.Fatalf("ThumbnailPath = %q, want %q", got.ThumbnailPath, wantThumb)
	}
	thumbData, err := os.ReadFile(got.ThumbnailPath)
	if err != nil || !bytes.Equal(thumbData, thumbPayload) {
		t.Fatalf("thumbnail file content mismatch: err=%v len=%d", err, len(thumbData))
	}
}

func TestStreamingSizeCapWithoutContentLength(t *testing.T) {
	tmpDir := t.TempDir()
	hdURL := "https://video.twimg.com/ext_tw_video/2/hd.mp4"
	sdURL := "https://video.twimg.com/ext_tw_video/2/sd.mp4"

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case hdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}},
				ContentLength: -1,
				Body: &chunkedReader{chunks: [][]byte{
					bytes.Repeat([]byte("A"), 400),
					bytes.Repeat([]byte("B"), 400),
					bytes.Repeat([]byte("C"), 400),
				}},
			}, nil
		case sdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}},
				ContentLength: -1,
				Body: &chunkedReader{chunks: [][]byte{
					bytes.Repeat([]byte("D"), 300),
					bytes.Repeat([]byte("E"), 300),
				}},
			}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	dl, err := New(Options{HTTPClient: client, MaxFileSizeBytes: 1000})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet := &models.ExtractedTweet{
		TweetID: "22222",
		Media: []models.MediaItem{
			{MediaType: models.MediaTypeVideo, URL: hdURL, FallbackURLs: []string{sdURL}},
		},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 1 {
		t.Fatalf("got %d downloaded, want 1", len(batch.Downloaded))
	}
	got := batch.Downloaded[0]
	content, err := os.ReadFile(got.FilePath)
	want := append(bytes.Repeat([]byte("D"), 300), bytes.Repeat([]byte("E"), 300)...)
	if err != nil || !bytes.Equal(content, want) {
		t.Fatalf("content mismatch: err=%v len=%d", err, len(content))
	}
}

func TestMultiChunkStreamingUses64KBBuffer(t *testing.T) {
	tmpDir := t.TempDir()
	vidURL := "https://video.twimg.com/ext_tw_video/25/multi.mp4"
	payload := bytes.Repeat([]byte("0123456789abcdef"), 12*1024)

	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    200,
			Header:        http.Header{"Content-Type": {"video/mp4"}},
			ContentLength: -1,
			Body:          io.NopCloser(bytes.NewReader(payload)),
		}, nil
	})

	dl, err := New(Options{HTTPClient: client, MaxFileSizeBytes: 512 * 1024})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet := &models.ExtractedTweet{
		TweetID: "25252",
		Media:   []models.MediaItem{{MediaType: models.MediaTypeVideo, URL: vidURL}},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 1 {
		t.Fatalf("unexpected result: %+v", batch)
	}
	saved, err := os.ReadFile(batch.Downloaded[0].FilePath)
	if err != nil || !bytes.Equal(saved, payload) {
		t.Fatalf("saved bytes differ from streamed payload")
	}
}

func TestAllVariantsOversizedReturnsOversizedWithoutLeftovers(t *testing.T) {
	tmpDir := t.TempDir()
	hdURL := "https://video.twimg.com/ext_tw_video/3/hd.mp4"
	sdURL := "https://video.twimg.com/ext_tw_video/3/sd.mp4"

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case hdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {"70000000"}},
				ContentLength: -1,
				Body:          io.NopCloser(strings.NewReader("X")),
			}, nil
		case sdURL:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}},
				ContentLength: -1,
				Body: &chunkedReader{chunks: [][]byte{
					bytes.Repeat([]byte("X"), 600),
					bytes.Repeat([]byte("Y"), 600),
				}},
			}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	dl, err := New(Options{HTTPClient: client, MaxFileSizeBytes: 1000})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet := &models.ExtractedTweet{
		TweetID: "33333",
		Media: []models.MediaItem{
			{MediaType: models.MediaTypeVideo, URL: hdURL, FallbackURLs: []string{sdURL}},
		},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 0 || len(batch.Oversized) != 1 {
		t.Fatalf("unexpected batch: %+v", batch)
	}
	over := batch.Oversized[0]
	if over.BestURL != hdURL || over.EstimatedSize != 70_000_000 {
		t.Fatalf("unexpected OversizedMedia: %+v", over)
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero leftover partial files, found %d", len(entries))
	}
}

func TestPhotoTelegramLimitAndCustomOverride(t *testing.T) {
	origURL := "https://pbs.twimg.com/media/BIGPIC?format=png&name=orig"
	largeURL := "https://pbs.twimg.com/media/BIGPIC?format=png&name=large"

	t.Run("default TelegramPhotoLimitBytes downgrades >9.5 MB orig photo to large", func(t *testing.T) {
		tmpDir := t.TempDir()
		const origSize int64 = 12 * 1024 * 1024
		largePayload := bytes.Repeat([]byte("L"), 2048)

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case origURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {fmt.Sprintf("%d", origSize)}},
					ContentLength: origSize,
					Body:          io.NopCloser(strings.NewReader("O")),
				}, nil
			case largeURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {"2048"}},
					ContentLength: 2048,
					Body:          io.NopCloser(bytes.NewReader(largePayload)),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		dl, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer dl.Close()

		tweet := &models.ExtractedTweet{
			TweetID: "44444",
			Media:   []models.MediaItem{{MediaType: models.MediaTypePhoto, URL: origURL, FallbackURLs: []string{largeURL}}},
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: downloaded=%d oversized=%d", len(batch.Downloaded), len(batch.Oversized))
		}
		got := batch.Downloaded[0]
		wantPath := filepath.Join(tmpDir, "44444_01.png")
		if got.FilePath != wantPath {
			t.Fatalf("FilePath = %q, want %q", got.FilePath, wantPath)
		}
		data, err := os.ReadFile(got.FilePath)
		if err != nil || !bytes.Equal(data, largePayload) {
			t.Fatalf("downloaded fallback file mismatch: err=%v len=%d", err, len(data))
		}
	})

	t.Run("higher TelegramPhotoLimitBytes downloads >9.5 MB orig photo without downgrade", func(t *testing.T) {
		tmpDir := t.TempDir()
		const photoSize int64 = 12 * 1024 * 1024

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case origURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {fmt.Sprintf("%d", photoSize)}},
					ContentLength: photoSize,
					Body:          io.NopCloser(&repeatByteReader{b: 'P', remaining: photoSize}),
				}, nil
			case largeURL:
				t.Fatalf("large fallback must not be requested when orig photo fits within TelegramPhotoLimitBytes")
				return nil, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		dl, err := New(Options{
			HTTPClient:              client,
			MaxFileSizeBytes:        50 * 1024 * 1024,
			TelegramPhotoLimitBytes: 50 * 1024 * 1024,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer dl.Close()

		tweet := &models.ExtractedTweet{
			TweetID: "44445",
			Media:   []models.MediaItem{{MediaType: models.MediaTypePhoto, URL: origURL, FallbackURLs: []string{largeURL}}},
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: downloaded=%d oversized=%d", len(batch.Downloaded), len(batch.Oversized))
		}
		got := batch.Downloaded[0]
		wantPath := filepath.Join(tmpDir, "44445_01.png")
		if got.FilePath != wantPath {
			t.Fatalf("FilePath = %q, want %q", got.FilePath, wantPath)
		}
		info, err := os.Stat(got.FilePath)
		if err != nil || info.Size() != photoSize {
			t.Fatalf("downloaded file stat mismatch: err=%v size=%d want=%d", err, info.Size(), photoSize)
		}
	})

	t.Run("photo cap respects min(TelegramPhotoLimitBytes, MaxFileSizeBytes)", func(t *testing.T) {
		tmpDir := t.TempDir()
		largePayload := bytes.Repeat([]byte("M"), 1024)

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case origURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {"6000000"}},
					ContentLength: 6_000_000,
					Body:          io.NopCloser(strings.NewReader("O")),
				}, nil
			case largeURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {"1024"}},
					ContentLength: 1024,
					Body:          io.NopCloser(bytes.NewReader(largePayload)),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		dl, err := New(Options{
			HTTPClient:       client,
			MaxFileSizeBytes: 5_000_000,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet := &models.ExtractedTweet{
			TweetID: "55555",
			Media:   []models.MediaItem{{MediaType: models.MediaTypePhoto, URL: origURL, FallbackURLs: []string{largeURL}}},
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		got := batch.Downloaded[0]
		if got.FilePath != filepath.Join(tmpDir, "55555_01.png") {
			t.Fatalf("FilePath = %q", got.FilePath)
		}
		data, err := os.ReadFile(got.FilePath)
		if err != nil || !bytes.Equal(data, largePayload) {
			t.Fatalf("downloaded fallback mismatch: err=%v len=%d", err, len(data))
		}
	})

	t.Run("all photo variants exceeding TelegramPhotoLimitBytes records OversizedMedia", func(t *testing.T) {
		tmpDir := t.TempDir()
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case origURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {"12000000"}},
					ContentLength: 12_000_000,
					Body:          io.NopCloser(strings.NewReader("O")),
				}, nil
			case largeURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/png"}, "Content-Length": {"10000000"}},
					ContentLength: 10_000_000,
					Body:          io.NopCloser(strings.NewReader("L")),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		dl, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet := &models.ExtractedTweet{
			TweetID: "56565",
			Media:   []models.MediaItem{{MediaType: models.MediaTypePhoto, URL: origURL, FallbackURLs: []string{largeURL}}},
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 0 || len(batch.Oversized) != 1 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		over := batch.Oversized[0]
		if over.BestURL != origURL || over.EstimatedSize != 12_000_000 {
			t.Fatalf("unexpected OversizedMedia: %+v", over)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})

	t.Run("GIF and Video >9.5 MB use MaxFileSizeBytes rather than TelegramPhotoLimitBytes", func(t *testing.T) {
		tmpDir := t.TempDir()
		const mediaSize int64 = 12 * 1024 * 1024
		gifURL := "https://video.twimg.com/tweet_video/BIGGIF.mp4"
		vidURL := "https://video.twimg.com/ext_tw_video/99/pu/vid/1920x1080/big.mp4"
		gifPayload := append([]byte("GIF89a"), bytes.Repeat([]byte("G"), 2048)...)

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case gifURL, vidURL:
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {fmt.Sprintf("%d", mediaSize)}},
					ContentLength: mediaSize,
					Body:          io.NopCloser(&repeatByteReader{b: 'V', remaining: mediaSize}),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		var gotMaxBytes int64
		var gotSrcSize int64
		dl, err := New(Options{
			HTTPClient: client,
			TranscodeGIF: func(_ context.Context, mp4Path, gifPath string, maxBytes int64) error {
				gotMaxBytes = maxBytes
				info, statErr := os.Stat(mp4Path)
				if statErr != nil {
					return statErr
				}
				gotSrcSize = info.Size()
				return os.WriteFile(gifPath, gifPayload, 0o644)
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer dl.Close()

		tweet := &models.ExtractedTweet{
			TweetID: "57575",
			Media: []models.MediaItem{
				{MediaType: models.MediaTypeGIF, URL: gifURL},
				{MediaType: models.MediaTypeVideo, URL: vidURL},
			},
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 2 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: downloaded=%d oversized=%d", len(batch.Downloaded), len(batch.Oversized))
		}
		if gotMaxBytes != DefaultMaxFileSizeBytes || gotSrcSize != mediaSize {
			t.Fatalf("transcode received maxBytes=%d srcSize=%d, want %d and %d", gotMaxBytes, gotSrcSize, DefaultMaxFileSizeBytes, mediaSize)
		}
		gifGot := batch.Downloaded[0]
		gifInfo, err := os.Stat(gifGot.FilePath)
		if err != nil || gifInfo.Size() != int64(len(gifPayload)) || filepath.Base(gifGot.FilePath) != "57575_01.gif" {
			t.Fatalf("unexpected GIF downloaded result: %+v err=%v", gifGot, err)
		}
		vidGot := batch.Downloaded[1]
		vidInfo, err := os.Stat(vidGot.FilePath)
		if err != nil || vidInfo.Size() != mediaSize || filepath.Base(vidGot.FilePath) != "57575_02.mp4" {
			t.Fatalf("unexpected video downloaded result: %+v err=%v", vidGot, err)
		}
	})
}

func TestParallelAlbumPreservesExactOrderUnderRace(t *testing.T) {
	tmpDir := t.TempDir()

	urls := []string{
		"https://pbs.twimg.com/media/ALBUM0?format=jpg&name=orig",
		"https://pbs.twimg.com/media/ALBUM1?format=jpg&name=orig",
		"https://pbs.twimg.com/media/ALBUM2?format=jpg&name=orig",
		"https://pbs.twimg.com/media/ALBUM3?format=jpg&name=orig",
	}
	delays := map[string]time.Duration{
		urls[0]: 80 * time.Millisecond,
		urls[1]: 55 * time.Millisecond,
		urls[2]: 30 * time.Millisecond,
		urls[3]: 5 * time.Millisecond,
	}

	var active atomic.Int32
	var maxActive atomic.Int32

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		u := req.URL.String()
		time.Sleep(delays[u])

		var body string
		for i, candidate := range urls {
			if candidate == u {
				body = fmt.Sprintf("PHOTO_PAYLOAD_%d", i)
				break
			}
		}
		return &http.Response{
			StatusCode:    200,
			Header:        http.Header{"Content-Type": {"image/jpeg"}},
			ContentLength: int64(len(body)),
			Body:          io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	dl, err := New(Options{
		HTTPClient:      client,
		ItemConcurrency: 4,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tweet := &models.ExtractedTweet{
		TweetID: "60606",
		Media: []models.MediaItem{
			{MediaType: models.MediaTypePhoto, URL: urls[0]},
			{MediaType: models.MediaTypePhoto, URL: urls[1]},
			{MediaType: models.MediaTypePhoto, URL: urls[2]},
			{MediaType: models.MediaTypePhoto, URL: urls[3]},
		},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 4 {
		t.Fatalf("got %d downloaded, want 4", len(batch.Downloaded))
	}
	if maxActive.Load() < 2 {
		t.Fatalf("expected parallel execution (peak active >= 2), got %d", maxActive.Load())
	}
	if maxActive.Load() > 4 {
		t.Fatalf("exceeded ItemConcurrency=4, peak active=%d", maxActive.Load())
	}

	for i := 0; i < 4; i++ {
		got := batch.Downloaded[i]
		wantPath := filepath.Join(tmpDir, fmt.Sprintf("60606_%02d.jpg", i+1))
		if got.FilePath != wantPath {
			t.Errorf("Downloaded[%d].FilePath = %q, want %q", i, got.FilePath, wantPath)
		}
		data, err := os.ReadFile(got.FilePath)
		wantBody := fmt.Sprintf("PHOTO_PAYLOAD_%d", i)
		if err != nil || string(data) != wantBody {
			t.Errorf("Downloaded[%d] content = %q (err=%v), want %q", i, string(data), err, wantBody)
		}
	}
}

func TestParallelBatchCancelsSiblingsAndCleansUpOnFatalError(t *testing.T) {
	tmpDir := t.TempDir()
	okURL := "https://pbs.twimg.com/media/OK1?format=jpg&name=orig"
	failURL := "https://pbs.twimg.com/media/FAIL2?format=jpg&name=orig"
	slowURL := "https://pbs.twimg.com/media/SLOW3?format=jpg&name=orig"

	var slowCancelled atomic.Bool
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case okURL:
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"image/jpeg"}},
				Body:       io.NopCloser(strings.NewReader("OKDATA")),
			}, nil
		case failURL:
			time.Sleep(15 * time.Millisecond)
			return &http.Response{
				StatusCode: 500,
				Body:       io.NopCloser(strings.NewReader("err")),
			}, nil
		case slowURL:
			select {
			case <-req.Context().Done():
				slowCancelled.Store(true)
				return nil, req.Context().Err()
			case <-time.After(2 * time.Second):
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"image/jpeg"}},
					Body:       io.NopCloser(strings.NewReader("LATE")),
				}, nil
			}
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	dl, err := New(Options{HTTPClient: client, ItemConcurrency: 3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet := &models.ExtractedTweet{
		TweetID: "61616",
		Media: []models.MediaItem{
			{MediaType: models.MediaTypePhoto, URL: okURL},
			{MediaType: models.MediaTypePhoto, URL: failURL},
			{MediaType: models.MediaTypePhoto, URL: slowURL},
		},
	}

	_, err = dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	var dlErr *models.DownloadError
	if !errors.As(err, &dlErr) {
		t.Fatalf("expected *models.DownloadError, got %v", err)
	}
	if !slowCancelled.Load() {
		t.Fatalf("expected sibling request context to be cancelled on fatal error")
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected failed batch files to be cleaned up, found %d files", len(entries))
	}
}

func TestSSRFHostSchemeCredentialsAndRedirects(t *testing.T) {
	badURLs := []string{
		"http://pbs.twimg.com/media/PLAINHTTP.jpg",
		"https://evil.example.com/media/hack.jpg",
		"https://pbs.twimg.com.evil.com/media/spoof.jpg",
		"https://not-twimg.com/media/spoof.jpg",
		"https://127.0.0.1/secret.mp4",
		"https://user:pass@pbs.twimg.com/media/cred.jpg",
		"https://user@pbs.twimg.com/media/cred2.jpg",
		"file:///etc/passwd",
	}

	for _, bad := range badURLs {
		t.Run(bad, func(t *testing.T) {
			tmpDir := t.TempDir()
			client := newMockClient(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("disallowed URL must never be requested: %s", req.URL.String())
				return nil, nil
			})
			dl, err := New(Options{HTTPClient: client})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			tweet := &models.ExtractedTweet{
				TweetID: "77777",
				Media:   []models.MediaItem{{MediaType: models.MediaTypePhoto, URL: bad}},
			}
			_, err = dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
			var dlErr *models.DownloadError
			if !errors.As(err, &dlErr) {
				t.Fatalf("expected *models.DownloadError for %q, got %v", bad, err)
			}
		})
	}

	t.Run("redirect to disallowed host rejected", func(t *testing.T) {
		tmpDir := t.TempDir()
		startURL := "https://d.fxtwitter.com/video/123.mp4"
		evilURL := "https://169.254.169.254/latest/meta-data/"
		var mu sync.Mutex
		var contacted []string

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			contacted = append(contacted, req.URL.String())
			mu.Unlock()
			if req.URL.String() == startURL {
				return &http.Response{
					StatusCode: 302,
					Header:     http.Header{"Location": {evilURL}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			t.Fatalf("must never follow redirect to disallowed host: %s", req.URL.String())
			return nil, nil
		})

		dl, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet := &models.ExtractedTweet{
			TweetID: "88888",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeVideo, URL: startURL}},
		}
		_, err = dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		var dlErr *models.DownloadError
		if !errors.As(err, &dlErr) {
			t.Fatalf("expected *models.DownloadError, got %v", err)
		}
		if len(contacted) != 1 || contacted[0] != startURL {
			t.Fatalf("unexpected contacted URLs: %v", contacted)
		}
	})

	t.Run("valid redirect between allowed hosts succeeds", func(t *testing.T) {
		tmpDir := t.TempDir()
		startURL := "https://d.vxtwitter.com/video/123.mp4"
		targetURL := "https://video.twimg.com/ext_tw_video/123/clip.mp4"

		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case startURL:
				return &http.Response{
					StatusCode: 302,
					Header:     http.Header{"Location": {targetURL}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			case targetURL:
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"video/mp4"}},
					Body:       io.NopCloser(strings.NewReader("REDIRECTED_MP4")),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		dl, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet := &models.ExtractedTweet{
			TweetID: "89898",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeVideo, URL: startURL}},
		}
		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 {
			t.Fatalf("unexpected result: %+v", batch)
		}
		data, err := os.ReadFile(batch.Downloaded[0].FilePath)
		if err != nil || string(data) != "REDIRECTED_MP4" {
			t.Fatalf("unexpected content: %q err=%v", data, err)
		}
	})
}

func TestThumbnailBestEffortAndFilenameSanitization(t *testing.T) {
	tmpDir := t.TempDir()
	vidURL := "https://d.vxtwitter.com/clip.mp4"
	bigThumb := "https://pbs.twimg.com/ext_tw_video_thumb/6/big.jpg"
	evilThumb := "https://evil.example.com/thumb.jpg"

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case vidURL:
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"video/mp4"}},
				Body:       io.NopCloser(strings.NewReader("OK1234")),
			}, nil
		case bigThumb:
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"image/jpeg"}, "Content-Length": {"307200"}},
				ContentLength: 307200,
				Body:          io.NopCloser(strings.NewReader("T")),
			}, nil
		default:
			t.Fatalf("unexpected request: %s", req.URL.String())
			return nil, nil
		}
	})

	dl, err := New(Options{
		HTTPClient: client,
		TranscodeGIF: func(_ context.Context, _ string, gifPath string, _ int64) error {
			return os.WriteFile(gifPath, []byte("GIF89aOK"), 0o644)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet := &models.ExtractedTweet{
		TweetID: "../../etc/passwd",
		Media: []models.MediaItem{
			{MediaType: models.MediaTypeGIF, URL: vidURL, ThumbnailURL: bigThumb},
			{MediaType: models.MediaTypeVideo, URL: vidURL, ThumbnailURL: evilThumb},
		},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if len(batch.Downloaded) != 2 {
		t.Fatalf("got %d downloaded, want 2", len(batch.Downloaded))
	}
	if batch.Downloaded[0].ThumbnailPath != "" || batch.Downloaded[1].ThumbnailPath != "" {
		t.Fatalf("oversized/disallowed thumbnails should be skipped: %+v", batch.Downloaded)
	}
	if filepath.Dir(batch.Downloaded[0].FilePath) != tmpDir || filepath.Base(batch.Downloaded[0].FilePath) != "etc_passwd_01.gif" {
		t.Fatalf("unexpected sanitized gif path: %q", batch.Downloaded[0].FilePath)
	}
	if filepath.Dir(batch.Downloaded[1].FilePath) != tmpDir || filepath.Base(batch.Downloaded[1].FilePath) != "etc_passwd_02.mp4" {
		t.Fatalf("unexpected sanitized video path: %q", batch.Downloaded[1].FilePath)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "etc_passwd_01.mp4")); !os.IsNotExist(statErr) {
		t.Fatalf("expected intermediate mp4 to be removed, stat err=%v", statErr)
	}
}

func TestWithTempDownloadDirCleanup(t *testing.T) {
	t.Run("normal return", func(t *testing.T) {
		var created string
		err := WithTempDownloadDir("x_test_", func(dir string) error {
			created = dir
			if !strings.HasPrefix(filepath.Base(dir), "x_test_") {
				t.Fatalf("unexpected dir prefix: %s", dir)
			}
			return os.WriteFile(filepath.Join(dir, "sample.bin"), []byte("hello"), 0o644)
		})
		if err != nil {
			t.Fatalf("WithTempDownloadDir: %v", err)
		}
		if _, statErr := os.Stat(created); !os.IsNotExist(statErr) {
			t.Fatalf("temp dir %s was not removed", created)
		}
	})

	t.Run("error return and default prefix", func(t *testing.T) {
		var created string
		boom := errors.New("boom")
		err := WithTempDownloadDir("", func(dir string) error {
			created = dir
			if !strings.HasPrefix(filepath.Base(dir), "x_images_download_") {
				t.Fatalf("expected default prefix x_images_download_, got %s", dir)
			}
			_ = os.WriteFile(filepath.Join(dir, "tmp.dat"), []byte("data"), 0o644)
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
		if _, statErr := os.Stat(created); !os.IsNotExist(statErr) {
			t.Fatalf("temp dir %s was not removed after error", created)
		}
	})
}

func TestDownloaderNewDefaults(t *testing.T) {
	dl, err := New(Options{})
	if err != nil {
		t.Fatalf("expected default New to succeed, got %v", err)
	}
	if dl.maxFileSizeBytes != DefaultMaxFileSizeBytes ||
		dl.telegramPhotoLimitBytes != DefaultTelegramPhotoLimitBytes ||
		dl.itemConcurrency != defaultItemConcurrency ||
		dl.transcodePassTimeout != defaultTranscodePassTimeout ||
		!dl.ownsClient || dl.client == nil || dl.transcodeGIF == nil {
		t.Fatalf("unexpected default downloader state: %+v", dl)
	}
	dl.Close()
}

func TestGIFMP4TranscodesAndReplacesIntermediateFile(t *testing.T) {
	tmpDir := t.TempDir()
	gifURL := "https://video.twimg.com/tweet_video/CLIP123.mp4"
	mp4Bytes := []byte("FAKE_SILENT_MP4_CLIP_DATA")
	gifBytes := []byte("GIF89aANIMATED_OUTPUT_PAYLOAD_12345")

	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != gifURL {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{
			StatusCode:    200,
			Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {fmt.Sprintf("%d", len(mp4Bytes))}},
			ContentLength: int64(len(mp4Bytes)),
			Body:          io.NopCloser(bytes.NewReader(mp4Bytes)),
		}, nil
	})

	var (
		called      bool
		gotMP4Path  string
		gotGIFPath  string
		gotMaxBytes int64
		gotSrcBytes []byte
	)

	dl, err := New(Options{
		HTTPClient:       client,
		MaxFileSizeBytes: 2048,
		TranscodeGIF: func(_ context.Context, mp4Path, gifPath string, maxBytes int64) error {
			called = true
			gotMP4Path = mp4Path
			gotGIFPath = gifPath
			gotMaxBytes = maxBytes
			data, readErr := os.ReadFile(mp4Path)
			if readErr != nil {
				return readErr
			}
			gotSrcBytes = data
			return os.WriteFile(gifPath, gifBytes, 0o644)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer dl.Close()

	tweet := &models.ExtractedTweet{
		TweetID: "90101",
		Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
	}

	batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
	if err != nil {
		t.Fatalf("DownloadTweetMedia: %v", err)
	}
	if !called {
		t.Fatalf("expected TranscodeGIF to be invoked for .mp4 GIF")
	}
	wantMP4 := filepath.Join(tmpDir, "90101_01.mp4")
	wantGIF := filepath.Join(tmpDir, "90101_01.gif")
	if gotMP4Path != wantMP4 || gotGIFPath != wantGIF || gotMaxBytes != 2048 {
		t.Fatalf("unexpected TranscodeGIF args: mp4=%q gif=%q maxBytes=%d", gotMP4Path, gotGIFPath, gotMaxBytes)
	}
	if !bytes.Equal(gotSrcBytes, mp4Bytes) {
		t.Fatalf("TranscodeGIF saw mp4 bytes %q, want %q", gotSrcBytes, mp4Bytes)
	}
	if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
		t.Fatalf("unexpected batch: %+v", batch)
	}
	got := batch.Downloaded[0]
	if got.FilePath != wantGIF {
		t.Fatalf("unexpected DownloadedMedia: %+v", got)
	}
	if _, statErr := os.Stat(wantMP4); !os.IsNotExist(statErr) {
		t.Fatalf("expected intermediate %s to be deleted, stat err=%v", wantMP4, statErr)
	}
	saved, err := os.ReadFile(wantGIF)
	if err != nil || !bytes.Equal(saved, gifBytes) {
		t.Fatalf("transcoded gif content mismatch: err=%v got=%q", err, saved)
	}
}

func TestRealGIFSkipsTranscodingAndFakeGIFHeaderTranscodes(t *testing.T) {
	for _, magic := range []string{"GIF89a", "GIF87a"} {
		t.Run("skips transcode for real "+magic, func(t *testing.T) {
			tmpDir := t.TempDir()
			gifURL := "https://pbs.twimg.com/tweet_video/ALREADY.gif"
			gifBytes := []byte(magic + "REAL_GIF_BYTES")

			client := newMockClient(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    200,
					Header:        http.Header{"Content-Type": {"image/gif"}, "Content-Length": {fmt.Sprintf("%d", len(gifBytes))}},
					ContentLength: int64(len(gifBytes)),
					Body:          io.NopCloser(bytes.NewReader(gifBytes)),
				}, nil
			})

			dl, err := New(Options{
				HTTPClient: client,
				TranscodeGIF: func(_ context.Context, _, _ string, _ int64) error {
					t.Fatalf("TranscodeGIF must not be invoked for already-real %s file", magic)
					return nil
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			tweet := &models.ExtractedTweet{
				TweetID: "90201",
				Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
			}
			batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
			if err != nil {
				t.Fatalf("DownloadTweetMedia: %v", err)
			}
			if len(batch.Downloaded) != 1 {
				t.Fatalf("got %d downloaded, want 1", len(batch.Downloaded))
			}
			got := batch.Downloaded[0]
			wantPath := filepath.Join(tmpDir, "90201_01.gif")
			if got.FilePath != wantPath {
				t.Fatalf("unexpected DownloadedMedia: %+v", got)
			}
			saved, err := os.ReadFile(wantPath)
			if err != nil || !bytes.Equal(saved, gifBytes) {
				t.Fatalf("saved gif mismatch: err=%v data=%q", err, saved)
			}
		})
	}

	t.Run("gif extension with non-GIF header stages source and transcodes", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeGIFURL := "https://pbs.twimg.com/tweet_video/MISNAMED.gif"
		mp4Bytes := []byte("NOT_A_REAL_GIF_HEADER")
		realGIFBytes := []byte("GIF89aCONVERTED_FROM_MISNAMED")

		client := newMockClient(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"image/gif"}},
				ContentLength: int64(len(mp4Bytes)),
				Body:          io.NopCloser(bytes.NewReader(mp4Bytes)),
			}, nil
		})

		var invoked bool
		dl, err := New(Options{
			HTTPClient: client,
			TranscodeGIF: func(_ context.Context, mp4Path, gifPath string, _ int64) error {
				invoked = true
				if mp4Path == gifPath {
					t.Fatalf("mp4Path and gifPath must differ when staging misnamed .gif")
				}
				src, readErr := os.ReadFile(mp4Path)
				if readErr != nil {
					return readErr
				}
				if !bytes.Equal(src, mp4Bytes) {
					t.Fatalf("staged source mismatch: got %q", src)
				}
				return os.WriteFile(gifPath, realGIFBytes, 0o644)
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		tweet := &models.ExtractedTweet{
			TweetID: "90202",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: fakeGIFURL}},
		}
		batch, err := dl.DownloadTweetMedia(context.Background(), tweet, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if !invoked || len(batch.Downloaded) != 1 {
			t.Fatalf("expected transcode invocation and 1 download, invoked=%v batch=%+v", invoked, batch)
		}
		wantPath := filepath.Join(tmpDir, "90202_01.gif")
		if batch.Downloaded[0].FilePath != wantPath {
			t.Fatalf("unexpected download: %+v", batch.Downloaded[0])
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 1 || entries[0].Name() != "90202_01.gif" {
			t.Fatalf("expected only final .gif in tmpDir, err=%v entries=%v", err, entries)
		}
	})

	t.Run("postcondition rejects transcoded GIF lacking GIF header", func(t *testing.T) {
		tmpDir := t.TempDir()
		gifURL := "https://video.twimg.com/tweet_video/BADOUT.mp4"
		client := newMockClient(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}},
				ContentLength: 8,
				Body:          io.NopCloser(strings.NewReader("MP4BYTES")),
			}, nil
		})
		dl, err := New(Options{
			HTTPClient: client,
			TranscodeGIF: func(_ context.Context, _, gifPath string, _ int64) error {
				return os.WriteFile(gifPath, []byte("NOT_GIF_OUTPUT"), 0o644)
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90203",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		var dlErr *models.DownloadError
		if !errors.As(err, &dlErr) || !strings.Contains(err.Error(), "postcondition") {
			t.Fatalf("expected postcondition *models.DownloadError, got %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected postcondition failure cleanup, err=%v count=%d", err, len(entries))
		}
	})
}

func TestGIFTranscodeOversizedAndErrorCleanup(t *testing.T) {
	gifURL := "https://video.twimg.com/tweet_video/ERRTEST.mp4"
	makeClient := func() *http.Client {
		return newMockClient(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}},
				ContentLength: 10,
				Body:          io.NopCloser(strings.NewReader("0123456789")),
			}, nil
		})
	}

	t.Run("TranscodeGIF returning errGIFOversized records OversizedMedia", func(t *testing.T) {
		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 100,
			TranscodeGIF: func(_ context.Context, _, gifPath string, _ int64) error {
				_ = os.WriteFile(gifPath, []byte("PARTIAL"), 0o644)
				return errGIFOversized
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		batch, err := dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90301",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 0 || len(batch.Oversized) != 1 || batch.Oversized[0].BestURL != gifURL {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})

	t.Run("TranscodeGIF writing file larger than limit records OversizedMedia", func(t *testing.T) {
		tmpDir := t.TempDir()
		oversizedData := append([]byte("GIF89a"), bytes.Repeat([]byte("X"), 150)...)
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 100,
			TranscodeGIF: func(_ context.Context, _, gifPath string, _ int64) error {
				return os.WriteFile(gifPath, oversizedData, 0o644)
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		batch, err := dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90302",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 0 || len(batch.Oversized) != 1 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		if batch.Oversized[0].EstimatedSize != int64(len(oversizedData)) {
			t.Fatalf("EstimatedSize = %d, want %d", batch.Oversized[0].EstimatedSize, len(oversizedData))
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})

	t.Run("TranscodeGIF writing empty file returns DownloadError and cleans up", func(t *testing.T) {
		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 100,
			TranscodeGIF: func(_ context.Context, _, gifPath string, _ int64) error {
				return os.WriteFile(gifPath, nil, 0o644)
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90303",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		var dlErr *models.DownloadError
		if !errors.As(err, &dlErr) {
			t.Fatalf("expected *models.DownloadError, got %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})

	t.Run("TranscodeGIF error cleans up both mp4 and partial gif", func(t *testing.T) {
		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 100,
			TranscodeGIF: func(_ context.Context, _, gifPath string, _ int64) error {
				_ = os.WriteFile(gifPath, []byte("PARTIAL_GIF"), 0o644)
				return errors.New("codec failure")
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90304",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		var dlErr *models.DownloadError
		if !errors.As(err, &dlErr) {
			t.Fatalf("expected *models.DownloadError, got %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})
}

func installFakeFFmpeg(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "ffmpeg_calls.log")
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"if [ \"${FAKE_FFMPEG_SLEEP:-}\" != \"\" ]; then\n" +
		"  exec sleep \"$FAKE_FFMPEG_SLEEP\"\n" +
		"fi\n" +
		"vf=\"\"\n" +
		"out=\"\"\n" +
		"while [ \"$#\" -gt 0 ]; do\n" +
		"  if [ \"$1\" = \"-vf\" ]; then\n" +
		"    shift\n" +
		"    vf=\"$1\"\n" +
		"  else\n" +
		"    out=\"$1\"\n" +
		"  fi\n" +
		"  shift\n" +
		"done\n" +
		"printf '%s\\n' \"$vf\" >> \"$FAKE_FFMPEG_LOG\"\n" +
		"case \"$vf\" in\n" +
		"  *fps=15*) printf '%s' \"$FAKE_FFMPEG_PASS1\" > \"$out\" ;;\n" +
		"  *fps=12*) printf '%s' \"$FAKE_FFMPEG_PASS2\" > \"$out\" ;;\n" +
		"  *fps=8*)  printf '%s' \"$FAKE_FFMPEG_PASS3\" > \"$out\" ;;\n" +
		"  *) echo \"unexpected filter: $vf\" >&2; exit 2 ;;\n" +
		"esac\n"
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	t.Setenv("FAKE_FFMPEG_LOG", logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func TestBuiltInTranscodeMP4ToGIFFakeFFmpeg(t *testing.T) {
	gifURL := "https://video.twimg.com/tweet_video/FFMPEG_TEST.mp4"
	mp4Payload := []byte("FAKE_MP4_PAYLOAD")
	pass1Data := "GIF89a" + strings.Repeat("1", 500)
	pass2Data := "GIF89a" + strings.Repeat("2", 100)
	pass3Data := "GIF89a" + strings.Repeat("3", 50)

	makeClient := func() *http.Client {
		return newMockClient(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"video/mp4"}, "Content-Length": {fmt.Sprintf("%d", len(mp4Payload))}},
				ContentLength: int64(len(mp4Payload)),
				Body:          io.NopCloser(bytes.NewReader(mp4Payload)),
			}, nil
		})
	}

	t.Run("Pass 1 succeeds within maxBytes", func(t *testing.T) {
		logPath := installFakeFFmpeg(t)
		t.Setenv("FAKE_FFMPEG_PASS1", pass1Data)
		t.Setenv("FAKE_FFMPEG_PASS2", pass2Data)
		t.Setenv("FAKE_FFMPEG_PASS3", pass3Data)

		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 1000,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90401",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		got := batch.Downloaded[0]
		wantGIF := filepath.Join(tmpDir, "90401_01.gif")
		info, err := os.Stat(got.FilePath)
		if err != nil || got.FilePath != wantGIF || info.Size() != int64(len(pass1Data)) {
			t.Fatalf("unexpected DownloadedMedia: %+v err=%v", got, err)
		}
		if _, statErr := os.Stat(filepath.Join(tmpDir, "90401_01.mp4")); !os.IsNotExist(statErr) {
			t.Fatalf("expected intermediate mp4 to be deleted")
		}
		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
		if len(lines) != 1 || lines[0] != gifTranscodeFilters[0] {
			t.Fatalf("unexpected ffmpeg filter calls: %v", lines)
		}
	})

	t.Run("Pass 1 exceeds maxBytes falls back to Pass 2", func(t *testing.T) {
		logPath := installFakeFFmpeg(t)
		t.Setenv("FAKE_FFMPEG_PASS1", pass1Data)
		t.Setenv("FAKE_FFMPEG_PASS2", pass2Data)
		t.Setenv("FAKE_FFMPEG_PASS3", pass3Data)

		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 300,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90402",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 1 || len(batch.Oversized) != 0 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		got := batch.Downloaded[0]
		wantGIF := filepath.Join(tmpDir, "90402_01.gif")
		if got.FilePath != wantGIF {
			t.Fatalf("unexpected DownloadedMedia: %+v", got)
		}
		saved, err := os.ReadFile(wantGIF)
		if err != nil || string(saved) != pass2Data {
			t.Fatalf("unexpected gif output: err=%v len=%d", err, len(saved))
		}
		if _, statErr := os.Stat(filepath.Join(tmpDir, "90402_01.mp4")); !os.IsNotExist(statErr) {
			t.Fatalf("expected intermediate mp4 to be deleted")
		}
		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
		if len(lines) != 2 || lines[0] != gifTranscodeFilters[0] || lines[1] != gifTranscodeFilters[1] {
			t.Fatalf("expected Pass 1 -> Pass 2 calls, got %v", lines)
		}
	})

	t.Run("all 3 passes exceed maxBytes records OversizedMedia without leftovers", func(t *testing.T) {
		logPath := installFakeFFmpeg(t)
		t.Setenv("FAKE_FFMPEG_PASS1", pass1Data)
		t.Setenv("FAKE_FFMPEG_PASS2", pass2Data)
		t.Setenv("FAKE_FFMPEG_PASS3", pass3Data)

		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 40,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		batch, err := dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90403",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		if err != nil {
			t.Fatalf("DownloadTweetMedia: %v", err)
		}
		if len(batch.Downloaded) != 0 || len(batch.Oversized) != 1 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		over := batch.Oversized[0]
		if over.BestURL != gifURL || over.EstimatedSize != int64(len(pass3Data)) {
			t.Fatalf("unexpected OversizedMedia: %+v", over)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
		if len(lines) != 3 ||
			lines[0] != gifTranscodeFilters[0] ||
			lines[1] != gifTranscodeFilters[1] ||
			lines[2] != gifTranscodeFilters[2] {
			t.Fatalf("expected all 3 passes, got %v", lines)
		}
	})

	t.Run("per-pass ffmpeg timeout aborts hung transcode and cleans up", func(t *testing.T) {
		_ = installFakeFFmpeg(t)
		t.Setenv("FAKE_FFMPEG_SLEEP", "5")
		t.Setenv("FAKE_FFMPEG_PASS1", pass1Data)

		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:           makeClient(),
			MaxFileSizeBytes:     1000,
			TranscodePassTimeout: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		start := time.Now()
		_, err = dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90405",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		elapsed := time.Since(start)
		if elapsed > 3*time.Second {
			t.Fatalf("transcode timeout took too long: %v", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded in chain, got %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files after timeout, err=%v count=%d", err, len(entries))
		}
	})

	t.Run("missing ffmpeg in PATH returns clear error and removes mp4", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		tmpDir := t.TempDir()
		dl, err := New(Options{
			HTTPClient:       makeClient(),
			MaxFileSizeBytes: 1000,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		_, err = dl.DownloadTweetMedia(context.Background(), &models.ExtractedTweet{
			TweetID: "90404",
			Media:   []models.MediaItem{{MediaType: models.MediaTypeGIF, URL: gifURL}},
		}, tmpDir)
		var dlErr *models.DownloadError
		if !errors.As(err, &dlErr) {
			t.Fatalf("expected *models.DownloadError, got %v", err)
		}
		if !strings.Contains(err.Error(), "ffmpeg") {
			t.Fatalf("expected error mentioning ffmpeg, got %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected zero leftover files, err=%v count=%d", err, len(entries))
		}
	})
}

func TestRealFFmpegTranscodeMP4ToGIF(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed in PATH")
	}

	tmpDir := t.TempDir()
	mp4Path := filepath.Join(tmpDir, "tiny.mp4")
	gifPath := filepath.Join(tmpDir, "tiny.gif")

	genCmd := exec.CommandContext(
		context.Background(),
		ffmpegBin,
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "testsrc=duration=0.3:size=64x64:rate=10",
		"-pix_fmt", "yuv420p",
		mp4Path,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic mp4: %v (%s)", err, string(out))
	}

	if err := transcodeMP4ToGIF(context.Background(), mp4Path, gifPath, 5*1024*1024, 30*time.Second); err != nil {
		t.Fatalf("transcodeMP4ToGIF with real ffmpeg: %v", err)
	}
	if !isRealGIFFile(gifPath) {
		t.Fatalf("real ffmpeg output %s is not a valid GIF87a/GIF89a file", gifPath)
	}
}
