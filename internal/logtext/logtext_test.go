package logtext

import (
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

func TestClean(t *testing.T) {
	long := strings.Repeat("ä", MaxLine)
	for name, tc := range map[string]struct{ in, want string }{
		"plain":                     {"ok\nfine\n", "ok\nfine\n"},
		"no newline at the end":     {"ok\nfin", "ok\nfin"},
		"colors":                    {"\x1b[1;31mFAIL\x1b[0m x_test.go\x1b[K", "FAIL x_test.go"},
		"a window title":            {"\x1b]0;building\a42 passed", "42 passed"},
		"a link":                    {"see \x1b]8;;https://example.com/x\x1b\\the docs\x1b]8;;\x1b\\.", "see the docs."},
		"DCS and a charset":         {"\x1bPq#0~\x1b\\a\x1b(Bb\x1b7c\x1b=d", "abcd"},
		"a title that never ends":   {"\x1b]0;rm -rf\nnext", "0;rm -rf\nnext"},
		"titles, one never ends":    {"\x1b]0;a\ab\x1b]0;c\x1b\\d\x1bPe\x1b\\f\x1b]g\x1bPh", "bdfgh"},
		"a bell ends no DCS":        {"\x1bPa\ab\x1b]c\ad", "abd"},
		"a color cut short":         {"red \x1b[31", "red "},
		"an escape at the end":      {"end\x1b", "end"},
		"progress":                  {"10%\r50%\r100%\ndone", "100%\ndone"},
		"progress, not yet redrawn": {"10%\r50%\r", "50%"},
		"progress wiped with blank": {"100%\r    \rDone\n", "Done\n"},
		"Windows line ends":         {"one\r\ntwo\r\n", "one\ntwo\n"},
		"a spinner":                 {"|\b/\b-\b ok", " ok"},
		"tabs":                      {"ok\tpkg\t1s", "ok      pkg     1s"},
		"text turned round":         {"file\u202Egpj.exe\u2066x\u2069\u200F", "filegpj.exex"},
		"8-bit codes, NUL, a bell":  {"a\u009b\x00b\a\u0085c", "abc"},
		"line separators":           {"a\u2028b\u2029c", "a b c"},
		"bytes that are no text":    {"caf\xe9 \xff\xfe!", "caf\uFFFD \uFFFD!"},
		"markup is text":            {`<script>alert(1)</script><img onerror="x">`, `<script>alert(1)</script><img onerror="x">`},
		"emoji joined up":           {"👩\u200d💻", "👩\u200d💻"},
		"as long as a line may be":  {long + "\n", long + "\n"},
		"longer":                    {long + "b\nc", long + "…\nc"},
		"nothing":                   {"", ""},
	} {
		if got := Clean([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A line full of codes that never end, or that end only far on, takes as long
// as any other: a megabyte of them is a matter of milliseconds, and was one of
// minutes when each looked through the rest of the line.
func TestCleanTakesNoLongerForCodesThatNeverEnd(t *testing.T) {
	const size = 1 << 20
	for name, line := range map[string]string{
		"titles":                 strings.Repeat("\x1b]", size/2),
		"DCS":                    strings.Repeat("\x1bP", size/2),
		"DCS, a bell at the end": strings.Repeat("\x1bP", size/2) + "\a",
		"titles ended by a bell": strings.Repeat("\x1b]\a", size/3),
		"titles ended by ESC":    strings.Repeat("\x1b]\x1b\\", size/4),
	} {
		done := make(chan struct{})
		go func() { Clean([]byte(line)); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: a line of 1 MB takes more than 5s", name)
		}
	}
}

func FuzzClean(f *testing.F) {
	for _, s := range []string{"\x1b[31mred\x1b[0m\r\nx", "\x1b]8;;u\x1b\\t\a", "a\rb\b\b\t\u202e", "\x1bP\x1b", "\xff\xc2"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		got := Clean(raw)
		if !utf8.ValidString(got) {
			t.Fatalf("%q is no UTF-8", got)
		}
		for _, r := range got {
			if r != '\n' && unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				t.Fatalf("%q keeps %U", got, r)
			}
		}
		if n := strings.Count(got, "\n"); n != strings.Count(string(raw), "\n") {
			t.Fatalf("%q has %d line ends", got, n)
		}
		for _, l := range strings.Split(got, "\n") {
			if utf8.RuneCountInString(l) > MaxLine+1 {
				t.Fatal("a line is too long")
			}
		}
		if again := Clean([]byte(got)); again != got {
			t.Fatalf("cleaned twice %q, once %q", again, got)
		}
	})
}
