package downloader

import (
	"path/filepath"
	"strings"
	"testing"
)

func FuzzSanitizeIDAndSafeDestPath(f *testing.F) {
	f.Add("../../etc/passwd", "../evil.jpg")
	f.Add("1890123456789012345", "1890123456789012345_01.jpg")
	f.Add("", ".")
	f.Add("...", "..")
	f.Add("a\\b\\c", `a\b.mp4`)
	f.Add(strings.Repeat("x", 200), "normal.gif")
	f.Add("中文🚀/test", "sub/dir/file.png")

	destDir := f.TempDir()
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		f.Fatalf("filepath.Abs: %v", err)
	}

	f.Fuzz(func(t *testing.T, rawID, rawFilename string) {

		safeID := sanitizeID(rawID)
		if safeID == "" || len(safeID) > 64 {
			t.Fatalf("sanitizeID(%q) = %q has invalid length", rawID, safeID)
		}
		for i := 0; i < len(safeID); i++ {
			ch := safeID[i]
			valid := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
			if !valid {
				t.Fatalf("sanitizeID(%q) = %q contains disallowed byte %q", rawID, safeID, ch)
			}
		}

		derivedPath, err := safeDestPath(destDir, safeID+"_01.jpg")
		if err != nil {
			t.Fatalf("safeDestPath failed for sanitized ID %q: %v", safeID, err)
		}
		absDerived, err := filepath.Abs(derivedPath)
		if err != nil || filepath.Dir(absDerived) != absDest {
			t.Fatalf("derived path %q escaped destDir %q (err=%v)", absDerived, absDest, err)
		}

		if outPath, err := safeDestPath(destDir, rawFilename); err == nil {
			absOut, absErr := filepath.Abs(outPath)
			if absErr != nil || filepath.Dir(absOut) != absDest {
				t.Fatalf("safeDestPath(%q, %q) = %q escaped %q", destDir, rawFilename, absOut, absDest)
			}
			if filepath.Base(absOut) != rawFilename {
				t.Fatalf("safeDestPath(%q, %q) base = %q, want %q", destDir, rawFilename, filepath.Base(absOut), rawFilename)
			}
		}
	})
}
