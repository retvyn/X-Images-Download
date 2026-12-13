package extractor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"x-images-download/internal/models"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func rawJSONResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestGoldenProviderFixtures(t *testing.T) {
	t.Run("fxtwitter photo album fixture", func(t *testing.T) {
		body := loadFixture(t, "fxtwitter_album.json")
		ext, err := New(Options{
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return rawJSONResponse(body), nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/artist/status/1890123456789012345")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if tweet.Provider != "fxtwitter" || tweet.TweetID != "1890123456789012345" || len(tweet.Media) != 2 {
			t.Fatalf("unexpected tweet: %+v", tweet)
		}
		if tweet.Media[0].URL != "https://pbs.twimg.com/media/SEASON01?format=jpg&name=orig" ||
			tweet.Media[1].URL != "https://pbs.twimg.com/media/SEASON02?format=png&name=orig" ||
			tweet.Media[1].Width != 1920 || tweet.Media[1].Height != 1080 {
			t.Fatalf("unexpected media items: %+v", tweet.Media)
		}
	})

	t.Run("fxtwitter video with stringified bitrate and codecs", func(t *testing.T) {
		body := loadFixture(t, "fxtwitter_video.json")
		ext, err := New(Options{
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return rawJSONResponse(body), nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/u/status/1890123456789012346")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(tweet.Media) != 1 || tweet.Media[0].MediaType != models.MediaTypeVideo {
			t.Fatalf("unexpected media: %+v", tweet.Media)
		}
		v := tweet.Media[0]
		if v.URL != "https://video.twimg.com/ext_tw_video/1890123456789012346/pu/vid/1920x1080/hd.mp4" ||
			v.DurationSeconds != 18.75 || len(v.FallbackURLs) != 1 {
			t.Fatalf("unexpected video: %+v", v)
		}
	})

	t.Run("vxtwitter QRT mixed photo + gif fixture", func(t *testing.T) {
		body := loadFixture(t, "vxtwitter_qrt_mixed.json")
		ext, err := New(Options{
			Providers: []string{"vxtwitter"},
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return rawJSONResponse(body), nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/u/status/1890123456789012347")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if tweet.Provider != "vxtwitter" || len(tweet.Media) != 2 ||
			tweet.Media[0].MediaType != models.MediaTypePhoto ||
			tweet.Media[1].MediaType != models.MediaTypeGIF ||
			tweet.Media[1].DurationSeconds != 4.2 {
			t.Fatalf("unexpected vxtwitter tweet: %+v", tweet)
		}
	})

	t.Run("syndication video + gif fixture", func(t *testing.T) {
		body := loadFixture(t, "syndication_video_gif.json")
		ext, err := New(Options{
			Providers: []string{"syndication"},
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return rawJSONResponse(body), nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tweet, err := ext.Extract(context.Background(), "https://x.com/u/status/1890123456789012348")
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if tweet.Provider != "syndication" || len(tweet.Media) != 2 ||
			tweet.Media[0].MediaType != models.MediaTypeVideo ||
			tweet.Media[0].DurationSeconds != 9.5 ||
			tweet.Media[1].MediaType != models.MediaTypeGIF {
			t.Fatalf("unexpected syndication tweet: %+v", tweet)
		}
	})

	t.Run("syndication tombstone fails over as provider error", func(t *testing.T) {
		body := loadFixture(t, "syndication_tombstone.json")
		ext, err := New(Options{
			Providers: []string{"syndication"},
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return rawJSONResponse(body), nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = ext.Extract(context.Background(), "https://x.com/u/status/1890123456789012349")
		var extErr *models.ExtractionError
		if !errors.As(err, &extErr) || !strings.Contains(err.Error(), "TweetTombstone") {
			t.Fatalf("expected TweetTombstone ExtractionError, got %v", err)
		}
	})
}

func TestLiveUpstreamContract(t *testing.T) {
	if os.Getenv("RUN_LIVE_CONTRACT_TESTS") != "1" {
		t.Skip("set RUN_LIVE_CONTRACT_TESTS=1 to run live upstream provider contract checks")
	}

	targetURL := os.Getenv("LIVE_CONTRACT_TWEET_URL")
	if targetURL == "" {
		targetURL = "https://x.com/NASA/status/1850000000000000000"
	}

	for _, provider := range defaultProviderOrder {
		t.Run(provider, func(t *testing.T) {
			ext, err := New(Options{
				Timeout:   15 * time.Second,
				Providers: []string{provider},
			})
			if err != nil {
				t.Fatalf("New(%s): %v", provider, err)
			}
			defer ext.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			_, err = ext.Extract(ctx, targetURL)
			if err != nil && !errors.Is(err, models.ErrNoMediaFound) {
				t.Logf("live provider %s returned error (verify tweet URL or schema): %v", provider, err)
			}
		})
	}
}
