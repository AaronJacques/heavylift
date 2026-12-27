package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The hook never opens the scripts a command runs: a project names its
// own (bin/ci, bash ci.sh) under move: in takt.yml. It only follows what
// the line itself changes for the commands after it.

// note keeps what c changes for the commands after it on the line: the
// directory (cd, pushd, popd) and the variables it sets. It says whether that
// is all c does, so that a job's --cwd and --env stand for it.
func (k *checker) note(c command) bool {
	words := c.words
	for len(words) > 0 && (keywords[words[0].text] || words[0].text == "command" || words[0].text == "builtin") {
		words = words[1:]
	}
	if len(words) == 0 || c.aside { // cd x &: in a shell of its own
		return false
	}
	w := command{words: words}.texts()
	switch {
	case w[0] == "cd" || w[0] == "pushd":
		if w[0] == "pushd" {
			k.stack = append(k.stack, k.place)
		}
		plain := len(w) == 2 && !strings.HasPrefix(w[1], "-") && !strings.HasPrefix(w[1], "+") || len(w) == 1 && w[0] == "cd"
		target, typed := "~", "~"
		if len(w) > 1 {
			target, typed = w[1], c.src[words[1].start:words[1].end]
		}
		d := k.resolve(target)
		known := plain && c.stdin != stdinPipe && filepath.IsAbs(d) && (!k.lost || filepath.IsAbs(k.absolute(target)))
		if known && k.cdTyped != "" && k.absolute(target) == "" {
			typed = shellWord(d) // cd a; cd ..: the last alone says too little
		}
		k.place = place{dir: k.dir, cdTyped: typed, lost: !known}
		if known {
			k.dir, k.cdAt = d, d
		}
		return true
	case w[0] == "popd":
		if len(k.stack) == 0 || len(w) > 1 {
			k.place = place{dir: k.dir, lost: true}
			break
		}
		k.place, k.stack = k.stack[len(k.stack)-1], k.stack[:len(k.stack)-1]
		return true
	case w[0] == "export" || w[0] == "declare" || w[0] == "typeset" || assignment.MatchString(w[0]):
		args, exports := w, w[0] == "export"
		if !assignment.MatchString(w[0]) {
			for args = w[1:]; len(args) > 0 && strings.HasPrefix(args[0], "-"); {
				exports = exports && args[0] != "-n" || w[0] != "export" && strings.Contains(args[0], "x")
				args = args[1:]
			}
		}
		pass := func(name string) {
			if exports && !slices.Contains(k.passed, name) {
				k.passed = append(k.passed, name)
			}
		}
		for _, a := range args {
			if slices.Contains(k.exported, a) {
				pass(a) // X=x; export X
			}
		}
		for _, a := range args {
			if !assignment.MatchString(a) {
				// VAR=x cmd: for cmd alone
				return exports && !slices.ContainsFunc(args, func(a string) bool { return !slices.Contains(k.passed, a) })
			}
		}
		for _, a := range args {
			name, val, _ := strings.Cut(a, "=")
			if v, ok := k.expand(val); ok {
				k.vars[name] = v
			} else {
				delete(k.vars, name)
			}
			k.loops = slices.DeleteFunc(slices.Clone(k.loops), func(n string) bool { return n == name })
			pass(name)
			if !slices.Contains(k.exported, name) {
				k.exported = append(k.exported, name)
			}
		}
		return true
	}
	return false
}

var varRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// expand replaces $NAME, ${NAME} and a leading ~ in s with what the line
// set (or HOME); ok is false when s refers to anything it can't know.
func (k *checker) expand(s string) (string, bool) {
	if strings.Contains(s, "$(") || strings.Contains(s, "`") {
		return "", false
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		s = "$HOME" + s[1:]
	}
	ok := true
	s = varRef.ReplaceAllStringFunc(s, func(ref string) string {
		name := strings.Trim(ref, "${}")
		if v, set := k.vars[name]; set {
			return v
		}
		if name == "HOME" {
			if h, err := os.UserHomeDir(); err == nil {
				return h
			}
		}
		ok = false
		return ""
	})
	return s, ok && !strings.Contains(s, "$")
}

// absolute is p when it says where it is by itself, else "".
func (k *checker) absolute(p string) string {
	if p, ok := k.expand(p); ok && filepath.IsAbs(p) {
		return p
	}
	return ""
}

// resolve is the file p names, from the line's directory; "" when it
// can't tell.
func (k *checker) resolve(p string) string {
	p, ok := k.expand(p)
	if !ok || p == "" {
		return ""
	}
	if filepath.IsAbs(p) || k.dir == "" {
		return filepath.Clean(p)
	}
	return filepath.Join(k.dir, p)
}
