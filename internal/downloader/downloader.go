package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"x-images-download/internal/models"
	"x-images-download/internal/netguard"
)

const (
	DefaultMaxFileSizeBytes        int64 = 50 * 1024 * 1024
	DefaultTelegramPhotoLimitBytes int64 = 9_500_000

	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/131.0.0.0 Safari/537.36"
	defaultTimeout              = 60 * time.Second
	defaultTranscodePassTimeout = 45 * time.Second
	defaultItemConcurrency      = 4
	streamChunkSize             = 64 * 1024
	maxDownloadRedirects        = 3
	maxThumbnailBytes           = 200 * 1024
)

var (
	copyBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, streamChunkSize)
			return &buf
		},
	}

	allowedExactHosts = map[string]struct{}{
		"pbs.twimg.com":   {},
		"video.twimg.com": {},
	}

	allowedHostSuffixes = []string{
		".twimg.com",
		".fxtwitter.com",
		".vxtwitter.com",
	}

	contentTypeExt = map[string]string{
		"image/jpeg":      "jpg",
		"image/jpg":       "jpg",
		"image/png":       "png",
		"image/webp":      "webp",
		"image/gif":       "gif",
		"video/mp4":       "mp4",
		"video/webm":      "webm",
		"video/quicktime": "mov",
	}

	validExts = map[string]struct{}{
		"jpg":  {},
		"jpeg": {},
		"png":  {},
		"webp": {},
		"gif":  {},
		"mp4":  {},
		"webm": {},
		"mov":  {},
	}

	unsafeIDCharsRe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

	errGIFOversized = errors.New("transcoded gif exceeded size limit")

	gifTranscodeFilters = []string{
		"fps=15,scale='min(720,iw)':-1:flags=lanczos,split[s0][s1];[s0]palettegen=stats_mode=diff[p];[s1][p]paletteuse=dither=bayer:bayer_scale=5:diff_mode=rectangle",
		"fps=12,scale='min(480,iw)':-1:flags=lanczos,split[s0][s1];[s0]palettegen=max_colors=128:stats_mode=diff[p];[s1][p]paletteuse=dither=bayer:bayer_scale=3:diff_mode=rectangle",
		"fps=8,scale='min(320,iw)':-1:flags=lanczos,split[s0][s1];[s0]palettegen=max_colors=64:stats_mode=diff[p];[s1][p]paletteuse=dither=none",
	}
)

type Options struct {
	Timeout                 time.Duration
	TranscodePassTimeout    time.Duration
	MaxFileSizeBytes        int64
	TelegramPhotoLimitBytes int64
	ItemConcurrency         int
	HTTPClient              *http.Client
	TranscodeGIF            func(ctx context.Context, mp4Path, gifPath string, maxBytes int64) error
}

type Downloader struct {
	maxFileSizeBytes        int64
	telegramPhotoLimitBytes int64
	itemConcurrency         int
	transcodePassTimeout    time.Duration
	client                  *http.Client
	ownsClient              bool
	transcodeGIF            func(ctx context.Context, mp4Path, gifPath string, maxBytes int64) error
}

type oversizedError struct {
	estimatedSize int64
	err           error
}

func (e *oversizedError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return "media exceeded configured size limit"
}

func (e *oversizedError) Unwrap() error {
	return e.err
}

type candidateFailedError struct {
	msg string
	err error
}

func (e *candidateFailedError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.err)
	}
	return e.msg
}

func (e *candidateFailedError) Unwrap() error { return e.err }

func New(opts Options) (*Downloader, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	transcodePassTimeout := opts.TranscodePassTimeout
	if transcodePassTimeout <= 0 {
		transcodePassTimeout = defaultTranscodePassTimeout
	}
	maxFileSize := opts.MaxFileSizeBytes
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxFileSizeBytes
	}
	telegramPhotoLimit := opts.TelegramPhotoLimitBytes
	if telegramPhotoLimit <= 0 {
		telegramPhotoLimit = DefaultTelegramPhotoLimitBytes
	}
	concurrency := opts.ItemConcurrency
	if concurrency <= 0 {
		concurrency = defaultItemConcurrency
	}

	var (
		client     *http.Client
		ownsClient bool
	)

	if opts.HTTPClient != nil {
		clientCopy := *opts.HTTPClient
		clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &clientCopy
	} else {
		transport := netguard.NewSafeTransport(netguard.TransportOptions{
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		})
		client = &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		ownsClient = true
	}

	transcodeGIF := opts.TranscodeGIF
	if transcodeGIF == nil {
		passTimeout := transcodePassTimeout
		transcodeGIF = func(ctx context.Context, mp4Path, gifPath string, maxBytes int64) error {
			return transcodeMP4ToGIF(ctx, mp4Path, gifPath, maxBytes, passTimeout)
		}
	}

	return &Downloader{
		maxFileSizeBytes:        maxFileSize,
		telegramPhotoLimitBytes: telegramPhotoLimit,
		itemConcurrency:         concurrency,
		transcodePassTimeout:    transcodePassTimeout,
		client:                  client,
		ownsClient:              ownsClient,
		transcodeGIF:            transcodeGIF,
	}, nil
}

func (d *Downloader) Close() {
	if d == nil {
		return
	}
	if d.ownsClient && d.client != nil {
		d.client.CloseIdleConnections()
	}
}

func WithTempDownloadDir(prefix string, fn func(dir string) error) error {
	if prefix == "" {
		prefix = "x_images_download_"
	}
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return fmt.Errorf("create temp download directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if fn == nil {
		return nil
	}
	return fn(dir)
}

type outcomeKind uint8

const (
	outcomeNone outcomeKind = iota
	outcomeDownloaded
	outcomeOversized
	outcomeFailed
)

type itemOutcome struct {
	kind       outcomeKind
	downloaded models.DownloadedMedia
	oversized  models.OversizedMedia
	err        error
}

func newDownloadedOutcome(dl models.DownloadedMedia) itemOutcome {
	return itemOutcome{kind: outcomeDownloaded, downloaded: dl}
}

func newOversizedOutcome(ov models.OversizedMedia) itemOutcome {
	return itemOutcome{kind: outcomeOversized, oversized: ov}
}

func newFailedOutcome(err error) itemOutcome {
	return itemOutcome{kind: outcomeFailed, err: err}
}

func (d *Downloader) DownloadTweetMedia(
	ctx context.Context,
	tweet *models.ExtractedTweet,
	destDir string,
) (*models.DownloadBatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tweet == nil {
		return nil, &models.DownloadError{Message: "tweet is nil"}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, &models.DownloadError{
			Message: fmt.Sprintf("failed to create destination directory %s", destDir),
			Err:     err,
		}
	}

	if len(tweet.Media) == 0 {
		return &models.DownloadBatchResult{}, nil
	}

	itemCandidates := make([][]string, len(tweet.Media))
	for i, item := range tweet.Media {
		candidates := dedupeURLs(item.URL, item.FallbackURLs)
		if len(candidates) == 0 {
			return nil, &models.DownloadError{
				Message: fmt.Sprintf("media item #%d for tweet %s has no URL", i+1, tweet.TweetID),
			}
		}
		for _, candidateURL := range candidates {
			if err := validateMediaURL(candidateURL); err != nil {
				return nil, err
			}
		}
		itemCandidates[i] = candidates
	}

	safeID := sanitizeID(tweet.TweetID)
	outcomes := make([]itemOutcome, len(tweet.Media))

	if len(tweet.Media) == 1 {
		outcomes[0] = d.downloadSingleItem(
			ctx,
			tweet.TweetID,
			safeID,
			1,
			tweet.Media[0],
			itemCandidates[0],
			destDir,
		)
		if outcomes[0].kind == outcomeFailed {
			return nil, outcomes[0].err
		}
	} else {
		batchCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		concurrency := d.itemConcurrency
		if concurrency > len(tweet.Media) {
			concurrency = len(tweet.Media)
		}
		sem := make(chan struct{}, concurrency)

		var (
			wg           sync.WaitGroup
			firstErrOnce sync.Once
			firstErr     error
		)

		for i, item := range tweet.Media {
			idx := i
			mediaItem := item
			candidates := itemCandidates[i]
			wg.Add(1)
			go func() {
				defer wg.Done()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-batchCtx.Done():
					return
				}

				if batchCtx.Err() != nil {
					return
				}

				res := d.downloadSingleItem(
					batchCtx,
					tweet.TweetID,
					safeID,
					idx+1,
					mediaItem,
					candidates,
					destDir,
				)
				outcomes[idx] = res
				if res.kind == outcomeFailed {
					firstErrOnce.Do(func() {
						firstErr = res.err
					})
					cancel()
				}
			}()
		}

		wg.Wait()

		if firstErr != nil {
			cleanupOutcomes(outcomes)
			return nil, firstErr
		}
		if ctx.Err() != nil {
			cleanupOutcomes(outcomes)
			return nil, &models.DownloadError{
				Message: fmt.Sprintf("download cancelled for tweet %s", tweet.TweetID),
				Err:     ctx.Err(),
			}
		}
	}

	result := &models.DownloadBatchResult{}
	for _, out := range outcomes {
		switch out.kind {
		case outcomeDownloaded:
			result.Downloaded = append(result.Downloaded, out.downloaded)
		case outcomeOversized:
			result.Oversized = append(result.Oversized, out.oversized)
		case outcomeNone, outcomeFailed:
		}
	}

	if err := verifyBatchPostconditions(destDir, result, d.maxFileSizeBytes, d.telegramPhotoLimitBytes); err != nil {
		cleanupOutcomes(outcomes)
		return nil, err
	}

	return result, nil
}

func verifyBatchPostconditions(
	destDir string,
	batch *models.DownloadBatchResult,
	maxFileSizeBytes int64,
	photoLimitBytes int64,
) error {
	absDestDir, err := filepath.Abs(destDir)
	if err != nil {
		return &models.DownloadError{
			Message: fmt.Sprintf("postcondition failed resolving dest dir %s", destDir),
			Err:     err,
		}
	}

	for _, dl := range batch.Downloaded {
		absFile, err := filepath.Abs(dl.FilePath)
		if err != nil || filepath.Dir(absFile) != absDestDir {
			return &models.DownloadError{
				Message: fmt.Sprintf("postcondition failed: downloaded file outside destination directory: %s", dl.FilePath),
				Err:     err,
			}
		}
		info, err := os.Stat(absFile)
		if err != nil || !info.Mode().IsRegular() {
			return &models.DownloadError{
				Message: fmt.Sprintf("postcondition failed: downloaded file missing or not regular: %s", dl.FilePath),
				Err:     err,
			}
		}
		limit := maxFileSizeBytes
		if dl.Item.MediaType == models.MediaTypePhoto {
			limit = min(photoLimitBytes, maxFileSizeBytes)
		}
		if info.Size() <= 0 || info.Size() > limit {
			return &models.DownloadError{
				Message: fmt.Sprintf("postcondition failed: file %s size %d outside (0, %d]", filepath.Base(absFile), info.Size(), limit),
			}
		}
		if dl.Item.MediaType == models.MediaTypeGIF && !isRealGIFFile(absFile) {
			return &models.DownloadError{
				Message: fmt.Sprintf("postcondition failed: GIF file %s does not have a valid GIF header", filepath.Base(absFile)),
			}
		}
	}
	return nil
}

func cleanupOutcomes(outcomes []itemOutcome) {
	for _, out := range outcomes {
		if out.kind != outcomeDownloaded {
			continue
		}
		if out.downloaded.FilePath != "" {
			_ = os.Remove(out.downloaded.FilePath)
		}
		if out.downloaded.ThumbnailPath != "" {
			_ = os.Remove(out.downloaded.ThumbnailPath)
		}
	}
}

func (d *Downloader) downloadSingleItem(
	ctx context.Context,
	tweetID string,
	safeID string,
	oneBasedIdx int,
	item models.MediaItem,
	candidates []string,
	destDir string,
) itemOutcome {
	sizeLimit := d.maxFileSizeBytes
	if item.MediaType == models.MediaTypePhoto {
		sizeLimit = min(d.telegramPhotoLimitBytes, d.maxFileSizeBytes)
	}

	stem := fmt.Sprintf("%s_%02d", safeID, oneBasedIdx)
	bestPrimaryURL := strings.TrimSpace(item.URL)
	if bestPrimaryURL == "" {
		bestPrimaryURL = candidates[0]
	}

	var (
		sawOversized      bool
		bestEstimatedSize int64
		lastErr           error
	)

	for candidateIdx, candidateURL := range candidates {
		if ctx.Err() != nil {
			return newFailedOutcome(&models.DownloadError{
				Message: fmt.Sprintf("download cancelled for media #%d of tweet %s", oneBasedIdx, tweetID),
				Err:     ctx.Err(),
			})
		}

		filePath, err := d.streamToFile(ctx, candidateURL, destDir, stem, item.MediaType, sizeLimit)
		if err == nil && item.MediaType == models.MediaTypeGIF {
			filePath, err = d.ensureGIFFile(ctx, filePath, destDir, stem, sizeLimit)
		}
		if err == nil {
			thumbPath := d.downloadThumbnail(ctx, item.ThumbnailURL, destDir, stem+"_thumb")
			return newDownloadedOutcome(models.DownloadedMedia{
				Item:          item,
				FilePath:      filePath,
				ThumbnailPath: thumbPath,
			})
		}

		var dlErr *models.DownloadError
		if errors.As(err, &dlErr) {
			return newFailedOutcome(dlErr)
		}

		var overErr *oversizedError
		if errors.As(err, &overErr) {
			sawOversized = true
			if candidateIdx == 0 && overErr.estimatedSize > 0 {
				bestEstimatedSize = overErr.estimatedSize
			} else if bestEstimatedSize == 0 && overErr.estimatedSize > 0 {
				bestEstimatedSize = overErr.estimatedSize
			}
			continue
		}

		if ctx.Err() != nil {
			return newFailedOutcome(&models.DownloadError{
				Message: fmt.Sprintf("download cancelled for media #%d of tweet %s", oneBasedIdx, tweetID),
				Err:     ctx.Err(),
			})
		}

		lastErr = err
	}

	if sawOversized {
		return newOversizedOutcome(models.OversizedMedia{
			Item:          item,
			BestURL:       bestPrimaryURL,
			EstimatedSize: bestEstimatedSize,
		})
	}

	return newFailedOutcome(&models.DownloadError{
		Message: fmt.Sprintf("failed to download media #%d for tweet %s", oneBasedIdx, tweetID),
		Err:     lastErr,
	})
}

func (d *Downloader) streamToFile(
	ctx context.Context,
	startURL string,
	destDir string,
	fileStem string,
	mediaType models.MediaType,
	maxBytes int64,
) (string, error) {
	currentURL := startURL

	for hop := 0; hop <= maxDownloadRedirects; hop++ {
		if err := validateMediaURL(currentURL); err != nil {
			return "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return "", &candidateFailedError{msg: fmt.Sprintf("invalid request URL %s", currentURL), err: err}
		}
		req.Header.Set("User-Agent", defaultUserAgent)
		req.Header.Set("Accept", "*/*")

		resp, err := d.client.Do(req)
		if err != nil {
			return "", &candidateFailedError{msg: fmt.Sprintf("HTTP error for %s", currentURL), err: err}
		}

		if isRedirectStatus(resp.StatusCode) {
			location := strings.TrimSpace(resp.Header.Get("Location"))
			_ = resp.Body.Close()
			if location == "" {
				return "", &candidateFailedError{
					msg: fmt.Sprintf("redirect without Location header from %s", currentURL),
				}
			}
			baseParsed, parseErr := url.Parse(currentURL)
			if parseErr != nil {
				return "", &models.DownloadError{
					Message: fmt.Sprintf("invalid base URL during redirect: %s", currentURL),
					Err:     parseErr,
				}
			}
			nextParsed, parseErr := baseParsed.Parse(location)
			if parseErr != nil {
				return "", &models.DownloadError{
					Message: fmt.Sprintf("invalid redirect Location %q from %s", location, currentURL),
					Err:     parseErr,
				}
			}
			currentURL = nextParsed.String()
			if err := validateMediaURL(currentURL); err != nil {
				return "", err
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return "", &candidateFailedError{
				msg: fmt.Sprintf("HTTP %d for %s", resp.StatusCode, currentURL),
			}
		}

		contentLength, hasContentLength := parseContentLength(resp)
		if hasContentLength && contentLength > maxBytes {
			_ = resp.Body.Close()
			return "", &oversizedError{estimatedSize: contentLength}
		}

		ext := guessExtension(currentURL, resp.Header.Get("Content-Type"), mediaType)
		targetPath, pathErr := safeDestPath(destDir, fmt.Sprintf("%s.%s", fileStem, ext))
		if pathErr != nil {
			_ = resp.Body.Close()
			return "", pathErr
		}

		streamErr := writeStreamLimited(targetPath, resp.Body, maxBytes, contentLength)
		_ = resp.Body.Close()
		if streamErr != nil {
			return "", streamErr
		}
		return targetPath, nil
	}

	return "", &candidateFailedError{
		msg: fmt.Sprintf("too many redirects while downloading %s", startURL),
	}
}

func writeStreamLimited(targetPath string, body io.Reader, maxBytes int64, contentLength int64) error {
	f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return &candidateFailedError{msg: fmt.Sprintf("failed to open %s", targetPath), err: err}
	}

	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)

	limited := io.LimitReader(body, maxBytes+1)
	written, copyErr := io.CopyBuffer(f, limited, *bufPtr)
	closeErr := f.Close()

	if copyErr != nil {
		_ = os.Remove(targetPath)
		return &candidateFailedError{msg: "failed while streaming media body", err: copyErr}
	}
	if written > maxBytes {
		_ = os.Remove(targetPath)
		est := contentLength
		if est <= maxBytes {
			est = 0
		}
		return &oversizedError{estimatedSize: est}
	}
	if closeErr != nil {
		_ = os.Remove(targetPath)
		return &candidateFailedError{msg: fmt.Sprintf("failed to close %s", targetPath), err: closeErr}
	}
	if written == 0 {
		_ = os.Remove(targetPath)
		return &candidateFailedError{msg: "empty response body"}
	}
	return nil
}

func (d *Downloader) downloadThumbnail(ctx context.Context, thumbnailURL, destDir, fileStem string) string {
	cleaned := strings.TrimSpace(thumbnailURL)
	if cleaned == "" || !isAllowedMediaURL(cleaned) {
		return ""
	}
	thumbPath, err := d.streamToFile(ctx, cleaned, destDir, fileStem, models.MediaTypePhoto, maxThumbnailBytes)
	if err != nil {
		return ""
	}
	return thumbPath
}

func (d *Downloader) ensureGIFFile(
	ctx context.Context,
	filePath string,
	destDir string,
	stem string,
	sizeLimit int64,
) (string, error) {
	if isRealGIFFile(filePath) {
		return filePath, nil
	}

	gifPath, err := safeDestPath(destDir, stem+".gif")
	if err != nil {
		_ = os.Remove(filePath)
		return "", err
	}

	srcPath := filePath
	if strings.EqualFold(filepath.Clean(srcPath), filepath.Clean(gifPath)) {
		tempSrcPath, tempErr := safeDestPath(destDir, stem+"_src.mp4")
		if tempErr != nil {
			_ = os.Remove(filePath)
			return "", tempErr
		}
		if renameErr := os.Rename(filePath, tempSrcPath); renameErr != nil {
			_ = os.Remove(filePath)
			return "", &candidateFailedError{msg: "failed to stage gif transcode source", err: renameErr}
		}
		srcPath = tempSrcPath
	}
	defer func() {
		_ = os.Remove(srcPath)
	}()

	transcode := d.transcodeGIF
	if transcode == nil {
		passTimeout := d.transcodePassTimeout
		transcode = func(ctx context.Context, mp4Path, outGIFPath string, maxBytes int64) error {
			return transcodeMP4ToGIF(ctx, mp4Path, outGIFPath, maxBytes, passTimeout)
		}
	}

	if err := transcode(ctx, srcPath, gifPath, sizeLimit); err != nil {
		_ = os.Remove(gifPath)
		var overErr *oversizedError
		if errors.As(err, &overErr) {
			return "", overErr
		}
		if errors.Is(err, errGIFOversized) {
			return "", &oversizedError{err: err}
		}
		var dlErr *models.DownloadError
		if errors.As(err, &dlErr) {
			return "", dlErr
		}
		return "", &candidateFailedError{msg: "failed to transcode GIF", err: err}
	}

	info, err := os.Stat(gifPath)
	if err != nil {
		_ = os.Remove(gifPath)
		return "", &candidateFailedError{msg: "failed to stat transcoded GIF", err: err}
	}
	if info.Size() <= 0 {
		_ = os.Remove(gifPath)
		return "", &candidateFailedError{msg: "transcoded GIF is empty"}
	}
	if info.Size() > sizeLimit {
		_ = os.Remove(gifPath)
		return "", &oversizedError{estimatedSize: info.Size(), err: errGIFOversized}
	}

	return gifPath, nil
}

func isRealGIFFile(filePath string) bool {
	if !strings.EqualFold(filepath.Ext(filePath), ".gif") {
		return false
	}
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	var header [6]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil || n < len(header) {
		return false
	}
	return string(header[:]) == "GIF87a" || string(header[:]) == "GIF89a"
}

func transcodeMP4ToGIF(ctx context.Context, mp4Path, gifPath string, maxBytes int64, passTimeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("ffmpeg binary not found in PATH: %w", err)
	}

	var lastSize int64
	for i, filter := range gifTranscodeFilters {
		if err := ctx.Err(); err != nil {
			_ = os.Remove(gifPath)
			return err
		}

		passCtx := ctx
		var cancel context.CancelFunc
		if passTimeout > 0 {
			passCtx, cancel = context.WithTimeout(ctx, passTimeout)
		}

		cmd := exec.CommandContext(
			passCtx,
			ffmpegBin,
			"-y",
			"-hide_banner",
			"-loglevel", "error",
			"-i", mp4Path,
			"-an",
			"-vf", filter,
			"-loop", "0",
			"-f", "gif",
			gifPath,
		)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		cmd.WaitDelay = 250 * time.Millisecond
		runErr := cmd.Run()
		passErr := passCtx.Err()
		if cancel != nil {
			cancel()
		}

		if runErr != nil {
			_ = os.Remove(gifPath)
			if errors.Is(passErr, context.DeadlineExceeded) && ctx.Err() == nil {
				return fmt.Errorf("ffmpeg gif transcode pass %d timed out: %w", i+1, context.DeadlineExceeded)
			}
			detail := strings.TrimSpace(stderr.String())
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if detail != "" {
				return fmt.Errorf("ffmpeg gif transcode pass %d failed: %s: %w", i+1, detail, runErr)
			}
			return fmt.Errorf("ffmpeg gif transcode pass %d failed: %w", i+1, runErr)
		}

		info, statErr := os.Stat(gifPath)
		if statErr != nil {
			_ = os.Remove(gifPath)
			return fmt.Errorf("stat transcoded gif after pass %d: %w", i+1, statErr)
		}
		size := info.Size()
		if size <= 0 {
			_ = os.Remove(gifPath)
			return fmt.Errorf("ffmpeg produced empty gif on pass %d", i+1)
		}
		if maxBytes <= 0 || size <= maxBytes {
			return nil
		}
		lastSize = size
	}

	_ = os.Remove(gifPath)
	return &oversizedError{estimatedSize: lastSize, err: errGIFOversized}
}

func isAllowedMediaURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	if parsed.User != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(parsed.Hostname())), ".")
	if host == "" {
		return false
	}
	if _, ok := allowedExactHosts[host]; ok {
		return true
	}
	for _, suffix := range allowedHostSuffixes {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

func validateMediaURL(rawURL string) error {
	if !isAllowedMediaURL(rawURL) {
		return &models.DownloadError{
			Message: fmt.Sprintf("blocked download from disallowed or non-HTTPS URL: %s", rawURL),
		}
	}
	return nil
}

func sanitizeID(rawID string) string {
	cleaned := strings.Trim(unsafeIDCharsRe.ReplaceAllString(strings.TrimSpace(rawID), "_"), "_")
	if cleaned == "" {
		return "media"
	}
	if len(cleaned) > 64 {
		return cleaned[:64]
	}
	return cleaned
}

func dedupeURLs(primary string, fallbacks []string) []string {
	result := make([]string, 0, 1+len(fallbacks))
	seen := make(map[string]struct{}, 1+len(fallbacks))
	add := func(u string) {
		cleaned := strings.TrimSpace(u)
		if cleaned == "" {
			return
		}
		if _, exists := seen[cleaned]; exists {
			return
		}
		seen[cleaned] = struct{}{}
		result = append(result, cleaned)
	}
	add(primary)
	for _, fb := range fallbacks {
		add(fb)
	}
	return result
}

func parseContentLength(resp *http.Response) (int64, bool) {
	if h := strings.TrimSpace(resp.Header.Get("Content-Length")); h != "" {
		if v, err := strconv.ParseInt(h, 10, 64); err == nil && v >= 0 {
			return v, true
		}
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, true
	}
	return 0, false
}

func guessExtension(rawURL, contentType string, mediaType models.MediaType) string {
	if contentType != "" {
		mime, _, _ := strings.Cut(contentType, ";")
		if ext, ok := contentTypeExt[strings.ToLower(strings.TrimSpace(mime))]; ok {
			return ext
		}
	}

	if parsed, err := url.Parse(rawURL); err == nil {
		if qFmt := strings.ToLower(strings.TrimSpace(parsed.Query().Get("format"))); qFmt != "" {
			if qFmt == "jpeg" {
				return "jpg"
			}
			if _, ok := validExts[qFmt]; ok {
				return qFmt
			}
		}
		pathNoSize, _, _ := strings.Cut(parsed.Path, ":")
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(pathNoSize), "."))
		if ext == "jpeg" {
			return "jpg"
		}
		if _, ok := validExts[ext]; ok {
			return ext
		}
	}

	if mediaType == models.MediaTypePhoto {
		return "jpg"
	}
	return "mp4"
}

func safeDestPath(destDir, filename string) (string, error) {
	if filename == "" || filename == "." || filename == ".." ||
		strings.ContainsAny(filename, `/\`) || filepath.Base(filename) != filename {
		return "", &models.DownloadError{
			Message: fmt.Sprintf("refusing to write outside destination directory: %s", filename),
		}
	}
	absDir, err := filepath.Abs(destDir)
	if err != nil {
		return "", &models.DownloadError{
			Message: fmt.Sprintf("failed to resolve destination directory %s", destDir),
			Err:     err,
		}
	}
	candidateAbs := filepath.Join(absDir, filename)
	if filepath.Dir(candidateAbs) != absDir {
		return "", &models.DownloadError{
			Message: fmt.Sprintf("refusing to write outside destination directory: %s", filename),
		}
	}
	return filepath.Join(destDir, filename), nil
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}
