package extractor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"x-images-download/internal/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockClient(fn roundTripFunc) *http.Client {
	return &http.Client{Transport: fn}
}

func jsonResponse(status int, payload any) *http.Response {
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}
}

func textResponse(status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestParseTweetID(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://x.com/alice/status/1890123456789012345", "1890123456789012345"},
		{"https://www.x.com/alice/status/1890123456789012345?s=20&t=xyz", "1890123456789012345"},
		{"https://mobile.x.com/alice/status/123456789/photo/1", "123456789"},
		{"https://mobile.x.com/alice/status/123456789/video/1", "123456789"},
		{"https://twitter.com/alice/status/987654321", "987654321"},
		{"https://www.twitter.com/alice/statuses/987654321", "987654321"},
		{"https://mobile.twitter.com/i/status/111222333", "111222333"},
		{"https://x.com/i/web/status/444555666", "444555666"},
		{"https://fxtwitter.com/bob/status/10001", "10001"},
		{"https://vxtwitter.com/bob/status/10002", "10002"},
		{"https://fixupx.com/bob/status/10003", "10003"},
		{"https://fixvx.com/bob/status/10004", "10004"},
		{"https://twittpr.com/bob/status/10005", "10005"},
		{"https://girlcockx.com/bob/status/10006", "10006"},
		{"https://x.com/alice/status/555666！", "555666"},
		{"https://example.com/bob/status/10007", ""},
		{"https://x.com/home", ""},
		{"https://x.com/bob/status/notanumber", ""},
		{"ftp://x.com/bob/status/12345", ""},
		{"", ""},
	}

	for _, tc := range cases {
		if got := parseTweetID(tc.url); got != tc.want {
			t.Errorf("parseTweetID(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestExtractXTargetsAllFormatsAndPunctuation(t *testing.T) {
	text := "快看这个https://x.com/user1/status/1001！太强了\n" +
		"还有 (https://twitter.com/i/web/status/1002)，" +
		"[https://fxtwitter.com/u/status/1003]。" +
		"<https://vxtwitter.com/u/status/1004>;" +
		"https://fixupx.com/u/status/1005," +
		"https://fixvx.com/u/status/1006." +
		"https://twittpr.com/u/status/1007？" +
		"“https://girlcockx.com/u/status/1008”：" +
		"’https://mobile.x.com/i/status/1009’；" +
		"https://t.co/AbCdEf123! " +
		"https://pbs.twimg.com/media/GAbCdEf.jpg? " +
		"https://pbs.twimg.com/tweet_video/Gif123.mp4 " +
		"https://video.twimg.com/ext_tw_video/1/pu/vid/720x1280/v.mp4 " +
		"https://x.com/home https://t.co/ https://pbs.twimg.com/profile_images/1/a.jpg " +
		"https://example.com/u/status/9999"

	got := ExtractXTargets(text, 20)
	want := []string{
		"https://x.com/user1/status/1001",
		"https://twitter.com/i/web/status/1002",
		"https://fxtwitter.com/u/status/1003",
		"https://vxtwitter.com/u/status/1004",
		"https://fixupx.com/u/status/1005",
		"https://fixvx.com/u/status/1006",
		"https://twittpr.com/u/status/1007",
		"https://girlcockx.com/u/status/1008",
		"https://mobile.x.com/i/status/1009",
		"https://t.co/AbCdEf123",
		"https://pbs.twimg.com/media/GAbCdEf.jpg",
		"https://pbs.twimg.com/tweet_video/Gif123.mp4",
		"https://video.twimg.com/ext_tw_video/1/pu/vid/720x1280/v.mp4",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractXTargets mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestExtractXTargetsDeduplicationAndMaxTargets(t *testing.T) {
	text := "https://x.com/a/status/111?s=20 " +
		"https://twitter.com/a/status/111 " +
		"https://fxtwitter.com/a/status/111/photo/1 " +
		"https://x.com/b/status/222 " +
		"https://x.com/c/status/333 " +
		"https://x.com/d/status/444 " +
		"https://x.com/e/status/555 " +
		"https://x.com/f/status/666"

	got2 := ExtractXTargets(text, 2)
	want2 := []string{
		"https://x.com/a/status/111?s=20",
		"https://x.com/b/status/222",
	}
	if !reflect.DeepEqual(got2, want2) {
		t.Fatalf("ExtractXTargets(max=2) = %#v, want %#v", got2, want2)
	}

	gotDefault := ExtractXTargets(text, 0)
	if len(gotDefault) != 5 {
		t.Fatalf("ExtractXTargets(max=0) returned %d targets, want default 5: %#v", len(gotDefault), gotDefault)
	}
	gotNeg := ExtractXTargets(text, -3)
	if len(gotNeg) != 5 {
		t.Fatalf("ExtractXTargets(max=-3) returned %d targets, want default 5", len(gotNeg))
	}
}

func TestUpgradeTwimgPhotoURL(t *testing.T) {
	cases := []struct {
		raw      string
		wantOrig string
		wantFB   []string
	}{
		{
			raw:      "https://pbs.twimg.com/media/ABC123.jpg",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=jpg&name=orig",
			wantFB: []string{
				"https://pbs.twimg.com/media/ABC123?format=jpg&name=large",
				"https://pbs.twimg.com/media/ABC123.jpg",
			},
		},
		{
			raw:      "https://pbs.twimg.com/media/ABC123.png:large",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=png&name=orig",
			wantFB: []string{
				"https://pbs.twimg.com/media/ABC123?format=png&name=large",
				"https://pbs.twimg.com/media/ABC123.png:large",
			},
		},
		{
			raw:      "https://pbs.twimg.com/media/ABC123.webp",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=webp&name=orig",
			wantFB: []string{
				"https://pbs.twimg.com/media/ABC123?format=webp&name=large",
				"https://pbs.twimg.com/media/ABC123.webp",
			},
		},
		{
			raw:      "https://pbs.twimg.com/media/ABC123?format=jpg&name=small",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=jpg&name=orig",
			wantFB: []string{
				"https://pbs.twimg.com/media/ABC123?format=jpg&name=large",
				"https://pbs.twimg.com/media/ABC123?format=jpg&name=small",
			},
		},
		{
			raw:      "https://pbs.twimg.com/media/ABC123?format=png&name=orig",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=png&name=orig",
			wantFB:   []string{"https://pbs.twimg.com/media/ABC123?format=png&name=large"},
		},
		{
			raw:      "https://pbs.twimg.com/media/ABC123?format=jpg&name=large",
			wantOrig: "https://pbs.twimg.com/media/ABC123?format=jpg&name=orig",
			wantFB:   []string{"https://pbs.twimg.com/media/ABC123?format=jpg&name=large"},
		},
		{
			raw:      "http://pbs.twimg.com/media/HTTP1.jpg",
			wantOrig: "https://pbs.twimg.com/media/HTTP1?format=jpg&name=orig",
			wantFB: []string{
				"https://pbs.twimg.com/media/HTTP1?format=jpg&name=large",
				"https://pbs.twimg.com/media/HTTP1.jpg",
			},
		},
		{
			raw:      "https://example.com/photo.jpg",
			wantOrig: "https://example.com/photo.jpg",
			wantFB:   nil,
		},
	}

	for _, tc := range cases {
		gotOrig, gotFB := upgradeTwimgPhotoURL(tc.raw)
		if gotOrig != tc.wantOrig {
			t.Errorf("upgradeTwimgPhotoURL(%q) orig = %q, want %q", tc.raw, gotOrig, tc.wantOrig)
		}
		if !reflect.DeepEqual(gotFB, tc.wantFB) {
			t.Errorf("upgradeTwimgPhotoURL(%q) fallbacks = %#v, want %#v", tc.raw, gotFB, tc.wantFB)
		}
	}
}

func TestGenerateSyndicationToken(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"1", "bhi2ay3f28n"},
		{"20", "6dq1a2xwd93"},
		{"12345", "31esng3xq8a"},
		{"440322224407314432", "12fb9qdo78ad"},
		{"1631781081410605056", "3yee3buhqd4"},
		{"1890123456789012345", "4kxzxd41gwt"},
		{"1899999999999999999", "4ltxr9b3f"},
		{"1234567890123456789", "2zqic77uqyk"},
		{"", ""},
		{"not-a-number", ""},
	}

	for _, tc := range cases {
		if got := generateSyndicationToken(tc.id); got != tc.want {
			t.Errorf("generateSyndicationToken(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestFxTwitterSinglePhoto(t *testing.T) {
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://api.fxtwitter.com/i/status/10001" {
			t.Fatalf("unexpected request URL: %s", req.URL.String())
		}
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id": "10001",
				"media": map[string]any{
					"all": []any{
						map[string]any{
							"type":   "photo",
							"url":    "https://pbs.twimg.com/media/SUNSET.jpg",
							"width":  2048,
							"height": 1536,
						},
					},
				},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer ext.Close()

	tweet, err := ext.Extract(context.Background(), "https://x.com/alice/status/10001")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	if tweet.TweetID != "10001" || tweet.Provider != "fxtwitter" {
		t.Fatalf("unexpected tweet metadata: %+v", tweet)
	}
	if len(tweet.Media) != 1 {
		t.Fatalf("expected 1 media item, got %d", len(tweet.Media))
	}
	item := tweet.Media[0]
	if item.MediaType != models.MediaTypePhoto ||
		item.URL != "https://pbs.twimg.com/media/SUNSET?format=jpg&name=orig" ||
		item.Width != 2048 || item.Height != 1536 {
		t.Fatalf("unexpected photo item: %+v", item)
	}
	wantFB := []string{
		"https://pbs.twimg.com/media/SUNSET?format=jpg&name=large",
		"https://pbs.twimg.com/media/SUNSET.jpg",
	}
	if !reflect.DeepEqual(item.FallbackURLs, wantFB) {
		t.Fatalf("fallback URLs = %#v, want %#v", item.FallbackURLs, wantFB)
	}
}

func TestFxTwitterFourPhotoAlbum(t *testing.T) {
	photos := []any{
		map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/IMG1.png", "width": 1000, "height": 800},
		map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/IMG2.png", "width": 1000, "height": 800},
		map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/IMG3.png", "width": 1000, "height": 800},
		map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/IMG4.png", "width": 1000, "height": 800},
	}

	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id":    "20002",
				"media": map[string]any{"photos": photos},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://twitter.com/bob/status/20002")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(tweet.Media) != 4 {
		t.Fatalf("got %d media, want 4", len(tweet.Media))
	}
	wantURLs := []string{
		"https://pbs.twimg.com/media/IMG1?format=png&name=orig",
		"https://pbs.twimg.com/media/IMG2?format=png&name=orig",
		"https://pbs.twimg.com/media/IMG3?format=png&name=orig",
		"https://pbs.twimg.com/media/IMG4?format=png&name=orig",
	}
	for i, m := range tweet.Media {
		if m.MediaType != models.MediaTypePhoto || m.URL != wantURLs[i] {
			t.Errorf("media[%d] = (%s, %s), want (photo, %s)", i, m.MediaType, m.URL, wantURLs[i])
		}
	}
}

func TestFxTwitterGIFDetection(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id": "30003",
				"media": map[string]any{
					"all": []any{
						map[string]any{
							"type":          "video",
							"url":           "https://video.twimg.com/tweet_video/LOOP1.mp4",
							"thumbnail_url": "https://pbs.twimg.com/tweet_video_thumb/LOOP1.jpg",
							"width":         480,
							"height":        270,
							"variants": []any{
								map[string]any{
									"bitrate":      0,
									"content_type": "video/mp4",
									"url":          "https://video.twimg.com/tweet_video/LOOP1.mp4",
								},
							},
						},
					},
				},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://x.com/carol/status/30003")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(tweet.Media) != 1 || tweet.Media[0].MediaType != models.MediaTypeGIF {
		t.Fatalf("expected GIF, got %+v", tweet.Media)
	}
	if tweet.Media[0].ThumbnailURL != "https://pbs.twimg.com/tweet_video_thumb/LOOP1.jpg" {
		t.Fatalf("unexpected thumbnail URL: %s", tweet.Media[0].ThumbnailURL)
	}
}

func TestFxTwitterMultiBitrateVideoSorting(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id": "40004",
				"media": map[string]any{
					"all": []any{
						map[string]any{
							"type":          "video",
							"url":           "https://video.twimg.com/ext_tw_video/40004/pu/vid/640x360/med.mp4",
							"thumbnail_url": "https://pbs.twimg.com/ext_tw_video_thumb/40004/img/t.jpg",
							"duration":      22.5,
							"width":         1920,
							"height":        1080,
							"variants": []any{
								map[string]any{
									"content_type": "application/x-mpegURL",
									"url":          "https://video.twimg.com/ext_tw_video/40004/pl/master.m3u8",
								},
								map[string]any{
									"bitrate":      256000,
									"content_type": "video/mp4",
									"url":          "https://video.twimg.com/ext_tw_video/40004/pu/vid/480x270/low.mp4",
								},
								map[string]any{
									"bitrate":      6320000,
									"content_type": "video/mp4",
									"url":          "https://video.twimg.com/ext_tw_video/40004/pu/vid/1920x1080/hd.mp4",
								},
								map[string]any{
									"bitrate":      2176000,
									"content_type": "video/mp4",
									"url":          "https://video.twimg.com/ext_tw_video/40004/pu/vid/1280x720/mid.mp4",
								},
							},
						},
					},
				},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://x.com/dave/status/40004")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	item := tweet.Media[0]
	if item.MediaType != models.MediaTypeVideo {
		t.Fatalf("got %s, want video", item.MediaType)
	}
	if item.URL != "https://video.twimg.com/ext_tw_video/40004/pu/vid/1920x1080/hd.mp4" {
		t.Fatalf("got primary URL %s", item.URL)
	}
	wantFB := []string{
		"https://video.twimg.com/ext_tw_video/40004/pu/vid/1280x720/mid.mp4",
		"https://video.twimg.com/ext_tw_video/40004/pu/vid/480x270/low.mp4",
		"https://video.twimg.com/ext_tw_video/40004/pu/vid/640x360/med.mp4",
	}
	if !reflect.DeepEqual(item.FallbackURLs, wantFB) {
		t.Fatalf("fallbacks = %#v, want %#v", item.FallbackURLs, wantFB)
	}
	if item.DurationSeconds != 22.5 {
		t.Fatalf("duration = %v, want 22.5", item.DurationSeconds)
	}
	for _, fb := range item.FallbackURLs {
		if strings.Contains(fb, ".m3u8") {
			t.Fatalf("unexpected m3u8 fallback: %s", fb)
		}
	}
}

func TestFxTwitterMixedMediaAllOrder(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id": "50005",
				"media": map[string]any{
					"all": []any{
						map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/P1.jpg"},
						map[string]any{
							"type": "video",
							"url":  "https://video.twimg.com/v1.mp4",
							"variants": []any{
								map[string]any{"bitrate": 832000, "content_type": "video/mp4", "url": "https://video.twimg.com/v1.mp4"},
							},
						},
						map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/P2.jpg"},
					},
					"photos": []any{
						map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/P1.jpg"},
						map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/P2.jpg"},
					},
					"videos": []any{
						map[string]any{"type": "video", "url": "https://video.twimg.com/v1.mp4"},
					},
				},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://x.com/eve/status/50005")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	gotTypes := []models.MediaType{tweet.Media[0].MediaType, tweet.Media[1].MediaType, tweet.Media[2].MediaType}
	wantTypes := []models.MediaType{models.MediaTypePhoto, models.MediaTypeVideo, models.MediaTypePhoto}
	if !reflect.DeepEqual(gotTypes, wantTypes) {
		t.Fatalf("media order = %v, want %v", gotTypes, wantTypes)
	}
}

func TestFxTwitterQuotedTweetFallback(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id": "60006",
				"quote": map[string]any{
					"id": "60000",
					"media": map[string]any{
						"all": []any{
							map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/QUOTE1.jpg"},
						},
					},
				},
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://x.com/frank/status/60006")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(tweet.Media) != 1 || tweet.Media[0].URL != "https://pbs.twimg.com/media/QUOTE1?format=jpg&name=orig" {
		t.Fatalf("unexpected quoted tweet result: %+v", tweet)
	}
}

func TestFxTwitterNoMediaFoundReturnsImmediately(t *testing.T) {
	var calls []string
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.String())
		return jsonResponse(200, map[string]any{
			"code": 200,
			"tweet": map[string]any{
				"id":   "70007",
				"text": "Just text, no media",
			},
		}), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = ext.Extract(context.Background(), "https://x.com/grace/status/70007")
	if !errors.Is(err, models.ErrNoMediaFound) {
		t.Fatalf("expected ErrNoMediaFound, got %v", err)
	}
	if len(calls) != 1 || calls[0] != "https://api.fxtwitter.com/i/status/70007" {
		t.Fatalf("should not fail over on valid text-only tweet, calls = %v", calls)
	}
}

func TestFxTwitter404ReturnsTerminalErrorImmediately(t *testing.T) {
	t.Run("http 404", func(t *testing.T) {
		var calls []string
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.URL.String())
			return jsonResponse(404, map[string]any{"code": 404, "message": "NOT_FOUND"}), nil
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = ext.Extract(context.Background(), "https://x.com/nobody/status/40404")
		var extErr *models.ExtractionError
		if !errors.As(err, &extErr) || errors.Is(err, models.ErrNoMediaFound) {
			t.Fatalf("expected terminal *models.ExtractionError, got %T (%v)", err, err)
		}
		if len(calls) != 1 {
			t.Fatalf("should not fail over on HTTP 404, calls = %v", calls)
		}
	})

	t.Run("json code 404", func(t *testing.T) {
		var calls []string
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.URL.String())
			return jsonResponse(200, map[string]any{"code": "404", "message": "NOT_FOUND"}), nil
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = ext.Extract(context.Background(), "https://x.com/nobody/status/40405")
		var extErr *models.ExtractionError
		if !errors.As(err, &extErr) || errors.Is(err, models.ErrNoMediaFound) {
			t.Fatalf("expected terminal *models.ExtractionError, got %T (%v)", err, err)
		}
		if len(calls) != 1 {
			t.Fatalf("should not fail over on JSON code 404, calls = %v", calls)
		}
	})
}

func TestProviderFailoverFxToVxToSyndication(t *testing.T) {
	t.Run("fx 502 -> vx with qrt", func(t *testing.T) {
		var calls []string
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			u := req.URL.String()
			calls = append(calls, u)
			if strings.Contains(u, "api.fxtwitter.com") {
				return textResponse(502, "Bad Gateway", nil), nil
			}
			if strings.Contains(u, "api.vxtwitter.com") {
				return jsonResponse(200, map[string]any{
					"tweetID":          "80008",
					"text":             "Quote via vx",
					"user_screen_name": "henry",
					"media_extended":   []any{},
					"qrt": map[string]any{
						"tweetID": "80000",
						"media_extended": []any{
							map[string]any{
								"type": "image",
								"url":  "https://pbs.twimg.com/media/VXPHOTO.jpg",
								"size": map[string]any{"width": 800, "height": 600},
							},
							map[string]any{
								"type":            "gif",
								"url":             "https://video.twimg.com/tweet_video/VXGIF.mp4",
								"thumbnail_url":   "https://pbs.twimg.com/tweet_video_thumb/VXGIF.jpg",
								"duration_millis": 3500,
							},
						},
					},
				}), nil
			}
			return textResponse(500, "unexpected", nil), nil
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/henry/status/80008")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(calls) != 2 || tweet.Provider != "vxtwitter" {
			t.Fatalf("unexpected failover result: calls=%v tweet=%+v", calls, tweet)
		}
		if len(tweet.Media) != 2 || tweet.Media[0].MediaType != models.MediaTypePhoto || tweet.Media[1].MediaType != models.MediaTypeGIF {
			t.Fatalf("unexpected media: %+v", tweet.Media)
		}
		if tweet.Media[0].URL != "https://pbs.twimg.com/media/VXPHOTO?format=jpg&name=orig" || tweet.Media[0].Width != 800 {
			t.Fatalf("unexpected photo item: %+v", tweet.Media[0])
		}
		if tweet.Media[1].DurationSeconds != 3.5 {
			t.Fatalf("unexpected GIF duration: %v", tweet.Media[1].DurationSeconds)
		}
	})

	t.Run("fx 503 + vx 500 -> syndication", func(t *testing.T) {
		var calls []string
		wantToken := generateSyndicationToken("90009")
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			u := req.URL.String()
			calls = append(calls, u)
			if strings.Contains(u, "api.fxtwitter.com") {
				return textResponse(503, "Unavailable", nil), nil
			}
			if strings.Contains(u, "api.vxtwitter.com") {
				return textResponse(500, "Error", nil), nil
			}
			if strings.Contains(u, "cdn.syndication.twimg.com") {
				if !strings.Contains(u, "id=90009") || !strings.Contains(u, "token="+wantToken) {
					t.Fatalf("unexpected syndication URL: %s", u)
				}
				return jsonResponse(200, map[string]any{
					"__typename": "Tweet",
					"id_str":     "90009",
					"text":       "Syndication fallback",
					"user":       map[string]any{"name": "Ivy", "screen_name": "ivy"},
					"mediaDetails": []any{
						map[string]any{
							"type":            "video",
							"media_url_https": "https://pbs.twimg.com/ext_tw_video_thumb/90009/img/thumb.jpg",
							"original_info":   map[string]any{"width": 1280, "height": 720},
							"video_info": map[string]any{
								"duration_millis": 14500,
								"variants": []any{
									map[string]any{"content_type": "application/x-mpegURL", "url": "https://video.twimg.com/pl/90009.m3u8"},
									map[string]any{"bitrate": 832000, "content_type": "video/mp4", "url": "https://video.twimg.com/vid/640x360/low.mp4"},
									map[string]any{"bitrate": 2176000, "content_type": "video/mp4", "url": "https://video.twimg.com/vid/1280x720/high.mp4"},
								},
							},
						},
						map[string]any{
							"type":            "animated_gif",
							"media_url_https": "https://pbs.twimg.com/tweet_video_thumb/SYNGIF.jpg",
							"video_info": map[string]any{
								"variants": []any{
									map[string]any{"bitrate": 0, "content_type": "video/mp4", "url": "https://video.twimg.com/tweet_video/SYNGIF.mp4"},
								},
							},
						},
					},
				}), nil
			}
			return textResponse(500, "unexpected", nil), nil
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/ivy/status/90009")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(calls) != 3 || tweet.Provider != "syndication" {
			t.Fatalf("unexpected syndication result: calls=%v tweet=%+v", calls, tweet)
		}
		if len(tweet.Media) != 2 || tweet.Media[0].MediaType != models.MediaTypeVideo || tweet.Media[1].MediaType != models.MediaTypeGIF {
			t.Fatalf("unexpected media: %+v", tweet.Media)
		}
		if tweet.Media[0].URL != "https://video.twimg.com/vid/1280x720/high.mp4" ||
			!reflect.DeepEqual(tweet.Media[0].FallbackURLs, []string{"https://video.twimg.com/vid/640x360/low.mp4"}) ||
			tweet.Media[0].DurationSeconds != 14.5 {
			t.Fatalf("unexpected video item: %+v", tweet.Media[0])
		}
	})

	t.Run("syndication quoted_tweet fallback", func(t *testing.T) {
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.String(), "cdn.syndication.twimg.com") {
				return jsonResponse(200, map[string]any{
					"__typename": "Tweet",
					"id_str":     "91000",
					"quoted_tweet": map[string]any{
						"id_str": "90999",
						"mediaDetails": []any{
							map[string]any{
								"type":            "photo",
								"media_url_https": "https://pbs.twimg.com/media/SYNQ.jpg",
								"original_info":   map[string]any{"width": 600, "height": 400},
							},
						},
					},
				}), nil
			}
			return textResponse(502, "bad gateway", nil), nil
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/jay/status/91000")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if tweet.Provider != "syndication" || tweet.Media[0].URL != "https://pbs.twimg.com/media/SYNQ?format=jpg&name=orig" {
			t.Fatalf("unexpected quoted syndication result: %+v", tweet)
		}
	})
}

func TestConfiguredProviderOrderAndValidation(t *testing.T) {
	if _, err := New(Options{Providers: []string{"bogus"}}); err == nil {
		t.Fatal("expected error for unknown provider")
	}

	var calls []string
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Host)
		if req.URL.Host == "api.vxtwitter.com" {
			return jsonResponse(200, map[string]any{
				"tweetID": "555",
				"media_extended": []any{
					map[string]any{"type": "image", "url": "https://pbs.twimg.com/media/ONLYVX.jpg"},
				},
			}), nil
		}
		return textResponse(500, "should not be called", nil), nil
	})

	ext, err := New(Options{
		HTTPClient: client,
		Providers:  []string{"vxtwitter", "syndication"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tweet, err := ext.Extract(context.Background(), "https://x.com/u/status/555")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if tweet.Provider != "vxtwitter" || !reflect.DeepEqual(calls, []string{"api.vxtwitter.com"}) {
		t.Fatalf("unexpected provider routing: provider=%q calls=%v", tweet.Provider, calls)
	}
}

func TestAllThreeProvidersFailReturnsExtractionError(t *testing.T) {
	var calls []string
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.String())
		return textResponse(503, "down", nil), nil
	})

	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer ext.Close()

	_, err = ext.Extract(context.Background(), "https://x.com/u/status/92000")
	var extErr *models.ExtractionError
	if !errors.As(err, &extErr) {
		t.Fatalf("expected *models.ExtractionError, got %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("expected exactly 3 provider calls (fxtwitter, vxtwitter, syndication), got %d: %v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "api.fxtwitter.com") ||
		!strings.Contains(calls[1], "api.vxtwitter.com") ||
		!strings.Contains(calls[2], "cdn.syndication.twimg.com") {
		t.Fatalf("unexpected provider call order: %v", calls)
	}
}

func TestTcoRedirectsAndSSRF(t *testing.T) {
	t.Run("multi-hop HTTP 301/302 to status", func(t *testing.T) {
		client := newMockClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://t.co/hop1":
				return textResponse(301, "", map[string]string{"Location": "https://t.co/hop2"}), nil
			case "https://t.co/hop2":
				return textResponse(302, "", map[string]string{"Location": "https://x.com/alice/status/123456"}), nil
			case "https://api.fxtwitter.com/i/status/123456":
				return jsonResponse(200, map[string]any{
					"code": 200,
					"tweet": map[string]any{
						"id": "123456",
						"media": map[string]any{
							"all": []any{
								map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/TCO1.jpg"},
							},
						},
					},
				}), nil
			default:
				return textResponse(404, "", nil), nil
			}
		})

		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://t.co/hop1")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if tweet.TweetID != "123456" || tweet.Media[0].URL != "https://pbs.twimg.com/media/TCO1?format=jpg&name=orig" {
			t.Fatalf("unexpected tweet: %+v", tweet)
		}
	})

	t.Run("HTTP 200 meta refresh and title redirects", func(t *testing.T) {
		htmlCases := []struct {
			name string
			html string
		}{
			{
				name: "meta refresh",
				html: `<html><head><META http-equiv="refresh" content="0;URL=https://pbs.twimg.com/media/META1.jpg"></head></html>`,
			},
			{
				name: "title url",
				html: `<html><head><title>https://pbs.twimg.com/media/TITLE1.png</title></head></html>`,
			},
			{
				name: "location replace",
				html: `<script>window.opener=null;location.replace("https:\/\/pbs.twimg.com\/media\/JS1.webp")</script>`,
			},
		}

		for _, tc := range htmlCases {
			t.Run(tc.name, func(t *testing.T) {
				client := newMockClient(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://t.co/htmlhop" {
						return textResponse(200, tc.html, map[string]string{"Content-Type": "text/html"}), nil
					}
					t.Fatalf("unexpected network call: %s", req.URL.String())
					return nil, nil
				})
				ext, err := New(Options{HTTPClient: client})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				tweet, err := ext.Extract(context.Background(), "https://t.co/htmlhop")
				if err != nil {
					t.Fatalf("Extract(%s): %v", tc.name, err)
				}
				if tweet.Provider != "direct" || len(tweet.Media) != 1 || tweet.Media[0].MediaType != models.MediaTypePhoto {
					t.Fatalf("unexpected direct result: %+v", tweet)
				}
			})
		}
	})

	t.Run("SSRF block on disallowed redirect target", func(t *testing.T) {
		evilTargets := []string{
			"http://127.0.0.1:8080/internal",
			"http://169.254.169.254/latest/meta-data/",
			"https://evil.example.com/user/status/12345",
			"file:///etc/passwd",
			"https://user:pass@x.com/alice/status/12345",
		}

		for _, evil := range evilTargets {
			var contacted []string
			client := newMockClient(func(req *http.Request) (*http.Response, error) {
				contacted = append(contacted, req.URL.String())
				if req.URL.String() == "https://t.co/evil" {
					return textResponse(302, "", map[string]string{"Location": evil}), nil
				}
				t.Fatalf("must NEVER contact disallowed target: %s", req.URL.String())
				return nil, nil
			})

			ext, err := New(Options{HTTPClient: client})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = ext.Extract(context.Background(), "https://t.co/evil")
			var extErr *models.ExtractionError
			if !errors.As(err, &extErr) {
				t.Fatalf("expected *models.ExtractionError for %q, got %v", evil, err)
			}
			if !reflect.DeepEqual(contacted, []string{"https://t.co/evil"}) {
				t.Fatalf("unexpected contacted URLs for %q: %v", evil, contacted)
			}
		}
	})

	t.Run("too many redirect hops", func(t *testing.T) {
		client := newMockClient(func(_ *http.Request) (*http.Response, error) {
			return textResponse(302, "", map[string]string{"Location": "https://t.co/loop"}), nil
		})
		ext, err := New(Options{HTTPClient: client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = ext.Extract(context.Background(), "https://t.co/loop")
		var extErr *models.ExtractionError
		if !errors.As(err, &extErr) {
			t.Fatalf("expected ExtractionError for redirect loop, got %v", err)
		}
	})
}

func TestDirectMediaURLsWithoutNetworkCalls(t *testing.T) {
	client := newMockClient(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("direct media extraction must not make HTTP calls: %s", req.URL.String())
		return nil, nil
	})
	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	photoTweet, err := ext.Extract(context.Background(), "https://pbs.twimg.com/media/DIRECT1.jpg:small")
	if err != nil {
		t.Fatalf("direct photo: %v", err)
	}
	if photoTweet.Provider != "direct" || photoTweet.TweetID != "DIRECT1" ||
		photoTweet.Media[0].MediaType != models.MediaTypePhoto ||
		photoTweet.Media[0].URL != "https://pbs.twimg.com/media/DIRECT1?format=jpg&name=orig" {
		t.Fatalf("unexpected direct photo tweet: %+v", photoTweet)
	}

	gifTweet, err := ext.Extract(context.Background(), "http://pbs.twimg.com/tweet_video/DIRECTGIF.mp4")
	if err != nil {
		t.Fatalf("direct gif: %v", err)
	}
	if gifTweet.Provider != "direct" || gifTweet.Media[0].MediaType != models.MediaTypeGIF ||
		gifTweet.Media[0].URL != "https://pbs.twimg.com/tweet_video/DIRECTGIF.mp4" {
		t.Fatalf("unexpected direct gif tweet: %+v", gifTweet)
	}

	videoTweet, err := ext.Extract(context.Background(), "https://video.twimg.com/ext_tw_video/777/pu/vid/1280x720/clip.mp4")
	if err != nil {
		t.Fatalf("direct video: %v", err)
	}
	if videoTweet.Provider != "direct" || videoTweet.Media[0].MediaType != models.MediaTypeVideo ||
		videoTweet.Media[0].Width != 1280 || videoTweet.Media[0].Height != 720 {
		t.Fatalf("unexpected direct video tweet: %+v", videoTweet)
	}
}

func TestOversizedAPIResponseBodyCapped(t *testing.T) {
	oversizedBody := bytes.Repeat([]byte(" "), maxAPIResponseBytes+1024)
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(oversizedBody)),
		}, nil
	})
	ext, err := New(Options{HTTPClient: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = ext.Extract(context.Background(), "https://x.com/u/status/55555")
	var extErr *models.ExtractionError
	if !errors.As(err, &extErr) {
		t.Fatalf("expected ExtractionError for oversized API body, got %v", err)
	}
}

func TestNewDefaultClient(t *testing.T) {
	ext, err := New(Options{})
	if err != nil {
		t.Fatalf("expected default New to succeed, got %v", err)
	}
	if ext.timeout != defaultTimeout || !ext.ownsClient || ext.client == nil || ext.noRedirectClient == nil {
		t.Fatalf("unexpected default extractor state: %+v", ext)
	}
	ext.Close()
}
