package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"TELEGRAM_BOT_TOKEN",
		"ALLOWED_USER_IDS",
		"DOWNLOAD_TIMEOUT_SECONDS",
		"MAX_URLS_PER_MESSAGE",
		"MAX_CONCURRENT_JOBS",
		"LOG_LEVEL",
		"EXTRACTOR_PROVIDERS",
	}
	for _, k := range keys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("unset %s: %v", k, err)
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	if got := reflect.TypeOf(Config{}).NumField(); got != 7 {
		t.Fatalf("Config struct field count = %d, want 7", got)
	}

	clearConfigEnv(t)
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if !cfg.TelegramBotToken.IsEmpty() {
		t.Errorf("TelegramBotToken = %q, want empty", cfg.TelegramBotToken.Value())
	}
	if len(cfg.AllowedUserIDs) != 0 || !cfg.IsOpenAccess() || !cfg.AllowsUserID(999) {
		t.Errorf("AllowedUserIDs = %v, want open access", cfg.AllowedUserIDs)
	}
	if cfg.DownloadTimeout != 60*time.Second {
		t.Errorf("DownloadTimeout = %v, want 60s", cfg.DownloadTimeout)
	}
	if cfg.MaxURLsPerMessage != 5 {
		t.Errorf("MaxURLsPerMessage = %d, want 5", cfg.MaxURLsPerMessage)
	}
	if cfg.MaxConcurrentJobs != 8 {
		t.Errorf("MaxConcurrentJobs = %d, want 8", cfg.MaxConcurrentJobs)
	}
	if cfg.LogLevel != LogLevelOff {
		t.Errorf("LogLevel = %q, want OFF", cfg.LogLevel)
	}
	if !reflect.DeepEqual(cfg.ExtractorProviders, DefaultExtractorProviders) {
		t.Errorf("ExtractorProviders = %v, want %v", cfg.ExtractorProviders, DefaultExtractorProviders)
	}
}

func TestLoadDotEnvParsingAndOSEnvPrecedence(t *testing.T) {
	clearConfigEnv(t)
	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, "custom.env")

	envContent := "\xef\xbb\xbf" + `
# Leading comment
export TELEGRAM_BOT_TOKEN="123456:token#with#\"hash\"" # inline comment
ALLOWED_USER_IDS=111, 222, , 333
DOWNLOAD_TIMEOUT_SECONDS=120
MAX_URLS_PER_MESSAGE=3
MAX_CONCURRENT_JOBS=12
export	LOG_LEVEL='debug'
EXTRACTOR_PROVIDERS=syndication, fxtwitter, syndication
`
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TELEGRAM_BOT_TOKEN", "os-override-token")
	t.Setenv("MAX_CONCURRENT_JOBS", "4")

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.TelegramBotToken.Value() != "os-override-token" {
		t.Errorf("TelegramBotToken = %q, want OS override", cfg.TelegramBotToken.Value())
	}
	if cfg.MaxConcurrentJobs != 4 {
		t.Errorf("MaxConcurrentJobs = %d, want 4 from OS env", cfg.MaxConcurrentJobs)
	}
	if len(cfg.AllowedUserIDs) != 3 || cfg.IsOpenAccess() {
		t.Fatalf("AllowedUserIDs = %v, want 3 entries", cfg.AllowedUserIDs)
	}
	for _, wantID := range []int64{111, 222, 333} {
		if !cfg.AllowsUserID(wantID) {
			t.Errorf("AllowsUserID(%d) = false, want true", wantID)
		}
	}
	if cfg.AllowsUserID(999) {
		t.Errorf("AllowsUserID(999) = true, want false")
	}
	if cfg.DownloadTimeout != 120*time.Second {
		t.Errorf("DownloadTimeout = %v, want 120s", cfg.DownloadTimeout)
	}
	if cfg.MaxURLsPerMessage != 3 {
		t.Errorf("MaxURLsPerMessage = %d, want 3", cfg.MaxURLsPerMessage)
	}
	if cfg.LogLevel != LogLevelDebug {
		t.Errorf("LogLevel = %q, want DEBUG", cfg.LogLevel)
	}
	wantProviders := []string{"syndication", "fxtwitter"}
	if !reflect.DeepEqual(cfg.ExtractorProviders, wantProviders) {
		t.Errorf("ExtractorProviders = %v, want %v", cfg.ExtractorProviders, wantProviders)
	}

	if err := os.Unsetenv("TELEGRAM_BOT_TOKEN"); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load() second call error: %v", err)
	}
	if cfg2.TelegramBotToken.Value() != `123456:token#with#"hash"` {
		t.Errorf("TelegramBotToken = %q, want quoted value from .env", cfg2.TelegramBotToken.Value())
	}
}

func TestSecretTokenRedaction(t *testing.T) {
	const rawSecret = "999999:SUPER_SECRET_BOT_TOKEN"
	tok := SecretToken(rawSecret)
	if tok.IsEmpty() {
		t.Fatal("non-empty token reported IsEmpty")
	}
	if tok.Value() != rawSecret {
		t.Fatalf("Value() = %q, want %q", tok.Value(), rawSecret)
	}
	if got := fmt.Sprintf("%s %v %#v", tok, tok, tok); strings.Contains(got, rawSecret) {
		t.Fatalf("fmt leaked raw secret: %q", got)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("loaded config", "token", tok, "cfg", Config{TelegramBotToken: tok})
	if strings.Contains(buf.String(), rawSecret) {
		t.Fatalf("slog leaked raw secret: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatalf("slog output missing [REDACTED]: %q", buf.String())
	}

	empty := SecretToken("   ")
	if !empty.IsEmpty() || empty.String() != "" || empty.GoString() != `""` || empty.LogValue().String() != "" {
		t.Errorf("unexpected empty SecretToken formatting: %q %q %q", empty.String(), empty.GoString(), empty.LogValue().String())
	}
}

func TestLoadLogLevelNormalizationAndSlogLevel(t *testing.T) {
	cases := []struct {
		raw         string
		want        LogLevel
		wantSlog    slog.Level
		wantEnabled bool
	}{
		{"OFF", LogLevelOff, 0, false},
		{"off", LogLevelOff, 0, false},
		{" NONE ", LogLevelOff, 0, false},
		{"disabled", LogLevelOff, 0, false},
		{"DISABLED", LogLevelOff, 0, false},
		{"DEBUG", LogLevelDebug, slog.LevelDebug, true},
		{"debug", LogLevelDebug, slog.LevelDebug, true},
		{"INFO", LogLevelInfo, slog.LevelInfo, true},
		{"info", LogLevelInfo, slog.LevelInfo, true},
		{"WARN", LogLevelWarn, slog.LevelWarn, true},
		{"warning", LogLevelWarn, slog.LevelWarn, true},
		{"WARNING", LogLevelWarn, slog.LevelWarn, true},
		{"ERROR", LogLevelError, slog.LevelError, true},
		{"error", LogLevelError, slog.LevelError, true},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("LOG_LEVEL", tc.raw)
			cfg, err := Load("")
			if err != nil {
				t.Fatalf("Load() with LOG_LEVEL=%q error: %v", tc.raw, err)
			}
			if cfg.LogLevel != tc.want {
				t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, tc.want)
			}
			gotLevel, gotEnabled := cfg.LogLevel.SlogLevel()
			if gotEnabled != tc.wantEnabled || (tc.wantEnabled && gotLevel != tc.wantSlog) {
				t.Errorf("SlogLevel() = (%v, %v), want (%v, %v)", gotLevel, gotEnabled, tc.wantSlog, tc.wantEnabled)
			}
		})
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name      string
		envKey    string
		envVal    string
		wantInErr string
	}{
		{"invalid user id", "ALLOWED_USER_IDS", "123,notanumber", "ALLOWED_USER_IDS"},
		{"negative timeout", "DOWNLOAD_TIMEOUT_SECONDS", "-5", "DOWNLOAD_TIMEOUT_SECONDS"},
		{"invalid max urls", "MAX_URLS_PER_MESSAGE", "abc", "MAX_URLS_PER_MESSAGE"},
		{"zero max concurrent jobs", "MAX_CONCURRENT_JOBS", "0", "MAX_CONCURRENT_JOBS"},
		{"invalid log level", "LOG_LEVEL", "VERBOSE", "OFF, DEBUG, INFO, WARN, or ERROR"},
		{"unknown provider", "EXTRACTOR_PROVIDERS", "fxtwitter,unknown", "EXTRACTOR_PROVIDERS"},
		{"empty provider list", "EXTRACTOR_PROVIDERS", " , , ", "EXTRACTOR_PROVIDERS"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv(tc.envKey, tc.envVal)
			_, err := Load("")
			if err == nil {
				t.Fatalf("Load() with %s=%q succeeded, want error", tc.envKey, tc.envVal)
			}
			if tc.wantInErr != "" && !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantInErr)
			}
		})
	}

	t.Run("missing explicit env file", func(t *testing.T) {
		clearConfigEnv(t)
		if _, err := Load(filepath.Join(t.TempDir(), "does-not-exist.env")); err == nil {
			t.Fatalf("Load() with missing explicit envFile succeeded, want error")
		}
	})
}
