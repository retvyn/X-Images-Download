package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"x-images-download/internal/bot"
	"x-images-download/internal/config"
	"x-images-download/internal/downloader"
	"x-images-download/internal/extractor"
	"x-images-download/internal/telegram"
)

type stubExtractor struct {
	bot.MediaExtractor
}

func (s *stubExtractor) Close() {}

type stubDownloader struct {
	bot.MediaDownloader
}

func (s *stubDownloader) Close() {}

type stubTelegramAPI struct {
	cancelOnPoll context.CancelFunc
	getMeErr     error
}

func (s *stubTelegramAPI) GetMe(_ context.Context) (*telegram.User, error) {
	if s.getMeErr != nil {
		return nil, s.getMeErr
	}
	return &telegram.User{ID: 1, IsBot: true, FirstName: "X-Images-Download", Username: "x_images_download_bot"}, nil
}
func (s *stubTelegramAPI) DeleteWebhook(_ context.Context, _ bool) error {
	return nil
}
func (s *stubTelegramAPI) GetUpdates(ctx context.Context, _ int64, _ int) ([]telegram.Update, error) {
	if s.cancelOnPoll != nil {
		s.cancelOnPoll()
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (s *stubTelegramAPI) SendMessage(_ context.Context, _ telegram.SendMessageParams) (*telegram.Message, error) {
	return &telegram.Message{MessageID: 1}, nil
}
func (s *stubTelegramAPI) DeleteMessage(_ context.Context, _ int64, _ int64) error {
	return nil
}
func (s *stubTelegramAPI) SendChatAction(_ context.Context, _ int64, _ telegram.ChatAction) error {
	return nil
}
func (s *stubTelegramAPI) SendPhoto(_ context.Context, _ telegram.SendPhotoParams) (*telegram.Message, error) {
	return &telegram.Message{MessageID: 2}, nil
}
func (s *stubTelegramAPI) SendDocument(_ context.Context, _ telegram.SendDocumentParams) (*telegram.Message, error) {
	return &telegram.Message{MessageID: 3}, nil
}
func (s *stubTelegramAPI) SendVideo(_ context.Context, _ telegram.SendVideoParams) (*telegram.Message, error) {
	return &telegram.Message{MessageID: 4}, nil
}
func (s *stubTelegramAPI) SendVisualMediaGroup(_ context.Context, _, _ int64, _ []telegram.VisualInputMedia) ([]telegram.Message, error) {
	return nil, nil
}
func (s *stubTelegramAPI) SendDocumentMediaGroup(_ context.Context, _, _ int64, _ []telegram.DocumentInputMedia) ([]telegram.Message, error) {
	return nil, nil
}

func TestRunHelp(t *testing.T) {
	for _, flagArg := range []string{"--help", "-h"} {
		var stdout, stderr bytes.Buffer
		code := run([]string{flagArg}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run(%s) exit code = %d, want 0 (stderr=%s)", flagArg, code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{"X-Images-Download", "x-images-download", "--env-file", "--help"} {
			if !strings.Contains(out, want) {
				t.Errorf("help output missing %q: %s", want, out)
			}
		}
	}
}

func TestRunInvalidFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--unknown-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	errOut := stderr.String()
	for _, want := range []string{"参数解析错误", "x-images-download", "--env-file"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("invalid flag stderr missing %q\ngot: %s", want, errOut)
		}
	}
}

func TestRunMissingTokenShowsChineseGuide(t *testing.T) {
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	if err := os.Unsetenv("TELEGRAM_BOT_TOKEN"); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run(nil, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	errOut := stderr.String()
	for _, want := range []string{"TELEGRAM_BOT_TOKEN", "@BotFather", ".env.example", "X-Images-Download", "x-images-download"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("missing token stderr missing %q\ngot: %s", want, errOut)
		}
	}
}

func TestRunInvalidEnvConfigReturnsError(t *testing.T) {
	t.Run("invalid timeout env", func(t *testing.T) {
		t.Setenv("DOWNLOAD_TIMEOUT_SECONDS", "0")
		var stdout, stderr bytes.Buffer
		code := run(nil, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "DOWNLOAD_TIMEOUT_SECONDS") {
			t.Errorf("stderr = %q, want DOWNLOAD_TIMEOUT_SECONDS validation error", stderr.String())
		}
	})

	t.Run("missing explicit env file", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "missing.env")
		var stdout, stderr bytes.Buffer
		code := run([]string{"--env-file", missingPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "配置加载失败") {
			t.Errorf("stderr = %q, want config load failure message", stderr.String())
		}
	})
}

func TestRunBotModeWiring(t *testing.T) {
	origNewTG := newTelegramClient
	origNewExt := newExtractor
	origNewDL := newDownloader
	t.Cleanup(func() {
		newTelegramClient = origNewTG
		newExtractor = origNewExt
		newDownloader = origNewDL
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var gotTGOpts telegram.ClientOptions
	var gotExtOpts extractor.Options
	var gotDLOpts downloader.Options

	newTelegramClient = func(opts telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
		gotTGOpts = opts
		return &stubTelegramAPI{cancelOnPoll: cancel}, func() {}, nil
	}
	newExtractor = func(opts extractor.Options) (bot.MediaExtractor, error) {
		gotExtOpts = opts
		return &stubExtractor{}, nil
	}
	newDownloader = func(opts downloader.Options) (bot.MediaDownloader, error) {
		gotDLOpts = opts
		return &stubDownloader{}, nil
	}

	cfg := config.Config{
		TelegramBotToken:   config.SecretToken("123:bot-token"),
		DownloadTimeout:    45 * time.Second,
		MaxURLsPerMessage:  5,
		MaxConcurrentJobs:  4,
		LogLevel:           config.LogLevelOff,
		ExtractorProviders: []string{"vxtwitter", "fxtwitter"},
	}

	var stderr bytes.Buffer
	logger := newLogger(cfg.LogLevel, &stderr)
	code := runBotMode(ctx, cfg, logger, &stderr)
	if code != 0 {
		t.Fatalf("runBotMode exit code = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr with LOG_LEVEL=OFF = %q, want empty", stderr.String())
	}
	if gotTGOpts.Token != "123:bot-token" || gotTGOpts.DownloadTimeout != 45*time.Second {
		t.Errorf("Telegram ClientOptions = %+v", gotTGOpts)
	}
	if gotExtOpts.Timeout != 20*time.Second || !reflect.DeepEqual(gotExtOpts.Providers, []string{"vxtwitter", "fxtwitter"}) {
		t.Errorf("Extractor Options = %+v, want Timeout=20s Providers=[vxtwitter fxtwitter]", gotExtOpts)
	}
	if gotDLOpts.Timeout != 45*time.Second ||
		gotDLOpts.MaxFileSizeBytes != downloader.DefaultMaxFileSizeBytes ||
		gotDLOpts.TelegramPhotoLimitBytes != downloader.DefaultTelegramPhotoLimitBytes {
		t.Errorf("Downloader Options = %+v, want MaxFileSizeBytes=%d TelegramPhotoLimitBytes=%d",
			gotDLOpts, downloader.DefaultMaxFileSizeBytes, downloader.DefaultTelegramPhotoLimitBytes)
	}
	if downloader.DefaultMaxFileSizeBytes != 50*1024*1024 {
		t.Errorf("DefaultMaxFileSizeBytes = %d, want %d", downloader.DefaultMaxFileSizeBytes, 50*1024*1024)
	}
}

func TestNewLogger(t *testing.T) {
	for _, silentLevel := range []config.LogLevel{config.LogLevelOff, ""} {
		t.Run("silent_"+string(silentLevel), func(t *testing.T) {
			var buf bytes.Buffer
			logger := newLogger(silentLevel, &buf)
			if logger.Enabled(context.Background(), slog.LevelError) {
				t.Errorf("newLogger(%q) enabled for LevelError, want disabled", silentLevel)
			}
			logger.Debug("debug record")
			logger.Info("info record")
			logger.Warn("warn record")
			logger.Error("error record")
			if buf.Len() != 0 {
				t.Errorf("newLogger(%q) wrote %q, want empty buffer", silentLevel, buf.String())
			}
		})
	}

	t.Run("INFO writes info and suppresses debug", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger(config.LogLevelInfo, &buf)
		logger.Debug("hidden debug")
		logger.Info("visible info", "key", "val")
		logger.Error("visible error")
		out := buf.String()
		if strings.Contains(out, "hidden debug") {
			t.Errorf("INFO logger wrote debug record: %s", out)
		}
		if !strings.Contains(out, "visible info") || !strings.Contains(out, "key=val") || !strings.Contains(out, "visible error") {
			t.Errorf("INFO logger missing expected records: %s", out)
		}
	})

	t.Run("DEBUG writes debug records", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger(config.LogLevelDebug, &buf)
		logger.Debug("debug detail")
		if !strings.Contains(buf.String(), "debug detail") {
			t.Errorf("DEBUG logger missing debug record: %s", buf.String())
		}
	})

	t.Run("WARN suppresses info and writes warn", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger(config.LogLevelWarn, &buf)
		logger.Info("hidden info")
		logger.Warn("visible warn")
		out := buf.String()
		if strings.Contains(out, "hidden info") || !strings.Contains(out, "visible warn") {
			t.Errorf("WARN logger output = %s", out)
		}
	})

	t.Run("ERROR suppresses warn and writes error", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger(config.LogLevelError, &buf)
		logger.Warn("hidden warn")
		logger.Error("visible error")
		out := buf.String()
		if strings.Contains(out, "hidden warn") || !strings.Contains(out, "visible error") {
			t.Errorf("ERROR logger output = %s", out)
		}
	})
}

func TestRunBotModeInitErrorsAndShortTimeout(t *testing.T) {
	if got := extractorTimeout(config.Config{DownloadTimeout: 10 * time.Second}); got != 10*time.Second {
		t.Fatalf("extractorTimeout(10s) = %v, want 10s", got)
	}
	if got := extractorTimeout(config.Config{DownloadTimeout: 0}); got != 20*time.Second {
		t.Fatalf("extractorTimeout(0) = %v, want 20s", got)
	}

	origNewTG := newTelegramClient
	origNewExt := newExtractor
	origNewDL := newDownloader
	t.Cleanup(func() {
		newTelegramClient = origNewTG
		newExtractor = origNewExt
		newDownloader = origNewDL
	})

	cfg := config.Config{
		TelegramBotToken: config.SecretToken("123:bot-token"),
		DownloadTimeout:  10 * time.Second,
		LogLevel:         config.LogLevelError,
	}

	t.Run("telegram init failure", func(t *testing.T) {
		newTelegramClient = func(telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
			return nil, nil, errors.New("tg init boom")
		}
		var stderr bytes.Buffer
		if code := runBotMode(context.Background(), cfg, newLogger(cfg.LogLevel, &stderr), &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "初始化 Telegram 客户端失败") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})

	t.Run("extractor init failure", func(t *testing.T) {
		newTelegramClient = func(telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
			return &stubTelegramAPI{}, func() {}, nil
		}
		newExtractor = func(extractor.Options) (bot.MediaExtractor, error) {
			return nil, errors.New("ext init boom")
		}
		var stderr bytes.Buffer
		if code := runBotMode(context.Background(), cfg, newLogger(cfg.LogLevel, &stderr), &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "初始化解析器失败") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})

	t.Run("downloader init failure", func(t *testing.T) {
		newTelegramClient = func(telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
			return &stubTelegramAPI{}, func() {}, nil
		}
		newExtractor = func(extractor.Options) (bot.MediaExtractor, error) {
			return &stubExtractor{}, nil
		}
		newDownloader = func(downloader.Options) (bot.MediaDownloader, error) {
			return nil, errors.New("dl init boom")
		}
		var stderr bytes.Buffer
		if code := runBotMode(context.Background(), cfg, newLogger(cfg.LogLevel, &stderr), &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "初始化下载器失败") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})

	t.Run("bot run error logs and exits 1", func(t *testing.T) {
		newTelegramClient = func(telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
			return &stubTelegramAPI{getMeErr: errors.New("unauthorized")}, func() {}, nil
		}
		newExtractor = func(extractor.Options) (bot.MediaExtractor, error) {
			return &stubExtractor{}, nil
		}
		newDownloader = func(downloader.Options) (bot.MediaDownloader, error) {
			return &stubDownloader{}, nil
		}
		var stderr bytes.Buffer
		if code := runBotMode(context.Background(), cfg, newLogger(cfg.LogLevel, &stderr), &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "bot exited with error") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
}
