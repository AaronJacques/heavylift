package hook

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/gitship"
)

// A job gets no input from the line, so a command that reads some is refused
// with a line that has the input in it. That line runs somewhere else, later
// and on its own: what the typed one gets from this session (a loop's
// variable, a file outside the checkout, git's state) isn't there, and the
// command would find its input empty and call that a success. So the line
// repeats only what is the same in the job, and has INPUT for all else.

// inputFile stands in a suggestion for input that the line can't repeat.
const inputFile = "INPUT"

// printers are the programs that print the same in the job, from their
// arguments and the files of the checkout.
var printers = map[string]bool{
	"cat": true, "head": true, "tail": true, "tac": true, "nl": true, "echo": true, "printf": true, "yes": true, "seq": true,
	"grep": true, "egrep": true, "fgrep": true, "sed": true, "awk": true, "cut": true, "tr": true, "sort": true, "uniq": true,
	"wc": true, "paste": true, "comm": true, "jq": true, "ls": true,
}

// run is c as typed from its i-th word on, for a line that has its input too:
// the redirections come behind it (feed), and a <(command) stays where it is.
func (k *checker) run(c command, i int) string {
	if !c.fed() || i >= len(c.words) {
		return c.raw(i)
	}
	type part struct {
		at   int
		text string
	}
	var parts []part
	for _, w := range c.words[i:] {
		parts = append(parts, part{w.start, c.src[w.start:w.end]})
	}
	for _, s := range c.substs {
		if s.start > c.words[i].start {
			text := c.src[s.start:s.end]
			if !k.same(strings.TrimSuffix(text[2:], ")")) {
				text = inputFile
			}
			parts = append(parts, part{s.start, text})
		}
	}
	slices.SortFunc(parts, func(a, b part) int { return a.at - b.at })
	var out []string
	for _, p := range parts {
		out = append(out, p.text)
	}
	return strings.Join(out, " ")
}

// feed is run, c's command, as one shell command together with what c reads.
func (k *checker) feed(c command, run string) string {
	line := run
	before := strings.TrimSpace(c.src[c.from:c.words[0].start])
	for opens, rest, ok := strings.Cut(before, " "); ok && keywords[opens] && opens != "!" && opens != "}"; opens, rest, ok = strings.Cut(before, " ") {
		before = strings.TrimSpace(rest) // do cat a | b
	}
	switch {
	case c.stdin <= stdinNone: // only a <(command) among its words
	case c.stdin == stdinFile && k.sameInputs(c.inputs):
		line = run + " " + strings.Join(c.inputs, " ")
	case c.stdin == stdinPipe && !c.passed && k.same(strings.TrimRight(before, "|&")):
		line = before + " " + run
	default:
		line = run + " < " + inputFile
	}
	shell := "sh"
	if strings.Contains(line, "<<<") || strings.Contains(line, "<(") {
		shell = "bash"
	}
	flags := " -c "
	if slices.ContainsFunc(references(line), func(n string) bool { return n != "PWD" }) {
		flags = " -uc " // a variable the job hasn't got is an error, not empty
	}
	return shell + flags + shellWord(line)
}

// wholeFolder are grep's options to read all that is in a folder.
var wholeFolder = regexp.MustCompile(`^(-[A-Za-z]*[rRd]|--(recursive|dereference-recursive|directories))`)

// same says whether src prints in the job what it prints here.
func (k *checker) same(src string) bool {
	if len(k.lacking(src)) > 0 {
		return false
	}
	cmds := parse(src)
	for _, c := range cmds {
		w := c.texts()
		if len(w) == 0 || !printers[w[0]] || !k.sameInputs(c.inputs) {
			return false
		}
		args := c.words[1:]
		switch w[0] {
		case "ls": // a folder's, or by time or size: a checkout's files are all new
			if len(w) == 1 || slices.ContainsFunc(w[1:], func(a string) bool { return strings.HasPrefix(a, "-") }) {
				return false
			}
		case "grep", "egrep", "fgrep":
			if slices.ContainsFunc(w[1:], wholeFolder.MatchString) {
				return false
			}
		case "echo", "printf", "yes", "seq": // only text, but for what the shell finds
			args = slices.DeleteFunc(slices.Clone(args), func(a word) bool {
				return !strings.ContainsAny(quotedPart.ReplaceAllString(src[a.start:a.end], ""), "*?[{~$")
			})
		}
		if k.stays(src, args) {
			return false
		}
	}
	return len(cmds) > 0
}

// sameInputs says whether redirections read in the job what they read here.
func (k *checker) sameInputs(inputs []string) bool {
	for _, in := range inputs {
		from := strings.TrimLeft(in, "< \t")
		if in == "<<" || len(k.lacking(in)) > 0 {
			return false
		}
		switch w, _ := readWord(from, 0); {
		case strings.HasPrefix(in, "<<<"):
		case strings.HasPrefix(from, "("):
			if !k.same(strings.TrimSuffix(from[1:], ")")) {
				return false
			}
		case k.stays(from, []word{w}):
			return false
		}
	}
	return true
}

// quotedPart is what stands in quotes or behind a backslash: the shell expands
// no pattern in it.
var quotedPart = regexp.MustCompile(`'[^']*'|"(?:\\.|[^"\\])*"|\\.`)

// stays says whether one of args, words of src, may name what a job doesn't
// get: a file outside the checkout, or one that git ignores or exclude keeps
// here. Only a clear no from git counts as one.
func (k *checker) stays(src string, args []word) bool {
	var files []string
	for _, w := range args {
		a, raw := w.text, src[w.start:w.end]
		bare := quotedPart.ReplaceAllString(raw, "")
		if refs := references(raw); len(refs) > 0 {
			for _, pwd := range []string{"$PWD/", "${PWD}/"} {
				a = strings.TrimPrefix(a, pwd)
			}
			value, ok := k.expand(a)
			if !ok || strings.ContainsAny(value, "*?[{~ ") {
				return true
			}
			a = value
		}
		if strings.HasPrefix(a, "-") { // --file=list, -flist
			_, value, long := strings.Cut(a, "=")
			if !long && !strings.HasPrefix(a, "--") && len(a) > 2 {
				value = a[2:]
			}
			if a = value; a == "/" {
				continue // cut -d/
			}
		}
		if a == "" || a == "/dev/null" {
			continue
		}
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, "~") || slices.Contains(strings.Split(a, "/"), "..") ||
			strings.ContainsAny(bare, "{[") || strings.Contains(bare, "**") { // a shell may find more there than Glob
			return true
		}
		files = append(files, path.Clean(a))
		if strings.ContainsAny(bare, "*?") {
			found, err := fs.Glob(os.DirFS(k.dir), path.Clean(a))
			if err != nil {
				return true
			}
			files = append(files, found...)
		}
	}
	if len(files) == 0 {
		return false
	}
	if k.dir == "" {
		return true
	}
	for _, f := range files {
		// Most are no file: a pattern, a number, a text. What a folder holds or
		// a link leads to may be ignored, whatever git says of itself.
		if st, err := os.Lstat(filepath.Join(k.dir, f)); err == nil && !st.Mode().IsRegular() {
			return true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	git := exec.CommandContext(ctx, "git", "-C", k.dir, "-c", "core.fsmonitor=false", "check-ignore", "-z", "--stdin")
	git.Env, git.Stdin = gitship.OwnEnv(), strings.NewReader("./"+strings.Join(files, "\x00./")+"\x00") // :x is a file's name too
	// It ends with 0 when one is ignored, 1 when none is, and else it can't tell.
	var exit *exec.ExitError
	if err := git.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return true
	}
	return k.excluded(files)
}

// excluded says whether an exclude in takt.yml may keep one of files, from the
// line's folder, on this computer.
func (k *checker) excluded(files []string) bool {
	root, err := gitship.RepoRoot(k.dir)
	if err != nil {
		return true
	}
	lists, err := config.Excludes(root)
	if err != nil || len(lists) == 0 {
		return err != nil
	}
	dir, err := filepath.EvalSymlinks(k.dir)
	if err != nil {
		return true
	}
	below, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(below) {
		return true
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, path.Join(filepath.ToSlash(below), f))
	}
	kept, _, err := lists.Match(paths)
	return err != nil || len(kept) > 0
}

// lacking are the references in src that the job has no value for, or one of
// its own: all but the variables the line exports, which --env passes on.
func (k *checker) lacking(src string) (out []string) {
	for _, n := range references(src) {
		if n != "PWD" && !slices.Contains(k.passed, n) {
			out = append(out, n)
		}
	}
	return out
}

// loose are the references in src to what only the typed line gives a value: a
// loop's variable, or one that read fills.
func (k *checker) loose(src string) (out []string) {
	for _, n := range references(src) {
		if slices.Contains(k.loops, n) {
			out = append(out, n)
		}
	}
	return out
}

// names keeps the variables that c, a for or a read, gives a value while the
// line runs. Over ssh the ones it sets count too: nothing passes them on.
func (k *checker) names(c command, over string) {
	w := c.texts()
	for len(w) > 0 && (keywords[w[0]] || assignment.MatchString(w[0]) && len(w) > 1) {
		w = w[1:]
	}
	if len(w) == 0 {
		return
	}
	var names []string
	switch w[0] {
	case "for", "select":
		if len(w) > 1 {
			names = w[1:2]
		}
	case "getopts":
		if len(w) > 2 {
			names = w[2:3]
		}
	case "read", "mapfile", "readarray":
		for i := 1; i < len(w); i++ {
			switch {
			case w[i] == "-a":
			case strings.HasPrefix(w[i], "-"):
				if len(w[i]) == 2 && strings.Contains("dinNptuOscC", w[i][1:]) && !(w[0] != "read" && w[i] == "-t") {
					i++ // and its value
				}
			default:
				names = append(names, w[i])
			}
		}
		if len(names) == 0 {
			names = []string{"REPLY", "MAPFILE"}
		}
	default:
		for _, a := range w {
			if name, _, ok := strings.Cut(a, "="); ok && over != "" && assignment.MatchString(a) {
				names = append(names, name)
			}
		}
	}
	for _, n := range names {
		k.passed = slices.DeleteFunc(slices.Clone(k.passed), func(p string) bool { return p == n })
		if !slices.Contains(k.loops, n) {
			k.loops = append(k.loops, n)
		}
	}
}

// references are the names of the variables that a shell fills in when it reads
// src, each once: f for $f and ${f%.csv}, 1 for $1, "(...)" for $(command) and
// `command`.
func references(src string) (out []string) {
	add := func(n string) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	name := func(i int) int {
		for i < len(src) && (src[i] == '_' || src[i] >= 'a' && src[i] <= 'z' || src[i] >= 'A' && src[i] <= 'Z' || src[i] >= '0' && src[i] <= '9') {
			i++
		}
		return i
	}
	quoted := false // in " "
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case c == '\'' && !quoted:
			end := strings.IndexByte(src[i+1:], '\'')
			if end < 0 {
				return out
			}
			i += end + 1
		case c == '`':
			add("(...)")
			if end := strings.IndexByte(src[i+1:], '`'); end >= 0 {
				i += end + 1
			}
		case c == '$' && i+1 < len(src):
			at := i + 1
			switch src[at] {
			case '(':
				add("(...)")
				i = matchParen(src, at) - 1
				continue
			case '\'':
				if quoted {
					continue
				}
				for i = at + 1; i < len(src) && src[i] != '\''; i++ { // $'...'
					if src[i] == '\\' {
						i++
					}
				}
				continue
			case '{':
				at++
				if at+1 < len(src) && (src[at] == '#' || src[at] == '!') && src[at+1] != '}' {
					at++
				}
			}
			if at >= len(src) {
				continue
			}
			end := name(at)
			if src[at] >= '0' && src[at] <= '9' {
				end = at + 1
			}
			if end == at && strings.IndexByte("@*#?$!-", src[at]) >= 0 {
				end = at + 1
			}
			if end > at {
				add(src[at:end])
				i = end - 1
			}
		}
	}
	return out
}
