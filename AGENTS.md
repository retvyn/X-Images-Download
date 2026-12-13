# AGENTS.md

Repository-level product and architectural invariants that linters and compilers cannot infer. Everything mechanizable is enforced in `.golangci.yml`, `Makefile`, and tests.

## Dependency Policy
- **Zero third-party Go dependencies**: `go.mod` must stay stdlib-only (enforced by `depguard` and `make go-mod-pure`). The only external runtime binary is static `ffmpeg` baked into `Dockerfile`.

## Product & Telegram UX Contracts
- **Private chats only**: Silently ignore non-private chats (`group`, `supergroup`, `channel`).
- **Pure media delivery**: Never attach tweet text, author names, source tweet links, or quality-downgrade captions to media messages. Only send text + inline direct-link buttons when a file exceeds Telegram's upload limit (`>50 MB`).
- **True `.gif` delivery**: X/Twitter serves GIFs as silent MP4 clips under `/tweet_video/`. Always transcode non-GIF bytes to a verified `GIF87a`/`GIF89a` file via `ffmpeg` and upload via `sendDocument` (or `SendDocumentMediaGroup`) with `disable_content_type_detection=true`. Do **not** switch GIFs to `sendAnimation` or `sendVideo`—Telegram mobile clients re-encode animations to MP4, preventing users from saving real `.gif` files.
- **Upload size tiers**: Telegram caps photos at `9.5 MB` (`DefaultTelegramPhotoLimitBytes`, downgrading `orig` -> `large`) and videos/GIFs at `50 MB` (`DefaultMaxFileSizeBytes`). Never bundle media into zip/tar archives.

## Security & Resource Invariants
- **Two-layer SSRF defense**: Every outbound X/media HTTP client must enforce (1) host/scheme allowlisting on every redirect hop (`CheckRedirect` returning `http.ErrUseLastResponse`) and (2) socket-level public-IP verification via `internal/netguard.NewSafeTransport` to prevent DNS rebinding and wildcard-subdomain metadata access.
- **Streaming I/O only**: Stream downloads through `io.LimitReader(maxBytes+1)` to ephemeral `/tmp` directories and stream Telegram uploads via `io.Pipe`. Never buffer entire media files in memory.
- **No internal leaks to chat**: Never echo raw `/tmp` paths, bot tokens, upstream URLs, or `ffmpeg` stderr into Telegram replies. Log detailed errors with `slog` correlation (`update_id`, `chat_id`, `tweet_id`) and send static user-safe messages.
- **Syndication token rounding**: Keep explicit `float64(...)` rounding barriers in `internal/extractor`'s `floatToBase36JS` / `generateSyndicationToken` so arm64 FMA contraction does not diverge from JS IEEE-754 `Number.prototype.toString(36)`.

## Verification Gate
- Run `make check` before completing any change (verifies stdlib-only `go.mod`, `gofmt`, `go vet`, `golangci-lint` config + rules, and `go test -race -count=1 ./...`).
