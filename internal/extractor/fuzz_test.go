package extractor

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func FuzzFloatToBase36JS(f *testing.F) {
	seeds := []uint64{
		0,
		1,
		math.Float64bits(math.SmallestNonzeroFloat64),
		math.Float64bits(1e-308),
		math.Float64bits(0.5),
		math.Float64bits(1.0 / 36.0),
		math.Float64bits(math.Pi),
		math.Float64bits(1890123456789012345.0 / 1e15 * math.Pi),
		math.Float64bits(math.MaxFloat64),
		math.Float64bits(math.NaN()),
		math.Float64bits(math.Inf(1)),
		math.Float64bits(math.Inf(-1)),
		math.Float64bits(-1.5),
		math.Float64bits(float64(uint64(1)<<63) - 1024),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, bits uint64) {
		val := math.Float64frombits(bits)
		out := floatToBase36JS(val)
		if out == "" {
			t.Fatalf("floatToBase36JS(%g) returned empty string", val)
		}
		dots := 0
		for i := 0; i < len(out); i++ {
			ch := out[i]
			switch {
			case ch >= '0' && ch <= '9':
			case ch >= 'a' && ch <= 'z':
			case ch == '.':
				dots++
			default:
				t.Fatalf("floatToBase36JS(%g) = %q contains invalid byte %q", val, out, ch)
			}
		}
		if dots > 1 {
			t.Fatalf("floatToBase36JS(%g) = %q has %d dots", val, out, dots)
		}
	})
}

func TestFloatToBase36JSMatchesNodeReference(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH")
	}

	ids := []string{
		"1", "2", "10", "20", "42", "999", "12345", "999999999",
		"440322224407314432", "1234567890123456789", "1631781081410605056",
		"1700000000000000000", "1800000000000000001", "1890123456789012345",
		"1899999999999999999", "1950000000000000000", "2000000000000000000",
	}
	rawIDs, err := json.Marshal(ids)
	if err != nil {
		t.Fatalf("marshal ids: %v", err)
	}

	script := `const ids = JSON.parse(process.argv[1]);
const out = {};
for (const id of ids) {
  out[id] = ((Number(id) / 1e15) * Math.PI).toString(36).replace(/(0+|\.)/g, '');
}
process.stdout.write(JSON.stringify(out));`

	cmd := exec.CommandContext(context.Background(), nodeBin, "-e", script, string(rawIDs))
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("node reference failed: %v", err)
	}

	var want map[string]string
	if err := json.Unmarshal(stdout, &want); err != nil {
		t.Fatalf("unmarshal node output: %v", err)
	}

	for _, id := range ids {
		got := generateSyndicationToken(id)
		if got != want[id] {
			t.Errorf("generateSyndicationToken(%q) = %q, node reference = %q", id, got, want[id])
		}
	}
}

func FuzzExtractXTargets(f *testing.F) {
	f.Add("看这个 https://x.com/user/status/12345！和 https://t.co/abc123", 5)
	f.Add("https://pbs.twimg.com/media/ABC.jpghttps://video.twimg.com/v/1.mp4", 3)
	f.Add("https://fxtwitter.com/u/status/1 https://twitter.com/u/status/1", 0)
	f.Add("http://[::1]/status/1 https://x.com/i/web/status/999999999999999999999", -1)

	f.Fuzz(func(t *testing.T, text string, maxTargets int) {
		effectiveMax := maxTargets
		if effectiveMax <= 0 {
			effectiveMax = defaultMaxTargets
		}
		got := ExtractXTargets(text, maxTargets)
		if len(got) > effectiveMax {
			t.Fatalf("len(targets)=%d exceeded effectiveMax=%d", len(got), effectiveMax)
		}
		for _, target := range got {
			parsed, err := url.Parse(target)
			if err != nil {
				t.Fatalf("returned unparseable URL %q: %v", target, err)
			}
			scheme := strings.ToLower(parsed.Scheme)
			if scheme != "http" && scheme != "https" {
				t.Fatalf("returned disallowed scheme %q in %q", scheme, target)
			}
			host := normalizeHost(parsed.Hostname())
			if _, ok := allowedRedirectHosts[host]; !ok {
				t.Fatalf("returned disallowed host %q in %q", host, target)
			}
		}
		if len(got) > 0 {
			again := ExtractXTargets(strings.Join(got, " "), len(got))
			if !reflect.DeepEqual(again, got) {
				t.Fatalf("ExtractXTargets not idempotent:\nfirst:  %#v\nsecond: %#v", got, again)
			}
		}
	})
}

func FuzzUpgradeTwimgPhotoURL(f *testing.F) {
	f.Add("https://pbs.twimg.com/media/ABC123.jpg")
	f.Add("http://pbs.twimg.com/media/ABC123.png:large")
	f.Add("https://pbs.twimg.com/media/ABC123?format=webp&name=small")
	f.Add("https://pbs.twimg.com/media/ABC123?format=orig&name=orig")
	f.Add("https://pbs.twimg.com/media/ABC%23000")
	f.Add("https://pbs.twimg.com/media/ABC%3Ffoo=bar")
	f.Add("https://example.com/photo.jpg")
	f.Add("://bad-url")

	f.Fuzz(func(t *testing.T, raw string) {
		orig1, _ := upgradeTwimgPhotoURL(raw)
		orig2, _ := upgradeTwimgPhotoURL(orig1)
		if orig2 != orig1 {
			t.Fatalf("upgradeTwimgPhotoURL not idempotent: input=%q orig1=%q orig2=%q", raw, orig1, orig2)
		}
	})
}

func FuzzExtractTcoHTMLRedirect(f *testing.F) {
	f.Add(`<META http-equiv="refresh" content="0;URL=https://x.com/u/status/1">`)
	f.Add(`<meta content="0;url=https://pbs.twimg.com/media/A.jpg" http-equiv="refresh">`)
	f.Add(`<script>location.replace("https:\/\/x.com\/u\/status\/1")</script>`)
	f.Add(`<title>https://x.com/u/status/1</title>`)
	f.Add(`<html><body>nothing</body></html>`)

	f.Fuzz(func(t *testing.T, htmlText string) {
		got := extractTcoHTMLRedirect(htmlText)
		if got != strings.TrimSpace(got) {
			t.Fatalf("extractTcoHTMLRedirect returned untrimmed output %q", got)
		}
	})
}
