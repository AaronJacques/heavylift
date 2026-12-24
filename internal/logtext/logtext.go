// Package logtext makes a job's log plain text that a panel can show. A log
// holds whatever its command wrote: colors, progress bars that draw over
// themselves, and at worst something meant to deceive whoever reads it.
package logtext

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLine is how many characters of a line are kept.
const MaxLine = 2000

// Clean is raw without terminal codes, control characters and marks that turn
// the direction of text. Of a line that was drawn over with \r it keeps the
// last state. Each line stays a line, and the only control character left is
// the newline.
func Clean(raw []byte) string {
	lines := strings.Split(strings.ToValidUTF8(string(raw), "\uFFFD"), "\n")
	for i, l := range lines {
		lines[i] = cleanLine(l)
	}
	return strings.Join(lines, "\n")
}

func cleanLine(s string) string {
	var line, before []rune // before is what \r last took the cursor back over
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		switch {
		case r == '\x1b':
			n = escape(s)
		case r == '\r':
			if !blank(line) {
				before = line
			}
			line = nil
		case r == '\b':
			line = line[:max(0, len(line)-1)]
		case r == '\t':
			for line = append(line, ' '); len(line)%8 != 0; {
				line = append(line, ' ')
			}
		case r == '\u2028' || r == '\u2029': // breaks a line where it is shown
			line = append(line, ' ')
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\uFEFF':
		default:
			line = append(line, r)
		}
		s = s[n:]
	}
	if blank(line) && len(before) > 0 {
		line = before
	}
	if len(line) > MaxLine {
		line = append(line[:MaxLine:MaxLine], '…')
	}
	return string(line)
}

func blank(line []rune) bool {
	for _, r := range line {
		if r != ' ' {
			return false
		}
	}
	return true
}

// escape is how long the terminal code is that s starts with. One that
// doesn't end within the line loses only its start: the rest is shown, not
// hidden with it.
func escape(s string) int {
	in := func(i int, lo, hi byte) bool { return i < len(s) && s[i] >= lo && s[i] <= hi }
	i := 1
	switch {
	case in(1, '[', '['): // CSI: colors, moving the cursor
		for i = 2; in(i, 0x20, 0x3f); i++ {
		}
	case in(1, ']', ']'), in(1, 'P', 'P'), in(1, 'X', 'X'), in(1, '^', '_'):
		// OSC (a window title, a link) and DCS and its like: a text up to
		// ESC \, or for OSC a bell.
		end := strings.Index(s[2:], "\x1b\\")
		if s[1] == ']' {
			if bell := strings.IndexByte(s[2:], '\a'); bell >= 0 && (end < 0 || bell < end) {
				return 2 + bell + 1
			}
		}
		if end >= 0 {
			return 2 + end + 2
		}
		return 2
	default:
		for ; in(i, 0x20, 0x2f); i++ {
		}
		if in(i, 0x30, 0x7e) {
			i++
		}
		return i
	}
	if in(i, 0x40, 0x7e) {
		i++
	}
	return i
}
