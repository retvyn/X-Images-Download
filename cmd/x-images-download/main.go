package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"x-images-download/internal/bot"
	"x-images-download/internal/config"
	"x-images-download/internal/downloader"
	"x-images-download/internal/extractor"
	"x-images-download/internal/telegram"
)

const cliUsage = `X-Images-Download — X (Twitter) 媒体下载 Telegram 机器人

用法:
  x-images-download [选项]

选项:
  --env-file PATH     指定要加载的 .env 配置文件路径（可选）
  -h, --help          显示本帮助信息

示例:
  x-images-download
  x-images-download --env-file /path/to/.env
`

const missingTokenGuide = `错误：未配置 TELEGRAM_BOT_TOKEN，无法启动 X-Images-Download 机器人。

快速配置步骤：
1. 在 Telegram 中搜索 @BotFather 并发送 /newbot 创建机器人，获取 Bot Token。
2. 复制项目根目录的 .env.example 为 .env，并在其中填入：
   TELEGRAM_BOT_TOKEN=你的_Bot_Token
3. 重新运行 x-images-download 启动机器人。
`

var (
	newExtractor = func(opts extractor.Options) (bot.MediaExtractor, error) {
		return extractor.New(opts)
	}
	newDownloader = func(opts downloader.Options) (bot.MediaDownloader, error) {
		return downloader.New(opts)
	}
	newTelegramClient = func(opts telegram.ClientOptions) (bot.TelegramAPI, func(), error) {
		c, err := telegram.NewClient(opts)
		if err != nil {
			return nil, nil, err
		}
		return c, c.Close, nil
	}
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("x-images-download", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var envFile string
	fs.StringVar(&envFile, "env-file", "", "指定要加载的 .env 配置文件路径")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, cliUsage)
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "参数解析错误：%v\n\n%s", err, cliUsage)
		return 2
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "配置加载失败：%v\n", err)
		return 1
	}

	if cfg.TelegramBotToken.IsEmpty() {
		_, _ = io.WriteString(stderr, missingTokenGuide)
		return 1
	}

	logger := newLogger(cfg.LogLevel, stderr)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return runBotMode(ctx, cfg, logger, stderr)
}

func newLogger(level config.LogLevel, stderr io.Writer) *slog.Logger {
	slogLevel, enabled := level.SlogLevel()
	if !enabled {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slogLevel,
	}))
}

func extractorTimeout(cfg config.Config) time.Duration {
	t := cfg.DownloadTimeout
	if t <= 0 || t > 20*time.Second {
		return 20 * time.Second
	}
	return t
}

func runBotMode(ctx context.Context, cfg config.Config, logger *slog.Logger, stderr io.Writer) int {
	api, closeAPI, err := newTelegramClient(telegram.ClientOptions{
		Token:           cfg.TelegramBotToken.Value(),
		DownloadTimeout: cfg.DownloadTimeout,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "初始化 Telegram 客户端失败：%v\n", err)
		return 1
	}
	if closeAPI != nil {
		defer closeAPI()
	}

	ext, err := newExtractor(extractor.Options{
		Timeout:   extractorTimeout(cfg),
		Providers: cfg.ExtractorProviders,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "初始化解析器失败：%v\n", err)
		return 1
	}
	defer ext.Close()

	dl, err := newDownloader(downloader.Options{
		Timeout:                 cfg.DownloadTimeout,
		MaxFileSizeBytes:        downloader.DefaultMaxFileSizeBytes,
		TelegramPhotoLimitBytes: downloader.DefaultTelegramPhotoLimitBytes,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "初始化下载器失败：%v\n", err)
		return 1
	}
	defer dl.Close()

	b := bot.New(cfg, api, ext, dl, logger)
	if err := b.Run(ctx); err != nil {
		logger.Error("bot exited with error", "error", err)
		return 1
	}
	return 0
}
