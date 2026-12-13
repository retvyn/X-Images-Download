package models

import (
	"errors"
	"testing"
)

func TestMediaTypeIsValid(t *testing.T) {
	cases := []struct {
		mt   MediaType
		want bool
	}{
		{MediaTypePhoto, true},
		{MediaTypeGIF, true},
		{MediaTypeVideo, true},
		{"", false},
		{"audio", false},
		{"PHOTO", false},
	}

	for _, tc := range cases {
		if got := tc.mt.IsValid(); got != tc.want {
			t.Errorf("MediaType(%q).IsValid() = %v, want %v", tc.mt, got, tc.want)
		}
	}
}

func TestExtractionError(t *testing.T) {
	base := errors.New("upstream 502")

	var nilErr *ExtractionError
	if got := nilErr.Error(); got != "<nil>" {
		t.Errorf("nil ExtractionError.Error() = %q, want <nil>", got)
	}
	if got := nilErr.Unwrap(); got != nil {
		t.Errorf("nil ExtractionError.Unwrap() = %v, want nil", got)
	}

	cases := []struct {
		name     string
		err      *ExtractionError
		wantMsg  string
		wantWrap error
	}{
		{"both", &ExtractionError{Message: "failed", Err: base}, "failed: upstream 502", base},
		{"message only", &ExtractionError{Message: "not found"}, "not found", nil},
		{"err only", &ExtractionError{Err: base}, "upstream 502", base},
		{"empty", &ExtractionError{}, "extraction error", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tc.wantMsg)
			}
			if !errors.Is(tc.err, tc.wantWrap) && tc.wantWrap != nil {
				t.Errorf("Unwrap() did not match %v", tc.wantWrap)
			}
			if tc.wantWrap == nil && tc.err.Unwrap() != nil {
				t.Errorf("Unwrap() = %v, want nil", tc.err.Unwrap())
			}
		})
	}
}

func TestDownloadError(t *testing.T) {
	base := errors.New("io timeout")

	var nilErr *DownloadError
	if got := nilErr.Error(); got != "<nil>" {
		t.Errorf("nil DownloadError.Error() = %q, want <nil>", got)
	}
	if got := nilErr.Unwrap(); got != nil {
		t.Errorf("nil DownloadError.Unwrap() = %v, want nil", got)
	}

	cases := []struct {
		name     string
		err      *DownloadError
		wantMsg  string
		wantWrap error
	}{
		{"both", &DownloadError{Message: "stream failed", Err: base}, "stream failed: io timeout", base},
		{"message only", &DownloadError{Message: "blocked URL"}, "blocked URL", nil},
		{"err only", &DownloadError{Err: base}, "io timeout", base},
		{"empty", &DownloadError{}, "download error", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tc.wantMsg)
			}
			if tc.wantWrap != nil && !errors.Is(tc.err, tc.wantWrap) {
				t.Errorf("Unwrap() did not match %v", tc.wantWrap)
			}
			if tc.wantWrap == nil && tc.err.Unwrap() != nil {
				t.Errorf("Unwrap() = %v, want nil", tc.err.Unwrap())
			}
		})
	}
}
