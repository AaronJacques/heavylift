package hook

import (
	"regexp"
	"slices"
	"strings"

	"takt.now/takt/internal/config"
)

// A job that runs the very command somebody typed is started with less care
// than one that runs another: Codex isn't asked about it, and without a
// coordinator it runs in the checkout, as the person. A repository decides
// what its jobs run, and the same words can start something else: ./ls isn't
// ls. So this file has the one rule for it, and it asks for proof: whatever
// it can't tell is another command.

// What a line of the hook says it put a job in place of: --from-hook KIND:mark.
const (
	kindTyped   = "command" // the very command the job runs
	kindSwapped = "job"     // another one
)

// Swapped says whether the job of a line with --from-hook said may be another
// command than the one typed: always, unless the hook found otherwise.
func Swapped(said string) bool {
	kind, _, _ := strings.Cut(said, ":")
	return kind != kindTyped
}

// plain is text that every shell reads as the same words: no variable,
// pattern, escape, comment or second command, and nothing that looks like
// another character or like none.
var plain = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+, '"-]*$`)

// program is a plain word that names a program and does nothing else.
var program = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./+-]*$`)

// renamers are the shell's own commands that can make a name start something
// else, or that look for the file they are given in their own way.
var renamers = map[string]bool{
	"alias": true, "unalias": true, "function": true, "functions": true, "autoload": true, "source": true, ".": true, "eval": true,
	"hash": true, "rehash": true, "enable": true, "disable": true, "shopt": true, "setopt": true, "unsetopt": true, "emulate": true, "zmodload": true,
}

// lookupNames are the variables that decide which file a name starts, or what
// is loaded into it.
var lookupNames = regexp.MustCompile(`(^|[^A-Za-z0-9_])(PATH|CDPATH|FPATH|BASH_ENV|LD_[A-Z0-9_]+|DYLD_[A-Z0-9_]+)($|[^A-Za-z0-9_])|(^|[^A-Za-z0-9_./-])(cd|f)?path($|[^A-Za-z0-9_./-])`)

// defines is a function in the making: ls() { ...; }.
var defines = regexp.MustCompile(`\(\s*\)`)

// plainWords are words, of which raw is what was typed, when they mean the
// same to every shell, else nil.
func plainWords(words, raw []string) []string {
	if len(words) == 0 || words[0] != raw[0] || !program.MatchString(raw[0]) || renamers[words[0]] {
		return nil
	}
	for i, r := range raw {
		if !plain.MatchString(r) || i > 0 && strings.HasPrefix(r, "=") { // =ls is a path to zsh
			return nil
		}
	}
	return words
}

// startsPlainly are the words of what the job name of cfg runs, or nil when
// it can't be the same as anything typed.
func startsPlainly(cfg *config.Config, name string) []string {
	j := cfg.Jobs[name]
	if !plain.MatchString(j.Run) || len(j.Env) > 0 {
		return nil
	}
	for n := range cfg.SecretsFor(name) {
		if lookupNames.MatchString(n) {
			return nil
		}
	}
	cmds := parse(j.Run)
	if len(cmds) != 1 {
		return nil
	}
	return plainWords(cmds[0].texts(), cmds[0].typed())
}

// runsTyped says whether r's job runs the very command that c is from its i-th
// word on: the same words, and a first one that starts the same file.
func (r jobRule) runsTyped(c command, i int) bool {
	w, raw := c.texts(), c.typed()
	typed := plainWords(w[i:], raw[i:])
	if typed == nil || !slices.Equal(typed, r.starts) {
		return false
	}
	// command -p ls and exec -a x ls look elsewhere, or start it otherwise.
	if slices.ContainsFunc(w[:i], func(a string) bool { return strings.HasPrefix(a, "-") }) {
		return false
	}
	return keepsNames(c.src)
}

// keepsNames says whether every name on a line starts what it does without
// the line.
func keepsNames(src string) bool {
	if defines.MatchString(src) || lookupNames.MatchString(src) {
		return false
	}
	for _, c := range parse(src) {
		w := c.texts()
		if slices.ContainsFunc(w, lookupNames.MatchString) { // export "PA"TH=x
			return false
		}
		for len(w) > 0 && (keywords[w[0]] || w[0] == "command" || w[0] == "builtin" || strings.HasPrefix(w[0], "-") || assignment.MatchString(w[0])) {
			w = w[1:]
		}
		if len(w) > 0 && (renamers[w[0]] || strings.Contains(w[0], "[") && strings.Contains(w[0], "=")) { // zsh's aliases[ls]=x
			return false
		}
	}
	return true
}
