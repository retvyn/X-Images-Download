package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultDownloadTimeoutSeconds = 60
	DefaultDownloadTimeout        = DefaultDownloadTimeoutSeconds * time.Second
	DefaultMaxURLsPerMessage      = 5
	DefaultMaxConcurrentJobs      = 8
	DefaultLogLevel               = LogLevelOff
)

// DefaultExtractorProviders defines the default provider failover order.
var DefaultExtractorProviders = []string{"fxtwitter", "vxtwitter", "syndication"}

var validExtractorProviders = map[string]struct{}{
	"fxtwitter":   {},
	"vxtwitter":   {},
	"syndication": {},
}

// SecretToken holds a sensitive credential that redacts itself in fmt and slog output.
type SecretToken string

func (s SecretToken) Value() string {
	return string(s)
}

func (s SecretToken) IsEmpty() bool {
	return strings.TrimSpace(string(s)) == ""
}

func (s SecretToken) String() string {
	if s.IsEmpty() {
		return ""
	}
	return "[REDACTED]"
}

func (s SecretToken) GoString() string {
	if s.IsEmpty() {
		return `""`
	}
	return `"[REDACTED]"`
}

func (s SecretToken) LogValue() slog.Value {
	if s.IsEmpty() {
		return slog.StringValue("")
	}
	return slog.StringValue("[REDACTED]")
}

// LogLevel is a validated application logging level.
type LogLevel string

const (
	LogLevelOff   LogLevel = "OFF"
	LogLevelDebug LogLevel = "DEBUG"
	LogLevelInfo  LogLevel = "INFO"
	LogLevelWarn  LogLevel = "WARN"
	LogLevelError LogLevel = "ERROR"
)

// ParseLogLevel normalizes and validates a raw log level string.
func ParseLogLevel(raw string) (LogLevel, error) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch upper {
	case "", "OFF", "NONE", "DISABLED":
		return LogLevelOff, nil
	case "DEBUG":
		return LogLevelDebug, nil
	case "INFO":
		return LogLevelInfo, nil
	case "WARN", "WARNING":
		return LogLevelWarn, nil
	case "ERROR":
		return LogLevelError, nil
	default:
		return "", fmt.Errorf("invalid LOG_LEVEL=%q: expected OFF, DEBUG, INFO, WARN, or ERROR", raw)
	}
}

// SlogLevel returns the slog.Level and whether logging is enabled.
func (l LogLevel) SlogLevel() (slog.Level, bool) {
	switch l {
	case LogLevelOff, "":
		return 0, false
	case LogLevelDebug:
		return slog.LevelDebug, true
	case LogLevelInfo:
		return slog.LevelInfo, true
	case LogLevelWarn:
		return slog.LevelWarn, true
	case LogLevelError:
		return slog.LevelError, true
	default:
		return slog.LevelInfo, true
	}
}

type Config struct {
	TelegramBotToken   SecretToken
	AllowedUserIDs     map[int64]struct{}
	DownloadTimeout    time.Duration
	MaxURLsPerMessage  int
	MaxConcurrentJobs  int
	LogLevel           LogLevel
	ExtractorProviders []string
}

// IsOpenAccess reports whether all Telegram users are permitted to use the bot.
func (c Config) IsOpenAccess() bool {
	return len(c.AllowedUserIDs) == 0
}

// AllowsUserID reports whether a Telegram user with userID is permitted.
func (c Config) AllowsUserID(userID int64) bool {
	if c.IsOpenAccess() {
		return true
	}
	_, ok := c.AllowedUserIDs[userID]
	return ok
}

func Load(envFile string) (Config, error) {
	fileEnv, err := loadEnvFile(envFile)
	if err != nil {
		return Config{}, err
	}

	lookup := func(key string) (string, bool) {
		if val, ok := os.LookupEnv(key); ok {
			return val, true
		}
		val, ok := fileEnv[key]
		return val, ok
	}

	getTrimmed := func(key string) string {
		val, _ := lookup(key)
		return strings.TrimSpace(val)
	}

	cfg := Config{
		TelegramBotToken:   SecretToken(getTrimmed("TELEGRAM_BOT_TOKEN")),
		AllowedUserIDs:     make(map[int64]struct{}),
		DownloadTimeout:    DefaultDownloadTimeout,
		MaxURLsPerMessage:  DefaultMaxURLsPerMessage,
		MaxConcurrentJobs:  DefaultMaxConcurrentJobs,
		LogLevel:           DefaultLogLevel,
		ExtractorProviders: append([]string(nil), DefaultExtractorProviders...),
	}

	if rawIDs := getTrimmed("ALLOWED_USER_IDS"); rawIDs != "" {
		ids, err := parseUserIDs(rawIDs)
		if err != nil {
			return Config{}, err
		}
		cfg.AllowedUserIDs = ids
	}

	if v, ok := lookup("DOWNLOAD_TIMEOUT_SECONDS"); ok && strings.TrimSpace(v) != "" {
		n, err := parsePositiveInt("DOWNLOAD_TIMEOUT_SECONDS", v)
		if err != nil {
			return Config{}, err
		}
		cfg.DownloadTimeout = time.Duration(n) * time.Second
	}

	if v, ok := lookup("MAX_URLS_PER_MESSAGE"); ok && strings.TrimSpace(v) != "" {
		n, err := parsePositiveInt("MAX_URLS_PER_MESSAGE", v)
		if err != nil {
			return Config{}, err
		}
		cfg.MaxURLsPerMessage = n
	}

	if v, ok := lookup("MAX_CONCURRENT_JOBS"); ok && strings.TrimSpace(v) != "" {
		n, err := parsePositiveInt("MAX_CONCURRENT_JOBS", v)
		if err != nil {
			return Config{}, err
		}
		cfg.MaxConcurrentJobs = n
	}

	if rawLevel := getTrimmed("LOG_LEVEL"); rawLevel != "" {
		level, err := ParseLogLevel(rawLevel)
		if err != nil {
			return Config{}, err
		}
		cfg.LogLevel = level
	}

	if v, ok := lookup("EXTRACTOR_PROVIDERS"); ok && strings.TrimSpace(v) != "" {
		providers, err := parseExtractorProviders(v)
		if err != nil {
			return Config{}, err
		}
		cfg.ExtractorProviders = providers
	}

	return cfg, nil
}

func parsePositiveInt(name, raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid %s=%q: must be an integer >= 1", name, raw)
	}
	return n, nil
}

func parseUserIDs(raw string) (map[int64]struct{}, error) {
	ids := make(map[int64]struct{})
	for _, token := range strings.Split(raw, ",") {
		cleaned := strings.TrimSpace(token)
		if cleaned == "" {
			continue
		}
		id, err := strconv.ParseInt(cleaned, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid user ID %q in ALLOWED_USER_IDS: %w", cleaned, err)
		}
		ids[id] = struct{}{}
	}
	return ids, nil
}

func parseExtractorProviders(raw string) ([]string, error) {
	var providers []string
	seen := make(map[string]struct{})
	for _, token := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(token))
		if name == "" {
			continue
		}
		if _, ok := validExtractorProviders[name]; !ok {
			return nil, fmt.Errorf("invalid provider %q in EXTRACTOR_PROVIDERS: expected fxtwitter, vxtwitter, or syndication", name)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		providers = append(providers, name)
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("invalid EXTRACTOR_PROVIDERS=%q: must specify at least one provider", raw)
	}
	return providers, nil
}

func loadEnvFile(envFile string) (map[string]string, error) {
	path := strings.TrimSpace(envFile)
	explicit := path != ""
	if !explicit {
		path = ".env"
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if !explicit && errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read env file %q: %w", path, err)
	}

	return parseDotEnv(string(data)), nil
}

func parseDotEnv(content string) map[string]string {
	result := make(map[string]string)
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")

	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if strings.HasPrefix(trimmed, "export") && len(trimmed) > len("export") {
			next := trimmed[len("export")]
			if next == ' ' || next == '\t' {
				trimmed = strings.TrimSpace(trimmed[len("export"):])
			}
		}

		eqIdx := strings.IndexByte(trimmed, '=')
		if eqIdx <= 0 {
			continue
		}

		key := strings.TrimSpace(trimmed[:eqIdx])
		if key == "" {
			continue
		}

		rawVal := strings.TrimLeft(trimmed[eqIdx+1:], " \t")
		val := parseDotEnvValue(rawVal)
		result[key] = val
	}

	return result
}

func parseDotEnvValue(raw string) string {
	if raw == "" {
		return ""
	}

	switch raw[0] {
	case '"':
		var sb strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			ch := raw[i]
			if escaped {
				switch ch {
				case 'n':
					sb.WriteByte('\n')
				case 'r':
					sb.WriteByte('\r')
				case 't':
					sb.WriteByte('\t')
				case '"':
					sb.WriteByte('"')
				case '\\':
					sb.WriteByte('\\')
				default:
					sb.WriteByte('\\')
					sb.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return sb.String()
			}
			sb.WriteByte(ch)
		}
		if escaped {
			sb.WriteByte('\\')
		}
		return sb.String()

	case '\'':
		if end := strings.IndexByte(raw[1:], '\''); end >= 0 {
			return raw[1 : 1+end]
		}
		return raw[1:]

	default:
		for i := 0; i < len(raw); i++ {
			if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
				raw = raw[:i]
				break
			}
		}
		return strings.TrimSpace(raw)
	}
}
