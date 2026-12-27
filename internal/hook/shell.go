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
	piped  bool     // a | is in front of it, whatever it reads in the end
	passed bool     // and the first command of that pipeline reads what is around it
	inputs []string // the redirections it reads, as typed; "<<" for one that can't be repeated
	redirs []span   // every redirection of it
	substs []span   // the <(command) among its words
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

// scope is a ( ), a { }, an if or a loop, or the rest of a line after exec <
// file: the commands in it read what it reads, unless they say otherwise.
type scope struct {
	from, to int   // its first command, and the one after its last
	stdin    stdin // stdinSession when it reads what is around it
	read     bool  // a loop on read, which takes that input itself, line by line
}

// fed says whether c gets input a job wouldn't: takt run passes none on.
func (c command) fed() bool { return c.stdin > stdinNone || len(c.substs) > 0 }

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

// feedGroups gives each command that doesn't say what it reads the input of
// the innermost scope around it that does: cat a | { b; }, or { b; } < a. scopes
// are the ( ) of the line.
//
// What only the first command of a group reads isn't the group's: in if grep -q
// x <<< "$y"; then b; fi, b reads none of it.
func feedGroups(cmds []command, scopes []scope) {
	var open []int
	subshells := len(scopes)
	for i := range cmds {
		c := &cmds[i]
		w := c.texts()
		if len(w) == 1 && w[0] == "exec" && (c.stdin == stdinNone || c.stdin == stdinFile) {
			end := len(cmds)
			for _, s := range scopes[:subshells] { // in a ( ), it ends with that
				if s.from <= i && i < s.to {
					end = min(end, s.to)
				}
			}
			scopes = append(scopes, scope{from: i + 1, to: end, stdin: c.stdin})
		}
	words:
		for j, t := range w {
			switch t {
			case "{", "if", "for", "select", "while", "until":
				g := scope{from: i, to: len(cmds), read: (t == "while" || t == "until") && slices.Contains(w[j:], "read")}
				if j == 0 && c.piped {
					g.stdin = stdinPipe
				}
				open = append(open, len(scopes))
				scopes = append(scopes, g)
				if t == "for" || t == "select" {
					break words
				}
			case "}", "done", "fi":
				if len(open) == 0 {
					break words
				}
				g := &scopes[open[len(open)-1]]
				open = open[:len(open)-1]
				if g.to = i; c.stdin == stdinNone || c.stdin == stdinFile {
					g.stdin = c.stdin // behind its end: it wins over a pipe in front
				}
				break words
			case "then", "do", "else", "elif", "!":
			default:
				break words
			}
		}
	}
	for i := range cmds {
		c := &cmds[i]
		// In cat a | { b; c; }, the pipe is the group's.
		opens := c.stdin == stdinPipe && len(c.words) > 0 && (keywords[c.words[0].text] || c.words[0].text == "for")
		if c.stdin != stdinSession && !opens {
			continue
		}
		in := scope{}
		for _, s := range scopes {
			// The later it starts the further in it is, then the sooner it ends.
			if (s.stdin != stdinSession || s.read) && s.from <= i && i < s.to && (in.to == 0 || s.from > in.from || s.from == in.from && s.to <= in.to) {
				in = s
			}
		}
		switch {
		case in.to == 0 || in.read || opens && in.stdin == stdinPipe && in.from == i:
		case in.stdin == stdinNone:
			c.stdin = stdinNone
		default:
			c.stdin = stdinGroup
		}
	}
	first := map[int]bool{} // of the pipeline that starts there: in (a | b) < file, a reads the file
	for i := range cmds {
		if c := &cmds[i]; !c.piped {
			first[c.from] = c.stdin == stdinGroup
		} else {
			c.passed = first[c.from]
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

// typed are c's words as they stand in the line, quotes and all.
func (c command) typed() []string {
	out := make([]string, len(c.words))
	for i, w := range c.words {
		out[i] = c.src[w.start:w.end]
	}
	return out
}

// parse splits src into simple commands.
func parse(src string) []command {
	var r reader
	cmds, _ := r.read(src, 0, 0, nil)
	scopes := make([]scope, len(r.subs))
	for i, c := range cmds {
		for _, id := range c.subs {
			s := &scopes[id-1]
			if s.to == 0 {
				s.from, s.stdin = i, r.subs[id-1]
			}
			s.to = i + 1
		}
	}
	feedGroups(cmds, scopes)
	return cmds
}

// reader numbers the ( ), <( ) and >( ) of a line from 1, and knows what each
// is given to read.
type reader struct{ subs []stdin }

// deepest is how far <( ) in <( ) are followed.
const deepest = 20

// read splits src from i on: all of it, or with a depth, what is in a <( ), to
// its ). in are the ( ) around it. It returns where it stopped.
func (r *reader) read(src string, i, depth int, in []int) ([]command, int) {
	var (
		cmds    []command
		last    = -1 // the last of them that isn't in a <( )
		cur     command
		inner   []command // those in a <( ) of cur
		pending []string  // heredoc delimiters waiting for the end of the line
		strip   []bool
		cases   []shellCase
		subs    []span // the open ( ): id, and where its pipeline starts
		closed  int    // the ( ) that just ended, 0 for none
		fd      span   // the descriptor in front of a redirection: 2> or {log}>
		untests bool   // no ]] follows any more
	)
	cur = command{src: src, from: i, subs: slices.Clone(in)}
	flush := func() {
		if len(cur.words) > 0 || len(cur.heredocs) > 0 {
			last = len(cmds)
			cmds = append(cmds, cur)
		}
		cmds, inner = append(cmds, inner...), nil
		cur = command{src: src, from: cur.from, subs: slices.Clone(in)}
		for _, s := range subs {
			cur.subs = append(cur.subs, s.start)
		}
		closed = 0
	}
	// reads notes an input redirection that starts at at, of the command or of
	// the ( ) before it. 3< file is no input: what reads descriptor 3 says so.
	reads := func(at int, text, target string) {
		if fd.end == at && fd.end > fd.start && src[fd.start:fd.end] != "0" {
			return
		}
		given := stdinFile
		switch {
		case target == "/dev/null" || text == "<&-":
			given = stdinNone
		case text == "<&0":
			return // what it reads already
		case strings.HasPrefix(text, "<&"):
			text = "<<" // a descriptor of this session
		}
		if len(cur.words) == 0 && closed != 0 {
			r.subs[closed-1] = given
			return
		}
		if cur.stdin = given; given == stdinNone {
			cur.inputs = nil
			return
		}
		cur.inputs = append(cur.inputs, text)
	}
	// redirected notes a redirection from start on, with the descriptor in
	// front of it.
	redirected := func(start, end int) {
		if fd.end == start && fd.end > fd.start {
			start = fd.start
		}
		cur.redirs = append(cur.redirs, span{start, end})
	}
	pipe := func() { cur.stdin, cur.piped = stdinPipe, true }
	// within reads the commands of the <( ) or >( ) whose ( is at i, and
	// returns where it ends.
	within := func(i int) int {
		if depth == deepest {
			return matchParen(src, i)
		}
		given := stdinSession
		if src[i-1] == '>' {
			given = stdinPipe // what is written to it
		}
		r.subs = append(r.subs, given)
		found, end := r.read(src, i+1, depth+1, append(slices.Clone(cur.subs), len(r.subs)))
		inner = append(inner, found...)
		return end
	}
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
				} else if last >= 0 {
					cmds[last].heredocs = append(cmds[last].heredocs, body)
				}
			}
			pending, strip = nil, nil
			piped := cur.stdin == stdinPipe && len(cur.words) == 0
			flush()
			if piped {
				pipe() // a | at the end of the line before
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
			given := stdinSession
			if cur.stdin == stdinPipe && len(cur.words) == 0 {
				given = stdinPipe
			}
			r.subs = append(r.subs, given)
			subs = append(subs, span{len(r.subs), cur.from})
			flush()
			cur.from = i
		case c == ')':
			i++
			ended := span{0, i}
			if len(subs) > 0 {
				ended, subs = subs[len(subs)-1], subs[:len(subs)-1]
			}
			flush()
			if ended.start == 0 && depth > 0 {
				return cmds, i
			}
			cur.from, closed = ended.end, ended.start
		case c == ';' || c == '|':
			i++
			piped := c == '|'
			if i < len(src) && (src[i] == '|' || src[i] == '&' || src[i] == ';') {
				piped = piped && src[i] == '&'
				i++
			}
			cur.aside = piped
			flush()
			if piped {
				pipe()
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
			reads(start, src[start:i], "")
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
			reads(start, "<<", "")
			redirected(start, i)
		case c == '<' || c == '>':
			start := i
			i++
			if i < len(src) && src[i] == '(' { // a <(command) is a word
				if i = within(i); c == '<' {
					cur.substs = append(cur.substs, span{start, i})
				}
				continue
			}
			dup := false // >&2: a descriptor, not a file
			for i < len(src) && (src[i] == '>' || src[i] == '&' || src[i] == '|') {
				dup = dup || src[i] == '&'
				i++
			}
			for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
			target := ""
			if strings.HasPrefix(src[i:], "<(") || strings.HasPrefix(src[i:], ">(") {
				i = within(i + 1) // > >(command)
			} else {
				w, next := readWord(src, i)
				if i, target = next, w.text; c == '>' && !dup {
					cur.out = target // cat > run.sh <<EOF writes the heredoc there
				}
			}
			if c == '<' {
				reads(start, src[start:i], target)
			}
			redirected(start, i)
		default:
			// A file-descriptor redirection like 2>&1 or 2>/dev/null.
			if end := descriptor(src, i); end > i {
				fd = span{i, end}
				i = end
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
			if raw == "[[" && !untests && beforeShellCommand(cur.words) {
				// < and > compare in there, and ( ) && || belong to it.
				if words, end := readTest(src, i); end > 0 {
					cur.words = append(append(cur.words, w), words...)
					i = end
					continue
				}
				untests = true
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
	return cmds, i
}

// descriptor returns where the descriptor at i ends that a redirection is for,
// the 2 of 2>file or the {log} of {log}>file, or i when there is none.
func descriptor(src string, i int) int {
	end := i
	if src[i] == '{' {
		for end++; end < len(src) && (src[end] == '_' || src[end] >= 'a' && src[end] <= 'z' || src[end] >= 'A' && src[end] <= 'Z' || src[end] >= '0' && src[end] <= '9'); {
			end++
		}
		if end == i+1 || end == len(src) || src[end] != '}' {
			return i
		}
		end++
	} else {
		for end < len(src) && src[end] >= '0' && src[end] <= '9' {
			end++
		}
	}
	if end == len(src) || src[end] != '<' && src[end] != '>' {
		return i
	}
	return end
}

// readTest reads the words of a [[ ]] from behind its [[ to its ]], and returns
// where it ends, 0 when it doesn't.
func readTest(src string, i int) (words []word, end int) {
	for i < len(src) {
		if isOperator(src[i]) {
			i++
			continue
		}
		w, next := readWord(src, i)
		if next == i {
			return nil, 0
		}
		words = append(words, w)
		if i = next; src[w.start:next] == "]]" {
			return words, i
		}
	}
	return nil, 0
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
