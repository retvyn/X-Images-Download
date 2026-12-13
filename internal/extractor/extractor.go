package extractor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"x-images-download/internal/models"
	"x-images-download/internal/netguard"
)

const (
	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/131.0.0.0 Safari/537.36"
	defaultTimeout      = 20 * time.Second
	defaultMaxTargets   = 5
	maxRedirectHops     = 5
	maxAPIResponseBytes = 4 << 20
	maxBase36FracDigits = 256
	base36Digits        = "0123456789abcdefghijklmnopqrstuvwxyz"
	trailingPunct       = ".,;:!?()[]{}<>'\"“”‘’。，！？；：、】）》」』"
)

var (
	defaultProviderOrder = []string{"fxtwitter", "vxtwitter", "syndication"}

	statusHosts = map[string]struct{}{
		"x.com":              {},
		"www.x.com":          {},
		"mobile.x.com":       {},
		"twitter.com":        {},
		"www.twitter.com":    {},
		"mobile.twitter.com": {},
		"fxtwitter.com":      {},
		"www.fxtwitter.com":  {},
		"vxtwitter.com":      {},
		"www.vxtwitter.com":  {},
		"fixupx.com":         {},
		"www.fixupx.com":     {},
		"fixvx.com":          {},
		"www.fixvx.com":      {},
		"twittpr.com":        {},
		"www.twittpr.com":    {},
		"girlcockx.com":      {},
		"www.girlcockx.com":  {},
	}

	shortlinkHosts = map[string]struct{}{
		"t.co": {},
	}

	directMediaHosts = map[string]struct{}{
		"pbs.twimg.com":   {},
		"video.twimg.com": {},
	}

	allowedRedirectHosts = buildAllowedRedirectHosts()

	urlTokenRe            = regexp.MustCompile(`(?i)https?://[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]+`)
	urlSchemeRe           = regexp.MustCompile(`(?i)https?://`)
	statusPathRe          = regexp.MustCompile(`(?i)^/(?:i/web|[^/]+)/status(?:es)?/(\d+)(?:/|$)`)
	tcoPathRe             = regexp.MustCompile(`^/[A-Za-z0-9_-]+/?$`)
	photoExtRe            = regexp.MustCompile(`(?i)\.(jpe?g|png|webp|gif)$`)
	videoDimsRe           = regexp.MustCompile(`/(\d{2,5})x(\d{2,5})/`)
	syndicationStripRe    = regexp.MustCompile(`(0+|\.)`)
	htmlMetaRefreshRe1    = regexp.MustCompile(`(?i)<meta[^>]+http-equiv=["']?refresh["']?[^>]+content=["'][^"']*url=([^"';>\s]+)`)
	htmlMetaRefreshRe2    = regexp.MustCompile(`(?i)<meta[^>]+content=["'][^"']*url=([^"';>\s]+)["'][^>]+http-equiv=["']?refresh["']?`)
	htmlLocationReplaceRe = regexp.MustCompile(`(?i)location\.replace\(\s*["'](https?:[^"']+)["']\s*\)`)
	htmlTitleURLRe        = regexp.MustCompile(`(?i)<title>\s*(https?://[^<\s]+)\s*</title>`)
)

func buildAllowedRedirectHosts() map[string]struct{} {
	allowed := make(map[string]struct{}, len(statusHosts)+len(shortlinkHosts)+len(directMediaHosts))
	for h := range statusHosts {
		allowed[h] = struct{}{}
	}
	for h := range shortlinkHosts {
		allowed[h] = struct{}{}
	}
	for h := range directMediaHosts {
		allowed[h] = struct{}{}
	}
	return allowed
}

type Options struct {
	Timeout    time.Duration
	HTTPClient *http.Client
	Providers  []string
}

type providerEntry struct {
	name string
	fn   func(context.Context, string) (*models.ExtractedTweet, error)
}

type Extractor struct {
	timeout          time.Duration
	client           *http.Client
	noRedirectClient *http.Client
	ownsClient       bool
	providers        []providerEntry
}

type mediaVariant struct {
	URL     string
	Bitrate int
	Width   int
	Height  int
}

type providerError struct {
	msg string
	err error
}

func (e *providerError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.err)
	}
	return e.msg
}

func (e *providerError) Unwrap() error { return e.err }

type terminalError struct {
	msg string
}

func (e *terminalError) Error() string { return e.msg }

func New(opts Options) (*Extractor, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	var (
		client     *http.Client
		ownsClient bool
	)

	if opts.HTTPClient != nil {
		client = opts.HTTPClient
	} else {
		transport := netguard.NewSafeTransport(netguard.TransportOptions{
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
		})
		client = &http.Client{
			Transport: transport,
			Timeout:   timeout,
		}
		ownsClient = true
	}

	noRedirectCopy := *client
	noRedirectCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	ext := &Extractor{
		timeout:          timeout,
		client:           client,
		noRedirectClient: &noRedirectCopy,
		ownsClient:       ownsClient,
	}

	providers, err := ext.resolveProviders(opts.Providers)
	if err != nil {
		ext.Close()
		return nil, err
	}
	ext.providers = providers

	return ext, nil
}

func (e *Extractor) resolveProviders(requested []string) ([]providerEntry, error) {
	registry := map[string]func(context.Context, string) (*models.ExtractedTweet, error){
		"fxtwitter":   e.extractFxTwitter,
		"vxtwitter":   e.extractVxTwitter,
		"syndication": e.extractSyndication,
	}

	names := requested
	if len(names) == 0 {
		names = defaultProviderOrder
	}

	var resolved []providerEntry
	seen := make(map[string]struct{}, len(names))
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		fn, ok := registry[name]
		if !ok {
			return nil, fmt.Errorf("unknown extractor provider %q: expected fxtwitter, vxtwitter, or syndication", raw)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		resolved = append(resolved, providerEntry{name: name, fn: fn})
	}
	if len(resolved) == 0 {
		return nil, errors.New("extractor requires at least one valid provider")
	}
	return resolved, nil
}

func (e *Extractor) Close() {
	if e == nil {
		return
	}
	if e.ownsClient && e.client != nil {
		e.client.CloseIdleConnections()
	}
}

func (e *Extractor) Extract(ctx context.Context, targetURL string) (*models.ExtractedTweet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cleaned := strings.TrimRight(strings.TrimSpace(targetURL), trailingPunct)
	if cleaned == "" {
		return nil, &models.ExtractionError{Message: "empty target URL"}
	}

	parsed, err := url.Parse(cleaned)
	if err != nil {
		return nil, &models.ExtractionError{Message: fmt.Sprintf("invalid target URL: %s", cleaned), Err: err}
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, &models.ExtractionError{Message: fmt.Sprintf("unsupported URL scheme: %s", cleaned)}
	}

	host := normalizeHost(parsed.Hostname())
	resolvedURL := cleaned

	if _, isShort := shortlinkHosts[host]; isShort {
		resolvedURL, err = e.resolveTcoURL(ctx, cleaned)
		if err != nil {
			return nil, err
		}
		parsed, err = url.Parse(resolvedURL)
		if err != nil {
			return nil, &models.ExtractionError{Message: fmt.Sprintf("invalid resolved URL: %s", resolvedURL), Err: err}
		}
		host = normalizeHost(parsed.Hostname())
	}

	if _, isDirect := directMediaHosts[host]; isDirect {
		return extractDirectMedia(resolvedURL)
	}

	tweetID := parseTweetID(resolvedURL)
	if tweetID == "" {
		return nil, &models.ExtractionError{Message: fmt.Sprintf("could not parse tweet ID from URL: %s", resolvedURL)}
	}

	return e.extractStatus(ctx, tweetID)
}

func ExtractXTargets(text string, maxTargets int) []string {
	if maxTargets <= 0 {
		maxTargets = defaultMaxTargets
	}
	if text == "" {
		return nil
	}

	type dedupeKey struct {
		kind string
		val  string
	}

	var targets []string
	seen := make(map[dedupeKey]struct{})

	for _, rawCandidate := range splitURLMatches(text) {
		candidate := strings.TrimRight(rawCandidate, trailingPunct)
		if candidate == "" {
			continue
		}
		parsed, err := url.Parse(candidate)
		if err != nil {
			continue
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "http" && scheme != "https" {
			continue
		}
		host := normalizeHost(parsed.Hostname())

		var key dedupeKey
		switch {
		case isStatusHost(host):
			tweetID := parseTweetID(candidate)
			if tweetID == "" {
				continue
			}
			key = dedupeKey{kind: "status", val: tweetID}
		case isShortlinkHost(host):
			if !tcoPathRe.MatchString(parsed.Path) {
				continue
			}
			key = dedupeKey{kind: "tco", val: strings.Trim(parsed.Path, "/")}
		case host == "pbs.twimg.com":
			if !isDirectPBSPhotoPath(parsed.Path) && !isDirectPBSGIFPath(parsed.Path) {
				continue
			}
			key = dedupeKey{kind: "direct", val: candidate}
		case host == "video.twimg.com":
			if strings.Trim(parsed.Path, "/") == "" {
				continue
			}
			key = dedupeKey{kind: "direct", val: candidate}
		default:
			continue
		}

		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		targets = append(targets, candidate)
		if len(targets) >= maxTargets {
			break
		}
	}

	return targets
}

func parseTweetID(rawURL string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(rawURL), trailingPunct)
	if cleaned == "" {
		return ""
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if !isStatusHost(normalizeHost(parsed.Hostname())) {
		return ""
	}
	m := statusPathRe.FindStringSubmatch(parsed.Path)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func upgradeTwimgPhotoURL(rawURL string) (origURL string, fallbackURLs []string) {
	trimmed := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return rawURL, nil
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := normalizeHost(parsed.Hostname())
	if (scheme != "http" && scheme != "https") || host != "pbs.twimg.com" {
		return rawURL, nil
	}
	if !isDirectPBSPhotoPath(parsed.Path) {
		return rawURL, nil
	}

	pathNoSize, _, _ := strings.Cut(parsed.Path, ":")
	var (
		basePath string
		format   string
	)

	if loc := photoExtRe.FindStringSubmatchIndex(pathNoSize); loc != nil {
		basePath = pathNoSize[:loc[0]]
		format = strings.ToLower(pathNoSize[loc[2]:loc[3]])
	} else {
		basePath = pathNoSize
		format = strings.ToLower(strings.TrimSpace(parsed.Query().Get("format")))
		if format == "" {
			format = "jpg"
		}
	}

	if format == "jpeg" {
		format = "jpg"
	}
	switch format {
	case "jpg", "png", "webp", "gif":
	default:
		format = "jpg"
	}

	origURL = (&url.URL{
		Scheme:   "https",
		Host:     "pbs.twimg.com",
		Path:     basePath,
		RawQuery: fmt.Sprintf("format=%s&name=orig", format),
	}).String()
	largeURL := (&url.URL{
		Scheme:   "https",
		Host:     "pbs.twimg.com",
		Path:     basePath,
		RawQuery: fmt.Sprintf("format=%s&name=large", format),
	}).String()

	rawNormalized := trimmed
	if scheme == "http" {
		rawNormalized = upgradeHTTPToHTTPS(trimmed)
	}

	var fallbacks []string
	for _, candidate := range []string{largeURL, rawNormalized} {
		if candidate == "" || candidate == origURL {
			continue
		}
		if !slices.Contains(fallbacks, candidate) {
			fallbacks = append(fallbacks, candidate)
		}
	}
	return origURL, fallbacks
}

func generateSyndicationToken(tweetID string) string {
	trimmed := strings.TrimSpace(tweetID)
	if trimmed == "" {
		return ""
	}
	numericID, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(numericID) || math.IsInf(numericID, 0) || numericID <= 0 {
		return ""
	}
	// Explicit float64(...) conversions prevent Go arm64 FMA contraction so arithmetic
	// matches JavaScript IEEE-754 double rounding bit-for-bit.
	value := float64(float64(numericID/1e15) * float64(math.Pi))
	base36 := floatToBase36JS(value)
	return syndicationStripRe.ReplaceAllString(base36, "")
}

func float64ULP(x float64) float64 {
	exp := int((math.Float64bits(x) >> 52) & 0x7ff)
	switch {
	case exp > 52:
		return math.Float64frombits(uint64(exp-52) << 52)
	case exp > 0:
		return math.Float64frombits(uint64(1) << uint(exp-1))
	default:
		return math.SmallestNonzeroFloat64
	}
}

func floatToBase36JS(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value >= float64(uint64(1)<<63) {
		return "0"
	}

	intPart := uint64(math.Floor(value))
	fraction := float64(value - float64(intPart))

	delta := 0.5 * float64ULP(value)
	if delta < math.SmallestNonzeroFloat64 {
		delta = math.SmallestNonzeroFloat64
	}

	var fracDigits []int
	if fraction >= delta {
		for iter := 0; iter < maxBase36FracDigits; iter++ {
			fraction = float64(fraction * 36.0)
			delta = float64(delta * 36.0)
			digit := int(fraction)
			if digit < 0 {
				digit = 0
			} else if digit >= 36 {
				digit = 35
			}
			fracDigits = append(fracDigits, digit)
			fraction = float64(fraction - float64(digit))
			if fraction > 0.5 || (fraction == 0.5 && (digit&1) == 1) {
				if fraction+delta > 1.0 {
					carry := 1
					for idx := len(fracDigits) - 1; idx >= 0 && carry > 0; idx-- {
						newDigit := fracDigits[idx] + carry
						if newDigit == 36 {
							fracDigits[idx] = 0
							carry = 1
						} else {
							fracDigits[idx] = newDigit
							carry = 0
						}
					}
					if carry > 0 {
						intPart++
					}
					for len(fracDigits) > 0 && fracDigits[len(fracDigits)-1] == 0 {
						fracDigits = fracDigits[:len(fracDigits)-1]
					}
					break
				}
			}
			if fraction < delta {
				break
			}
		}
	}

	intStr := strconv.FormatUint(intPart, 36)
	if len(fracDigits) == 0 {
		return intStr
	}

	var sb strings.Builder
	sb.Grow(len(intStr) + 1 + len(fracDigits))
	sb.WriteString(intStr)
	sb.WriteByte('.')
	for _, d := range fracDigits {
		sb.WriteByte(base36Digits[d])
	}
	return sb.String()
}

func (e *Extractor) resolveTcoURL(ctx context.Context, startURL string) (string, error) {
	currentURL := startURL
	for hop := 0; hop < maxRedirectHops; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil) //nolint:gosec // G704: host allowlisted and dialed via netguard.NewSafeTransport
		if err != nil {
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("failed to build request for t.co URL %s", currentURL),
				Err:     err,
			}
		}
		req.Header.Set("User-Agent", defaultUserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		resp, err := e.noRedirectClient.Do(req) //nolint:gosec // G704: host allowlisted and dialed via netguard.NewSafeTransport
		if err != nil {
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("failed to resolve t.co URL %s", currentURL),
				Err:     err,
			}
		}

		var nextLocation string
		switch resp.StatusCode {
		case http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusSeeOther,
			http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect:
			nextLocation = strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		case http.StatusOK:
			body, readErr := readLimitedBody(resp.Body, maxAPIResponseBytes)
			_ = resp.Body.Close()
			if readErr != nil {
				return "", &models.ExtractionError{
					Message: fmt.Sprintf("failed to read t.co HTML response from %s", currentURL),
					Err:     readErr,
				}
			}
			nextLocation = extractTcoHTMLRedirect(string(body))
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}

		if nextLocation == "" {
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("shortlink did not redirect to a valid target (HTTP %d): %s", resp.StatusCode, currentURL),
			}
		}

		baseParsed, err := url.Parse(currentURL)
		if err != nil {
			return "", &models.ExtractionError{Message: fmt.Sprintf("invalid current URL: %s", currentURL), Err: err}
		}
		nextParsed, err := baseParsed.Parse(strings.TrimSpace(nextLocation))
		if err != nil {
			return "", &models.ExtractionError{Message: fmt.Sprintf("invalid redirect target %q", nextLocation), Err: err}
		}

		nextScheme := strings.ToLower(nextParsed.Scheme)
		if nextScheme != "http" && nextScheme != "https" {
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("blocked redirect with unsupported scheme: %s", nextParsed.String()),
			}
		}
		if nextParsed.User != nil {
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("blocked redirect containing credentials: %s", nextParsed.String()),
			}
		}

		nextHost := normalizeHost(nextParsed.Hostname())
		if _, allowed := allowedRedirectHosts[nextHost]; !allowed {
			label := nextHost
			if label == "" {
				label = nextParsed.String()
			}
			return "", &models.ExtractionError{
				Message: fmt.Sprintf("blocked redirect to disallowed host: %s", label),
			}
		}

		nextURL := nextParsed.String()
		if parseTweetID(nextURL) != "" || isDirectMediaURL(nextURL) {
			return nextURL, nil
		}

		currentURL = nextURL
	}

	return "", &models.ExtractionError{
		Message: fmt.Sprintf("exceeded %d redirect hops while resolving %s", maxRedirectHops, startURL),
	}
}

func extractTcoHTMLRedirect(htmlText string) string {
	if htmlText == "" {
		return ""
	}
	if m := htmlMetaRefreshRe1.FindStringSubmatch(htmlText); len(m) >= 2 {
		return strings.TrimSpace(html.UnescapeString(m[1]))
	}
	if m := htmlMetaRefreshRe2.FindStringSubmatch(htmlText); len(m) >= 2 {
		return strings.TrimSpace(html.UnescapeString(m[1]))
	}
	if m := htmlLocationReplaceRe.FindStringSubmatch(htmlText); len(m) >= 2 {
		return strings.TrimSpace(strings.ReplaceAll(html.UnescapeString(m[1]), `\/`, "/"))
	}
	if m := htmlTitleURLRe.FindStringSubmatch(htmlText); len(m) >= 2 {
		return strings.TrimSpace(html.UnescapeString(m[1]))
	}
	return ""
}

func extractDirectMedia(rawURL string) (*models.ExtractedTweet, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, &models.ExtractionError{Message: fmt.Sprintf("invalid direct media URL: %s", rawURL), Err: err}
	}
	host := normalizeHost(parsed.Hostname())
	httpsURL := upgradeHTTPToHTTPS(rawURL)

	switch host {
	case "pbs.twimg.com":
		if isDirectPBSPhotoPath(parsed.Path) {
			origURL, fallbacks := upgradeTwimgPhotoURL(httpsURL)
			pathNoSize, _, _ := strings.Cut(parsed.Path, ":")
			baseName := urlPathStem(pathNoSize, "direct_photo")
			return &models.ExtractedTweet{
				TweetID: baseName,
				Media: []models.MediaItem{
					{
						MediaType:    models.MediaTypePhoto,
						URL:          origURL,
						FallbackURLs: fallbacks,
					},
				},
				Provider: "direct",
			}, nil
		}
		if isDirectPBSGIFPath(parsed.Path) {
			baseName := urlPathStem(parsed.Path, "direct_gif")
			return &models.ExtractedTweet{
				TweetID: baseName,
				Media: []models.MediaItem{
					{
						MediaType: models.MediaTypeGIF,
						URL:       httpsURL,
					},
				},
				Provider: "direct",
			}, nil
		}
		return nil, &models.ExtractionError{Message: fmt.Sprintf("unsupported pbs.twimg.com path: %s", rawURL)}

	case "video.twimg.com":
		if strings.Trim(parsed.Path, "/") == "" {
			return nil, &models.ExtractionError{Message: fmt.Sprintf("empty video.twimg.com path: %s", rawURL)}
		}
		baseName := urlPathStem(parsed.Path, "direct_video")
		w, h := parseDimsFromURL(httpsURL)
		return &models.ExtractedTweet{
			TweetID: baseName,
			Media: []models.MediaItem{
				{
					MediaType: models.MediaTypeVideo,
					URL:       httpsURL,
					Width:     w,
					Height:    h,
				},
			},
			Provider: "direct",
		}, nil
	}

	return nil, &models.ExtractionError{Message: fmt.Sprintf("unsupported direct media URL: %s", rawURL)}
}

func (e *Extractor) extractStatus(ctx context.Context, tweetID string) (*models.ExtractedTweet, error) {
	var errMsgs []string
	for _, p := range e.providers {
		if ctx.Err() != nil {
			return nil, &models.ExtractionError{
				Message: fmt.Sprintf("extraction cancelled for tweet %s", tweetID),
				Err:     ctx.Err(),
			}
		}

		tweet, err := p.fn(ctx, tweetID)
		if err == nil {
			return tweet, nil
		}

		if errors.Is(err, models.ErrNoMediaFound) {
			return nil, err
		}

		var termErr *terminalError
		if errors.As(err, &termErr) {
			return nil, &models.ExtractionError{Message: termErr.msg}
		}

		if ctx.Err() != nil {
			return nil, &models.ExtractionError{
				Message: fmt.Sprintf("extraction cancelled during %s for tweet %s", p.name, tweetID),
				Err:     ctx.Err(),
			}
		}

		errMsgs = append(errMsgs, fmt.Sprintf("%s: %v", p.name, err))
	}

	return nil, &models.ExtractionError{
		Message: fmt.Sprintf("all providers failed to extract tweet %s: %s", tweetID, strings.Join(errMsgs, "; ")),
	}
}

func (e *Extractor) fetchJSON(ctx context.Context, apiURL string, dst any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil) //nolint:gosec // G704: fixed upstream provider API URL dialed via netguard.NewSafeTransport
	if err != nil {
		return 0, &providerError{msg: "failed to create request", err: err}
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")

	resp, err := e.client.Do(req) //nolint:gosec // G704: fixed upstream provider API URL dialed via netguard.NewSafeTransport
	if err != nil {
		return 0, &providerError{msg: "HTTP request failed", err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readLimitedBody(resp.Body, maxAPIResponseBytes)
	if err != nil {
		return resp.StatusCode, &providerError{msg: "failed to read response body", err: err}
	}

	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return resp.StatusCode, &providerError{msg: "invalid JSON", err: errors.New("unexpected non-object JSON payload")}
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return resp.StatusCode, &providerError{msg: "invalid JSON", err: err}
	}
	return resp.StatusCode, nil
}

// Resilient scalar DTO types handle upstream JSON quirks where numeric fields
// arrive either as JSON numbers or quoted strings.

type flexString struct {
	Value string
	Set   bool
}

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	f.Set = true
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		f.Value = s
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil
	}
	f.Value = string(trimmed)
	return nil
}

type flexInt struct {
	Value int
	Set   bool
}

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("true")) || bytes.Equal(trimmed, []byte("false")) {
		return nil
	}
	raw := string(trimmed)
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		raw = strings.TrimSpace(s)
		if raw == "" {
			return nil
		}
	}
	if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
		f.Value = int(i)
		f.Set = true
		return nil
	}
	if fl, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(fl) && !math.IsInf(fl, 0) {
		f.Value = int(fl)
		f.Set = true
		return nil
	}
	return nil
}

type flexFloat struct {
	Value float64
	Set   bool
}

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("true")) || bytes.Equal(trimmed, []byte("false")) {
		return nil
	}
	raw := string(trimmed)
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		raw = strings.TrimSpace(s)
		if raw == "" {
			return nil
		}
	}
	if fl, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(fl) && !math.IsInf(fl, 0) {
		f.Value = fl
		f.Set = true
	}
	return nil
}

type mediaVariantDTO struct {
	URL         flexString `json:"url"`
	Bitrate     flexInt    `json:"bitrate"`
	ContentType flexString `json:"content_type"`
	Width       flexInt    `json:"width"`
	Height      flexInt    `json:"height"`
}

type mediaDimsDTO struct {
	Width  flexInt `json:"width"`
	Height flexInt `json:"height"`
}

type fxEnvelope struct {
	Code  flexInt  `json:"code"`
	Tweet *fxTweet `json:"tweet"`
}

type fxTweet struct {
	ID    flexString `json:"id"`
	Media *fxMedia   `json:"media"`
	Quote *fxTweet   `json:"quote"`
}

type fxMedia struct {
	All    []fxMediaEntry `json:"all"`
	Photos []fxMediaEntry `json:"photos"`
	Videos []fxMediaEntry `json:"videos"`
}

type fxMediaEntry struct {
	Type         flexString        `json:"type"`
	URL          flexString        `json:"url"`
	ThumbnailURL flexString        `json:"thumbnail_url"`
	Width        flexInt           `json:"width"`
	Height       flexInt           `json:"height"`
	Duration     flexFloat         `json:"duration"`
	Variants     []mediaVariantDTO `json:"variants"`
}

func (e *Extractor) extractFxTwitter(ctx context.Context, tweetID string) (*models.ExtractedTweet, error) {
	apiURL := fmt.Sprintf("https://api.fxtwitter.com/i/status/%s", tweetID)
	var payload fxEnvelope
	statusCode, err := e.fetchJSON(ctx, apiURL, &payload)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, &terminalError{msg: fmt.Sprintf("tweet %s not found (FxTwitter 404)", tweetID)}
	}
	if statusCode != http.StatusOK {
		return nil, &providerError{msg: fmt.Sprintf("HTTP %d", statusCode)}
	}

	if payload.Code.Set && payload.Code.Value == 404 {
		return nil, &terminalError{msg: fmt.Sprintf("tweet %s not found (FxTwitter code 404)", tweetID)}
	}

	if payload.Tweet == nil {
		return nil, &providerError{msg: "missing 'tweet' field in FxTwitter response"}
	}

	mediaItems := parseFxTwitterMedia(payload.Tweet.Media)
	if len(mediaItems) == 0 && payload.Tweet.Quote != nil {
		mediaItems = parseFxTwitterMedia(payload.Tweet.Quote.Media)
	}

	if len(mediaItems) == 0 {
		return nil, fmt.Errorf("%w: tweet %s", models.ErrNoMediaFound, tweetID)
	}

	resolvedID := payload.Tweet.ID.Value
	if resolvedID == "" {
		resolvedID = tweetID
	}

	return &models.ExtractedTweet{
		TweetID:  resolvedID,
		Media:    mediaItems,
		Provider: "fxtwitter",
	}, nil
}

func parseFxTwitterMedia(mediaObj *fxMedia) []models.MediaItem {
	if mediaObj == nil {
		return nil
	}

	type taggedEntry struct {
		entry       fxMediaEntry
		defaultType string
	}

	var entries []taggedEntry
	if len(mediaObj.All) > 0 {
		for _, el := range mediaObj.All {
			entries = append(entries, taggedEntry{entry: el})
		}
	} else {
		for _, el := range mediaObj.Photos {
			entries = append(entries, taggedEntry{entry: el, defaultType: "photo"})
		}
		for _, el := range mediaObj.Videos {
			entries = append(entries, taggedEntry{entry: el, defaultType: "video"})
		}
	}

	var items []models.MediaItem
	for _, te := range entries {
		if item, ok := parseFxTwitterMediaEntry(te.entry, te.defaultType); ok {
			items = append(items, item)
		}
	}
	return items
}

func parseFxTwitterMediaEntry(entry fxMediaEntry, defaultType string) (models.MediaItem, bool) {
	rawType := strings.ToLower(strings.TrimSpace(entry.Type.Value))
	if rawType == "" {
		rawType = defaultType
	}
	rawURL := strings.TrimSpace(entry.URL.Value)

	isGIF := rawType == "gif" || strings.Contains(rawURL, "/tweet_video/")
	if !isGIF {
		for _, rv := range entry.Variants {
			if strings.Contains(rv.URL.Value, "/tweet_video/") {
				isGIF = true
				break
			}
		}
	}

	width := entry.Width.Value
	height := entry.Height.Value

	if !isGIF && (rawType == "photo" || rawType == "image") {
		if rawURL == "" {
			return models.MediaItem{}, false
		}
		origURL, fallbacks := upgradeTwimgPhotoURL(rawURL)
		return models.MediaItem{
			MediaType:    models.MediaTypePhoto,
			URL:          origURL,
			FallbackURLs: fallbacks,
			Width:        width,
			Height:       height,
		}, true
	}

	if isGIF || rawType == "video" || len(entry.Variants) > 0 {
		variants := buildSortedMP4Variants(entry.Variants, rawURL)
		if len(variants) == 0 {
			return models.MediaItem{}, false
		}
		primaryURL := variants[0].URL
		fallbacks := variantFallbackURLs(variants)
		thumbURL := strings.TrimSpace(entry.ThumbnailURL.Value)
		if width == 0 {
			width = variants[0].Width
		}
		if height == 0 {
			height = variants[0].Height
		}
		mediaType := models.MediaTypeVideo
		if isGIF {
			mediaType = models.MediaTypeGIF
		}
		return models.MediaItem{
			MediaType:       mediaType,
			URL:             primaryURL,
			FallbackURLs:    fallbacks,
			ThumbnailURL:    thumbURL,
			Width:           width,
			Height:          height,
			DurationSeconds: entry.Duration.Value,
		}, true
	}

	if rawURL != "" {
		origURL, fallbacks := upgradeTwimgPhotoURL(rawURL)
		return models.MediaItem{
			MediaType:    models.MediaTypePhoto,
			URL:          origURL,
			FallbackURLs: fallbacks,
			Width:        width,
			Height:       height,
		}, true
	}
	return models.MediaItem{}, false
}

type vxEnvelope struct {
	Error          flexString      `json:"error"`
	TweetID        flexString      `json:"tweetID"`
	Text           *flexString     `json:"text"`
	UserScreenName *flexString     `json:"user_screen_name"`
	MediaExtended  *[]vxMediaEntry `json:"media_extended"`
	MediaURLs      *[]flexString   `json:"mediaURLs"`
	QRT            *vxEnvelope     `json:"qrt"`
}

type vxMediaEntry struct {
	Type           flexString        `json:"type"`
	URL            flexString        `json:"url"`
	ThumbnailURL   flexString        `json:"thumbnail_url"`
	Size           *mediaDimsDTO     `json:"size"`
	Width          flexInt           `json:"width"`
	Height         flexInt           `json:"height"`
	DurationMillis flexFloat         `json:"duration_millis"`
	Duration       flexFloat         `json:"duration"`
	Variants       []mediaVariantDTO `json:"variants"`
}

func (e *Extractor) extractVxTwitter(ctx context.Context, tweetID string) (*models.ExtractedTweet, error) {
	apiURL := fmt.Sprintf("https://api.vxtwitter.com/Twitter/status/%s", tweetID)
	var payload vxEnvelope
	statusCode, err := e.fetchJSON(ctx, apiURL, &payload)
	if err != nil {
		return nil, err
	}
	if statusCode != http.StatusOK {
		return nil, &providerError{msg: fmt.Sprintf("HTTP %d", statusCode)}
	}

	hasExtended := payload.MediaExtended != nil && len(*payload.MediaExtended) > 0
	if payload.Error.Value != "" && !hasExtended {
		return nil, &providerError{msg: payload.Error.Value}
	}

	recognized := payload.MediaExtended != nil ||
		payload.TweetID.Set ||
		payload.Text != nil ||
		payload.UserScreenName != nil ||
		payload.MediaURLs != nil
	if !recognized {
		return nil, &providerError{msg: "unrecognized VxTwitter response structure"}
	}

	mediaItems := parseVxTwitterMedia(&payload)
	if len(mediaItems) == 0 && payload.QRT != nil {
		mediaItems = parseVxTwitterMedia(payload.QRT)
	}

	if len(mediaItems) == 0 {
		return nil, fmt.Errorf("%w: tweet %s", models.ErrNoMediaFound, tweetID)
	}

	resolvedID := payload.TweetID.Value
	if resolvedID == "" {
		resolvedID = tweetID
	}

	return &models.ExtractedTweet{
		TweetID:  resolvedID,
		Media:    mediaItems,
		Provider: "vxtwitter",
	}, nil
}

func parseVxTwitterMedia(payload *vxEnvelope) []models.MediaItem {
	var items []models.MediaItem
	if payload.MediaExtended != nil && len(*payload.MediaExtended) > 0 {
		for _, entry := range *payload.MediaExtended {
			rawURL := strings.TrimSpace(entry.URL.Value)
			if rawURL == "" {
				continue
			}
			rawType := strings.ToLower(strings.TrimSpace(entry.Type.Value))
			var width, height int
			if entry.Size != nil {
				width = entry.Size.Width.Value
				height = entry.Size.Height.Value
			}
			if width == 0 {
				width = entry.Width.Value
			}
			if height == 0 {
				height = entry.Height.Value
			}
			thumbURL := strings.TrimSpace(entry.ThumbnailURL.Value)
			var duration float64
			if entry.DurationMillis.Set {
				duration = entry.DurationMillis.Value / 1000.0
			} else if entry.Duration.Set {
				duration = entry.Duration.Value
			}

			switch {
			case (rawType == "image" || rawType == "photo") && !strings.Contains(rawURL, "/tweet_video/"):
				origURL, fallbacks := upgradeTwimgPhotoURL(rawURL)
				items = append(items, models.MediaItem{
					MediaType:    models.MediaTypePhoto,
					URL:          origURL,
					FallbackURLs: fallbacks,
					Width:        width,
					Height:       height,
				})
			case rawType == "gif" || strings.Contains(rawURL, "/tweet_video/"):
				variants := buildSortedMP4Variants(entry.Variants, rawURL)
				primaryURL := rawURL
				var fallbacks []string
				if len(variants) > 0 {
					primaryURL = variants[0].URL
					fallbacks = variantFallbackURLs(variants)
					if width == 0 {
						width = variants[0].Width
					}
					if height == 0 {
						height = variants[0].Height
					}
				}
				items = append(items, models.MediaItem{
					MediaType:       models.MediaTypeGIF,
					URL:             primaryURL,
					FallbackURLs:    fallbacks,
					ThumbnailURL:    thumbURL,
					Width:           width,
					Height:          height,
					DurationSeconds: duration,
				})
			case rawType == "video":
				variants := buildSortedMP4Variants(entry.Variants, rawURL)
				primaryURL := rawURL
				var fallbacks []string
				if len(variants) > 0 {
					primaryURL = variants[0].URL
					fallbacks = variantFallbackURLs(variants)
					if width == 0 {
						width = variants[0].Width
					}
					if height == 0 {
						height = variants[0].Height
					}
				}
				items = append(items, models.MediaItem{
					MediaType:       models.MediaTypeVideo,
					URL:             primaryURL,
					FallbackURLs:    fallbacks,
					ThumbnailURL:    thumbURL,
					Width:           width,
					Height:          height,
					DurationSeconds: duration,
				})
			}
		}
		return items
	}

	if payload.MediaURLs != nil {
		for _, el := range *payload.MediaURLs {
			cleaned := strings.TrimSpace(el.Value)
			if cleaned == "" {
				continue
			}
			switch {
			case strings.Contains(cleaned, "/tweet_video/"):
				items = append(items, models.MediaItem{
					MediaType: models.MediaTypeGIF,
					URL:       cleaned,
				})
			case strings.Contains(cleaned, "video.twimg.com") || strings.HasSuffix(strings.ToLower(cleaned), ".mp4"):
				w, h := parseDimsFromURL(cleaned)
				items = append(items, models.MediaItem{
					MediaType: models.MediaTypeVideo,
					URL:       cleaned,
					Width:     w,
					Height:    h,
				})
			default:
				origURL, fallbacks := upgradeTwimgPhotoURL(cleaned)
				items = append(items, models.MediaItem{
					MediaType:    models.MediaTypePhoto,
					URL:          origURL,
					FallbackURLs: fallbacks,
				})
			}
		}
	}
	return items
}

type syndicationEnvelope struct {
	Typename     flexString                `json:"__typename"`
	IDStr        flexString                `json:"id_str"`
	Text         *flexString               `json:"text"`
	User         json.RawMessage           `json:"user"`
	MediaDetails *[]syndicationMediaDetail `json:"mediaDetails"`
	Photos       *[]syndicationPhoto       `json:"photos"`
	QuotedTweet  *syndicationEnvelope      `json:"quoted_tweet"`
}

type syndicationMediaDetail struct {
	Type          flexString            `json:"type"`
	MediaURLHTTPS flexString            `json:"media_url_https"`
	URL           flexString            `json:"url"`
	OriginalInfo  *mediaDimsDTO         `json:"original_info"`
	VideoInfo     *syndicationVideoInfo `json:"video_info"`
}

type syndicationVideoInfo struct {
	DurationMillis flexFloat         `json:"duration_millis"`
	Variants       []mediaVariantDTO `json:"variants"`
}

type syndicationPhoto struct {
	URL    flexString `json:"url"`
	Width  flexInt    `json:"width"`
	Height flexInt    `json:"height"`
}

func (e *Extractor) extractSyndication(ctx context.Context, tweetID string) (*models.ExtractedTweet, error) {
	token := generateSyndicationToken(tweetID)
	apiURL := fmt.Sprintf("https://cdn.syndication.twimg.com/tweet-result?id=%s&token=%s&lang=en", tweetID, token)
	var payload syndicationEnvelope
	statusCode, err := e.fetchJSON(ctx, apiURL, &payload)
	if err != nil {
		return nil, err
	}
	if statusCode != http.StatusOK {
		return nil, &providerError{msg: fmt.Sprintf("HTTP %d", statusCode)}
	}
	if payload.Typename.Value == "TweetTombstone" {
		return nil, &providerError{msg: "tweet unavailable (TweetTombstone)"}
	}
	recognized := payload.IDStr.Set ||
		payload.MediaDetails != nil ||
		payload.Text != nil ||
		len(payload.User) > 0 ||
		payload.Photos != nil
	if !recognized {
		return nil, &providerError{msg: "unrecognized Syndication response structure"}
	}

	mediaItems := parseSyndicationMedia(&payload)
	if len(mediaItems) == 0 && payload.QuotedTweet != nil {
		mediaItems = parseSyndicationMedia(payload.QuotedTweet)
	}

	if len(mediaItems) == 0 {
		return nil, fmt.Errorf("%w: tweet %s", models.ErrNoMediaFound, tweetID)
	}

	resolvedID := payload.IDStr.Value
	if resolvedID == "" {
		resolvedID = tweetID
	}

	return &models.ExtractedTweet{
		TweetID:  resolvedID,
		Media:    mediaItems,
		Provider: "syndication",
	}, nil
}

func parseSyndicationMedia(payload *syndicationEnvelope) []models.MediaItem {
	var items []models.MediaItem
	if payload.MediaDetails != nil && len(*payload.MediaDetails) > 0 {
		for _, entry := range *payload.MediaDetails {
			rawType := strings.ToLower(strings.TrimSpace(entry.Type.Value))
			var width, height int
			if entry.OriginalInfo != nil {
				width = entry.OriginalInfo.Width.Value
				height = entry.OriginalInfo.Height.Value
			}
			mediaURL := strings.TrimSpace(entry.MediaURLHTTPS.Value)
			if mediaURL == "" {
				mediaURL = strings.TrimSpace(entry.URL.Value)
			}

			switch rawType {
			case "photo":
				if mediaURL == "" {
					continue
				}
				origURL, fallbacks := upgradeTwimgPhotoURL(mediaURL)
				items = append(items, models.MediaItem{
					MediaType:    models.MediaTypePhoto,
					URL:          origURL,
					FallbackURLs: fallbacks,
					Width:        width,
					Height:       height,
				})
			case "animated_gif", "video":
				if entry.VideoInfo == nil {
					continue
				}
				variants := buildSortedMP4Variants(entry.VideoInfo.Variants, "")
				if len(variants) == 0 {
					continue
				}
				primaryURL := variants[0].URL
				fallbacks := variantFallbackURLs(variants)
				var duration float64
				if entry.VideoInfo.DurationMillis.Set {
					duration = entry.VideoInfo.DurationMillis.Value / 1000.0
				}
				if width == 0 {
					width = variants[0].Width
				}
				if height == 0 {
					height = variants[0].Height
				}
				mediaType := models.MediaTypeVideo
				if rawType == "animated_gif" || strings.Contains(primaryURL, "/tweet_video/") {
					mediaType = models.MediaTypeGIF
				}
				items = append(items, models.MediaItem{
					MediaType:       mediaType,
					URL:             primaryURL,
					FallbackURLs:    fallbacks,
					ThumbnailURL:    mediaURL,
					Width:           width,
					Height:          height,
					DurationSeconds: duration,
				})
			}
		}
		return items
	}

	if payload.Photos != nil {
		for _, photo := range *payload.Photos {
			photoURL := strings.TrimSpace(photo.URL.Value)
			if photoURL == "" {
				continue
			}
			origURL, fallbacks := upgradeTwimgPhotoURL(photoURL)
			items = append(items, models.MediaItem{
				MediaType:    models.MediaTypePhoto,
				URL:          origURL,
				FallbackURLs: fallbacks,
				Width:        photo.Width.Value,
				Height:       photo.Height.Value,
			})
		}
	}
	return items
}

func buildSortedMP4Variants(rawVariants []mediaVariantDTO, fallbackURL string) []mediaVariant {
	byURL := make(map[string]mediaVariant)

	for _, raw := range rawVariants {
		vURL := strings.TrimSpace(raw.URL.Value)
		if vURL == "" {
			continue
		}
		if !isMP4ContentType(raw.ContentType.Value) {
			continue
		}
		bitrate := raw.Bitrate.Value
		w := raw.Width.Value
		h := raw.Height.Value
		if w == 0 || h == 0 {
			uw, uh := parseDimsFromURL(vURL)
			if w == 0 {
				w = uw
			}
			if h == 0 {
				h = uh
			}
		}

		existing, exists := byURL[vURL]
		if !exists || bitrate > existing.Bitrate {
			byURL[vURL] = mediaVariant{
				URL:     vURL,
				Bitrate: bitrate,
				Width:   w,
				Height:  h,
			}
		}
	}

	cleanedFallback := strings.TrimSpace(fallbackURL)
	if cleanedFallback != "" && !strings.Contains(strings.ToLower(cleanedFallback), ".m3u8") {
		if _, exists := byURL[cleanedFallback]; !exists {
			uw, uh := parseDimsFromURL(cleanedFallback)
			byURL[cleanedFallback] = mediaVariant{
				URL:     cleanedFallback,
				Bitrate: 0,
				Width:   uw,
				Height:  uh,
			}
		}
	}

	variants := make([]mediaVariant, 0, len(byURL))
	for _, v := range byURL {
		variants = append(variants, v)
	}
	sort.SliceStable(variants, func(i, j int) bool {
		if variants[i].Bitrate != variants[j].Bitrate {
			return variants[i].Bitrate > variants[j].Bitrate
		}
		areaI := variants[i].Width * variants[i].Height
		areaJ := variants[j].Width * variants[j].Height
		if areaI != areaJ {
			return areaI > areaJ
		}
		return variants[i].URL < variants[j].URL
	})
	return variants
}

func variantFallbackURLs(variants []mediaVariant) []string {
	if len(variants) <= 1 {
		return nil
	}
	fallbacks := make([]string, 0, len(variants)-1)
	for _, v := range variants[1:] {
		fallbacks = append(fallbacks, v.URL)
	}
	return fallbacks
}

func splitURLMatches(text string) []string {
	tokens := urlTokenRe.FindAllString(text, -1)
	if len(tokens) == 0 {
		return nil
	}
	var out []string
	for _, tok := range tokens {
		indices := urlSchemeRe.FindAllStringIndex(tok, -1)
		if len(indices) <= 1 {
			out = append(out, tok)
			continue
		}
		for i := range indices {
			start := indices[i][0]
			end := len(tok)
			if i+1 < len(indices) {
				end = indices[i+1][0]
			}
			out = append(out, tok[start:end])
		}
	}
	return out
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeded %d bytes", limit)
	}
	return data, nil
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func isStatusHost(host string) bool {
	_, ok := statusHosts[host]
	return ok
}

func isShortlinkHost(host string) bool {
	_, ok := shortlinkHosts[host]
	return ok
}

func isDirectPBSPhotoPath(p string) bool {
	return strings.HasPrefix(p, "/media/") && len(p) > len("/media/")
}

func isDirectPBSGIFPath(p string) bool {
	return strings.HasPrefix(p, "/tweet_video/") && len(p) > len("/tweet_video/")
}

func isDirectMediaURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := normalizeHost(parsed.Hostname())
	if host == "pbs.twimg.com" {
		return isDirectPBSPhotoPath(parsed.Path) || isDirectPBSGIFPath(parsed.Path)
	}
	if host == "video.twimg.com" {
		return strings.Trim(parsed.Path, "/") != ""
	}
	return false
}

func upgradeHTTPToHTTPS(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if strings.EqualFold(parsed.Scheme, "http") {
		parsed.Scheme = "https"
		return parsed.String()
	}
	return trimmed
}

func urlPathStem(urlPath, fallback string) string {
	base := path.Base(urlPath)
	if base == "" || base == "." || base == "/" {
		return fallback
	}
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		return fallback
	}
	return stem
}

func parseDimsFromURL(rawURL string) (int, int) {
	m := videoDimsRe.FindStringSubmatch(rawURL)
	if len(m) < 3 {
		return 0, 0
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	return w, h
}

func isMP4ContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mime, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(mime), "video/mp4")
}
