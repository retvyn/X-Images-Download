package bot

import (
	"strings"
	"testing"
)

func FuzzParseCommand(f *testing.F) {
	f.Add("/start")
	f.Add("/dl@x_images_download_bot https://x.com/u/status/1")
	f.Add("/")
	f.Add("//")
	f.Add("//x.com/u/status/1")
	f.Add("/path/to/file")
	f.Add("/@bot")
	f.Add("  /HELP@MyBot\targ1 arg2 ")
	f.Add("plain text message")

	f.Fuzz(func(t *testing.T, text string) {
		cmd, _, args, ok := parseCommand(text)
		if !ok {
			return
		}
		if !isValidBotCommandName(cmd) {
			t.Fatalf("parseCommand(%q) returned invalid cmd %q", text, cmd)
		}
		if cmd != strings.ToLower(cmd) {
			t.Fatalf("parseCommand(%q) returned non-lowercase cmd %q", text, cmd)
		}
		if strings.ContainsAny(cmd, " \t\r\n@/") {
			t.Fatalf("parseCommand(%q) returned malformed cmd %q", text, cmd)
		}
		if args != strings.TrimSpace(args) {
			t.Fatalf("parseCommand(%q) returned untrimmed args %q", text, args)
		}
	})
}
