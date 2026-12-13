package config

import (
	"strings"
	"testing"
)

func FuzzParseDotEnv(f *testing.F) {
	f.Add("\xef\xbb\xbfexport KEY=\"val\\n\\t\\\"1\\\"\" # comment\nOTHER='single'\nPLAIN=abc # inline\n")
	f.Add("UNCLOSED=\"abc\\")
	f.Add("EMPTY=\n# comment\nNOEQUALS\n=NONAME\n")
	f.Add("export\tFOO=bar\r\nBAZ='unclosed")

	f.Fuzz(func(t *testing.T, content string) {
		parsed := parseDotEnv(content)
		for k := range parsed {
			if k == "" || k != strings.TrimSpace(k) {
				t.Fatalf("parseDotEnv produced invalid key %q", k)
			}
		}
	})
}

func FuzzDotEnvQuotedRoundTrip(f *testing.F) {
	f.Add("TELEGRAM_BOT_TOKEN", "123:abc#def\"ghi\\jkl")
	f.Add("LOG_LEVEL", "DEBUG")
	f.Add("KEY_1", "line1\nline2\r\t\"quoted\"\\slash")
	f.Add("EMPTY_VAL", "")

	f.Fuzz(func(t *testing.T, key, val string) {
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, "=\r\n# \t") || strings.HasPrefix(key, "export") {
			return
		}
		if strings.ContainsAny(val, "\x00") {
			return
		}

		var esc strings.Builder
		for i := 0; i < len(val); i++ {
			switch val[i] {
			case '\\':
				esc.WriteString(`\\`)
			case '"':
				esc.WriteString(`\"`)
			case '\n':
				esc.WriteString(`\n`)
			case '\r':
				esc.WriteString(`\r`)
			case '\t':
				esc.WriteString(`\t`)
			default:
				esc.WriteByte(val[i])
			}
		}

		line := key + `="` + esc.String() + `"` + " # trailing comment\n"
		parsed := parseDotEnv(line)
		got, ok := parsed[key]
		if !ok {
			t.Fatalf("key %q missing from parseDotEnv(%q)", key, line)
		}
		if got != val {
			t.Fatalf("round-trip mismatch for key %q: got %q, want %q (line=%q)", key, got, val, line)
		}
	})
}
