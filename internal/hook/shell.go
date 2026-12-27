package hook

import (
	"slices"
	"strings"
)

// A small reader for the shell commands coding agents write: enough to
// split a command line into simple commands (at ; & && || | and newlines),
// unquote their words, and keep heredoc bodies, so each command can be
// looked at on its own. It is not a shell: anything it can't follow ends
// up as words that match nothing, so the hook lets it through.

// word is one word of a command: its unquoted text and where it sits in
// the source, so a suggestion can repeat it exactly as it was typed.
type word struct {
	text       string
	start, end int
}

// command is one simple command: its words, the source it came from, and
// the bodies of the heredocs it reads.
type command struct {
	src      string
	words    []word
	heredocs []string
	out      string // the file its output goes to (> file), "" for none

	stdin  stdin
	inputs []string // the redirections it reads, as typed; "<<" for a heredoc
	redirs []span   // every redirection of it
	from   int      // where the pipeline it is in starts
	subs   []int    // the ( ) it is in, outermost first
	aside  bool     // it runs in a shell of its own: | or & follows it
}

// span is a piece of the source.
type span struct{ start, end int }

// stdin says where a command reads its input.
type stdin uint8

const (
	stdinSession stdin = iota // wherever the line itself does
	stdinNone                 // nowhere: < /dev/null
	stdinPipe                 // from the command before it: a | b
	stdinFile                 // from a redirection: < file, <<EOF, <<< text
	stdinGroup                // from what the ( ), { } or loop around it reads
)

// fed says whether c gets input a job wouldn't: takt run passes none on.
func (c command) fed() bool { return c.stdin > stdinNone }

type casePhase uint8

const (
	caseSubject casePhase = iota
	caseIn
	casePattern
	caseBody
)

type shellCase struct {
	phase      casePhase
	pattern    bool
	groupDepth int
}

// raw is the command as typed from its i-th word to its last.
func (c command) raw(i int) string {
	if i >= len(c.words) {
		return ""
	}
	if c.fed() { // without its redirections, which feed puts behind it
		var out []string
		for _, w := range c.words[i:] {
			out = append(out, c.src[w.start:w.end])
		}
		return strings.Join(out, " ")
	}
	return strings.TrimSpace(c.src[c.words[i].start:c.words[len(c.words)-1].end])
}

// between are the redirections typed among c's words from the i-th on, which
// go where the words go.
func (c command) between(i int) string {
	var out []string
	for _, r := range c.redirs {
		if r.start > c.words[i].start && r.start < c.words[len(c.words)-1].start {
			out = append(out, c.src[r.start:r.end])
		}
	}
	return strings.Join(out, " ")
}

// inputFile stands in a suggestion for input that the line can't repeat.
const inputFile = "INPUT"

// feed is run, c's command, as one shell command together with what c reads.
func (c command) feed(run string) string {
	before := strings.TrimSpace(c.src[c.from:c.words[0].start])
	opens, _, _ := strings.Cut(before, " ")
	line := run + " < " + inputFile
	switch {
	case c.stdin == stdinFile && !slices.Contains(c.inputs, "<<"):
		line = run + " " + strings.Join(c.inputs, " ")
	case c.stdin == stdinPipe && !keywords[opens] && !closers[opens] && !strings.Contains(strings.ReplaceAll(before, "<<<", ""), "<<"):
		line = before + " " + run
	}
	shell := "sh"
	if strings.Contains(line, "<<<") || strings.Contains(line, "<(") {
		shell = "bash"
	}
	return shell + " -c " + shellWord(line)
}

// closers end what a keyword opened.
var closers = map[string]bool{"}": true, "done": true, "fi": true, "esac": true}

// feedGroups marks the commands inside { }, if and loops that read what
// the whole of it is given: cat a | { b; }, or { b; } < a. A loop on read takes its
// input itself, line by line.
func feedGroups(cmds []command) {
	type group struct {
		from      int
		fed, read bool
	}
	var open []group
	all := false // exec < file: the rest of the line reads it
	mark := func(c *command) {
		if c.stdin == stdinSession {
			c.stdin = stdinGroup
		}
	}
	for i := range cmds {
		c := &cmds[i]
		w := c.texts()
		fed := c.fed()
		if all || slices.ContainsFunc(open, func(g group) bool { return g.fed }) {
			mark(c)
		}
		if len(w) == 1 && w[0] == "exec" && fed {
			all = true
		}
	words:
		for j, t := range w {
			switch t {
			case "{", "if", "for", "select", "while", "until":
				read := (t == "while" || t == "until") && slices.Contains(w[j:], "read")
				open = append(open, group{from: i, fed: fed && j == 0 && !read, read: read})
				if t == "for" || t == "select" {
					break words
				}
			case "}", "done", "fi":
				if len(open) == 0 {
					break words
				}
				g := open[len(open)-1]
				open = open[:len(open)-1]
				for k := g.from; fed && !g.read && k < i; k++ {
					mark(&cmds[k])
				}
				break words
			case "then", "do", "else", "elif", "!":
			default:
				break words
			}
		}
	}
}

func (c command) texts() []string {
	out := make([]string, len(c.words))
	for i, w := range c.words {
		out[i] = w.text
	}
	return out
}

// parse splits src into simple commands.
func parse(src string) []command {
	var (
		cmds    []command
		cur     command
		pending []string // heredoc delimiters waiting for the end of the line
		strip   []bool
		cases   []shellCase
		subs    []span       // the open ( ): id, and where its pipeline starts
		fedSubs map[int]bool // the ( ) that are given input
		ids     int
		closed  int // the ( ) that just ended, 0 for none
		digit   = -1
	)
	cur.src = src
	flush := func() {
		if len(cur.words) > 0 || len(cur.heredocs) > 0 {
			cmds = append(cmds, cur)
		}
		cur = command{src: src, from: cur.from}
		for _, s := range subs {
			cur.subs = append(cur.subs, s.start)
		}
		closed = 0
	}
	// reads notes an input redirection of the command, or of the ( ) before it.
	reads := func(text, target string) {
		empty := target == "/dev/null" || text == "<&-" || text == "<&0"
		switch {
		case len(cur.words) == 0 && closed != 0:
			if fedSubs == nil {
				fedSubs = map[int]bool{}
			}
			fedSubs[closed] = !empty
		case empty:
			cur.stdin, cur.inputs = stdinNone, nil
		default:
			cur.stdin, cur.inputs = stdinFile, append(cur.inputs, text)
		}
	}
	// redirected notes a redirection from start on, with the descriptor's
	// digit in front of it.
	redirected := func(start, end int) {
		if digit == start-1 && digit >= 0 {
			start--
		}
		cur.redirs = append(cur.redirs, span{start, end})
	}
	i := 0
	for i < len(src) {
		c := src[i]
		var arm *shellCase
		if len(cases) != 0 {
			arm = &cases[len(cases)-1]
		}
		switch {
		case c == '\n':
			i++
			// Heredoc bodies start on the next line; they belong to the
			// command that opened them, which may already be flushed.
			for k, delim := range pending {
				body, next := readHeredoc(src, i, delim, strip[k])
				i = next
				if len(cur.words) > 0 {
					cur.heredocs = append(cur.heredocs, body)
				} else if len(cmds) > 0 {
					cmds[len(cmds)-1].heredocs = append(cmds[len(cmds)-1].heredocs, body)
				}
			}
			pending, strip = nil, nil
			piped := cur.stdin == stdinPipe && len(cur.words) == 0
			flush()
			if piped {
				cur.stdin = stdinPipe // a | at the end of the line before
			} else {
				cur.from = i
			}
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '\\' && i+1 < len(src) && src[i+1] == '\n':
			i += 2 // a continued line
		case c == '#' && (i == 0 || isSpace(src[i-1])):
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case arm != nil && arm.phase == casePattern && c == '(':
			if arm.pattern {
				arm.groupDepth++ // an extended glob inside the pattern
			}
			arm.pattern = true // the arm's opening parenthesis is optional
			i++
		case arm != nil && arm.phase == casePattern && c == ')':
			if arm.groupDepth == 0 {
				arm.phase = caseBody
			} else {
				arm.groupDepth--
			}
			i++
		case arm != nil && arm.phase == casePattern && c == '|':
			i++ // alternatives inside the pattern have no commands
		case arm != nil && arm.phase == caseBody && (strings.HasPrefix(src[i:], ";;") || strings.HasPrefix(src[i:], ";&")):
			i += 2
			if i < len(src) && src[i-1] == ';' && src[i] == '&' {
				i++ // ;;&
			}
			flush()
			cur.from = i
			*arm = shellCase{phase: casePattern}
		case c == '(':
			i++
			ids++
			if cur.fed() && len(cur.words) == 0 {
				if fedSubs == nil {
					fedSubs = map[int]bool{}
				}
				fedSubs[ids] = true
			}
			subs = append(subs, span{ids, cur.from})
			flush()
			cur.from = i
		case c == ')':
			i++
			ended := span{0, i}
			if len(subs) > 0 {
				ended, subs = subs[len(subs)-1], subs[:len(subs)-1]
			}
			flush()
			cur.from, closed = ended.end, ended.start
		case c == ';' || c == '|':
			i++
			pipe := c == '|'
			if i < len(src) && (src[i] == '|' || src[i] == '&' || src[i] == ';') {
				pipe = pipe && src[i] == '&'
				i++
			}
			cur.aside = pipe
			flush()
			if pipe {
				cur.stdin = stdinPipe
			} else {
				cur.from = i
			}
		case c == '&':
			i++
			if i < len(src) && src[i] == '&' {
				i++
			} else if i < len(src) && src[i] == '>' { // &> file
				start := i - 1
				if i++; i < len(src) && src[i] == '>' {
					i++ // &>> file
				}
				i = skipRedirectTarget(src, i)
				redirected(start, i)
				continue
			} else {
				cur.aside = true
			}
			flush()
			cur.from = i
		case c == '<' && strings.HasPrefix(src[i:], "<<<"):
			start := i
			i = skipRedirectTarget(src, i+3)
			reads(src[start:i], "")
			redirected(start, i)
		case c == '<' && strings.HasPrefix(src[i:], "<<"):
			start := i
			i += 2
			dash := i < len(src) && src[i] == '-'
			if dash {
				i++
			}
			for i < len(src) && isSpace(src[i]) {
				i++
			}
			w, next := readWord(src, i)
			i = next
			pending = append(pending, w.text)
			strip = append(strip, dash)
			reads("<<", "")
			redirected(start, i)
		case c == '<' || c == '>':
			start := i
			i++
			dup := false // >&2: a descriptor, not a file
			for i < len(src) && (src[i] == '>' || src[i] == '&' || src[i] == '|') {
				dup = dup || src[i] == '&'
				i++
			}
			for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
			w, next := readWord(src, i)
			if c == '>' && !dup {
				cur.out = w.text // cat > run.sh <<EOF writes the heredoc there
			}
			end := next
			if next < len(src) && src[next] == '(' {
				end = matchParen(src, next) // <(command), whose own commands follow
			}
			if c == '<' {
				reads(src[start:end], w.text)
			}
			redirected(start, end)
			i = next
		default:
			// A file-descriptor redirection like 2>&1 or 2>/dev/null.
			if c >= '0' && c <= '9' && i+1 < len(src) && (src[i+1] == '>' || src[i+1] == '<') {
				digit = i
				i++
				continue
			}
			w, next := readWord(src, i)
			if next == i { // can't read it: step over, never loop
				i++
				continue
			}
			raw := src[i:next]
			i = next
			if arm != nil {
				switch arm.phase {
				case caseSubject:
					arm.phase = caseIn
					continue
				case caseIn:
					if raw == "in" {
						arm.phase = casePattern
						continue
					}
				case casePattern:
					if raw == "esac" && !arm.pattern {
						cases = cases[:len(cases)-1]
					} else {
						arm.pattern = true
					}
					continue
				case caseBody:
					if raw == "esac" && len(cur.words) == 0 {
						cases = cases[:len(cases)-1]
						continue
					}
				}
			}
			if raw == "case" && beforeShellCommand(cur.words) {
				flush()
				cases = append(cases, shellCase{phase: caseSubject})
				continue
			}
			cur.words = append(cur.words, w)
		}
	}
	flush() // a heredoc with no newline after it has no body to read
	for i := range cmds {
		if cmds[i].stdin == stdinSession && slices.ContainsFunc(cmds[i].subs, func(id int) bool { return fedSubs[id] }) {
			cmds[i].stdin = stdinGroup
		}
	}
	feedGroups(cmds)
	return cmds
}

func beforeShellCommand(words []word) bool {
	for _, w := range words {
		if !keywords[w.text] {
			return false
		}
	}
	return true
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isOperator(c byte) bool {
	return c == ';' || c == '|' || c == '&' || c == '<' || c == '>' || c == '(' || c == ')' || isSpace(c)
}

// readWord reads one word starting at i, unquoting it.
func readWord(src string, i int) (word, int) {
	start := i
	var b strings.Builder
	for i < len(src) && !isOperator(src[i]) {
		switch c := src[i]; c {
		case '\'':
			j := strings.IndexByte(src[i+1:], '\'')
			if j < 0 {
				b.WriteString(src[i+1:])
				i = len(src)
				continue
			}
			b.WriteString(src[i+1 : i+1+j])
			i += j + 2
		case '"':
			i++
			for i < len(src) && src[i] != '"' {
				if src[i] == '\\' && i+1 < len(src) && strings.IndexByte(`"\$`+"`", src[i+1]) >= 0 {
					i++
				} else if src[i] == '$' && i+1 < len(src) && src[i+1] == '(' {
					j := matchParen(src, i+1)
					b.WriteString(src[i:j])
					i = j
					continue
				}
				b.WriteByte(src[i])
				i++
			}
			i++
		case '\\':
			if i+1 < len(src) {
				b.WriteByte(src[i+1])
			}
			i += 2
		case '$':
			if i+1 < len(src) && src[i+1] == '\'' {
				// ANSI-C quoting, $'...': a backslash escapes the next
				// character, a quote included.
				i += 2
				for i < len(src) && src[i] != '\'' {
					if src[i] == '\\' && i+1 < len(src) {
						i++
					}
					b.WriteByte(src[i])
					i++
				}
				i++
				continue
			}
			if i+1 < len(src) && src[i+1] == '(' {
				j := matchParen(src, i+1)
				b.WriteString(src[i:j])
				i = j
				continue
			}
			b.WriteByte(c)
			i++
		case '`':
			j := strings.IndexByte(src[i+1:], '`')
			if j < 0 {
				j = len(src) - i - 1
			} else {
				j++
			}
			b.WriteString(src[i : i+1+j])
			i += j + 1
		default:
			b.WriteByte(c)
			i++
		}
	}
	if i > len(src) {
		i = len(src)
	}
	return word{text: b.String(), start: start, end: i}, i
}

// matchParen returns the index just past the ) matching the ( at i.
func matchParen(src string, i int) int {
	depth := 0
	for ; i < len(src); i++ {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(src)
}

func skipRedirectTarget(src string, i int) int {
	for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
		i++
	}
	_, next := readWord(src, i)
	return next
}

// readHeredoc reads lines from i until delim, returning the body and
// where the line after the delimiter starts.
func readHeredoc(src string, i int, delim string, stripTabs bool) (string, int) {
	var body strings.Builder
	for i < len(src) {
		end := strings.IndexByte(src[i:], '\n')
		line, next := src[i:], len(src)
		if end >= 0 {
			line, next = src[i:i+end], i+end+1
		}
		check := line
		if stripTabs {
			check = strings.TrimLeft(line, "\t")
		}
		if check == delim {
			return body.String(), next
		}
		body.WriteString(line)
		body.WriteByte('\n')
		i = next
	}
	return body.String(), i
}
