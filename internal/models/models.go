package models

import (
	"errors"
	"fmt"
)

type MediaType string

const (
	MediaTypePhoto MediaType = "photo"
	MediaTypeGIF   MediaType = "gif"
	MediaTypeVideo MediaType = "video"
)

// IsValid reports whether t is a supported media type.
func (t MediaType) IsValid() bool {
	switch t {
	case MediaTypePhoto, MediaTypeGIF, MediaTypeVideo:
		return true
	default:
		return false
	}
}

type MediaItem struct {
	MediaType       MediaType
	URL             string
	FallbackURLs    []string
	ThumbnailURL    string
	Width           int
	Height          int
	DurationSeconds float64
}

type ExtractedTweet struct {
	TweetID  string
	Media    []MediaItem
	Provider string
}

type DownloadedMedia struct {
	Item          MediaItem
	FilePath      string
	ThumbnailPath string
}

type OversizedMedia struct {
	Item          MediaItem
	BestURL       string
	EstimatedSize int64
}

type DownloadBatchResult struct {
	Downloaded []DownloadedMedia
	Oversized  []OversizedMedia
}

var ErrNoMediaFound = errors.New("no downloadable media found in tweet")

type ExtractionError struct {
	Message string
	Err     error
}

func (e *ExtractionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message != "" && e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "extraction error"
}

func (e *ExtractionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type DownloadError struct {
	Message string
	Err     error
}

func (e *DownloadError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message != "" && e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "download error"
}

func (e *DownloadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
