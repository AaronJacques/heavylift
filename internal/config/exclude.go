package config

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

	"takt.now/takt/internal/gitship"
)

// exclude takes .gitignore patterns, relative to the repository's top. What
// it can't use is an error, never a warning: the file would travel.
func (p *ymlParser) exclude(n *yaml.Node) ([]string, error) {
	const key = "exclude"
	l, err := p.list(n, key)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, p.errf(n, key, "names no file; list what stays on this machine, or remove the key")
	}
	if n.Kind == yaml.SequenceNode {
		for i, item := range n.Content {
			l[i] = quoted(item, l[i])
		}
	} else {
		l[0] = quoted(n, l[0])
	}
	for _, s := range l {
		name := strings.TrimSpace(strings.TrimPrefix(s, "!"))
		parts := strings.Split(name, "/")
		switch {
		case name == "":
			return nil, p.errf(n, key, "has an empty entry (quote a pattern that starts with * or !)")
		case strings.ContainsAny(s, "\\\n\r\x00"):
			return nil, p.errf(n, key, "%q: write folders with /, one pattern an entry", s)
		case strings.HasPrefix(name, "~") || slices.Contains(parts, ".") || slices.Contains(parts, ".."):
			return nil, p.errf(n, key, "%s: give a path from the repository's top, as config/prod.json; another repository needs its own takt.yml", s)
		}
	}
	return l, nil // of ! entries only: Lists.Take knows whether they still take something back
}

// quoted is entry s of n with the spaces around it, if they were written in
// quotes: a file's name can end in one.
func quoted(n *yaml.Node, s string) string {
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		return n.Value
	}
	return s
}

// meantExclude says whether a key Takt doesn't read was meant to be exclude:
// under a job (jobs.test.exclude), one typing error away (exlude), or with
// more to it (excludes, exclude_files, exclusions). Other unknown keys only
// warn, but with this one files would travel. exclusive is a word of its own.
func meantExclude(key string) bool {
	key = strings.TrimRight(key, ". ")
	key = strings.ToLower(key[strings.LastIndex(key, ".")+1:])
	key = strings.Map(func(r rune) rune {
		if r < 'a' || r > 'z' {
			return -1
		}
		return r
	}, key)
	if key == "excl" || key == "exclu" || strings.HasPrefix(key, "exclusion") {
		return true
	}
	for n := 6; n <= 8 && n <= len(key); n++ {
		if oneEdit(key[:n], "exclude") {
			return true
		}
	}
	return false
}

// oneEdit says whether a is b, or b with one letter more, less, other than
// it should be, or two next to one another swapped.
func oneEdit(a, b string) bool {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	a, b = a[i:], b[i:]
	switch len(a) - len(b) {
	case 0:
		return len(a) < 2 || a[1:] == b[1:] || a[0] == b[1] && a[1] == b[0] && a[2:] == b[2:]
	case 1:
		return a[1:] == b
	case -1:
		return a == b[1:]
	}
	return false
}

// entryKey is a key as it may stand in a file nobody can parse: first in a
// line, or after what opens, parts or marks an entry in one.
var entryKey = regexp.MustCompile(`(?m)(?:^|[{\[,?])[ \t]*["']?([\w. -]+?)["']?\s*[:=\]]`)

// entryWord is the word exclude where an entry starts, whatever is missing
// after it, or anywhere with a : or = after it.
var entryWord = regexp.MustCompile(`(?im)(?:^|[{\[,?])[ \t]*(?:-[ \t]+)*["']?exclude|[^\w-]exclude["']?\s*[:=]`)

// mentionsExclude says whether data, which can't be read as YAML or TOML,
// may have a list. It would rather see one too many: what it misses is sent
// without a word. A command with --exclude in it is none, nor is a comment.
func mentionsExclude(data []byte) bool {
	data = plainText(data)
	for _, m := range entryKey.FindAllSubmatch(data, -1) {
		if key := strings.TrimSpace(string(m[1])); !strings.HasPrefix(key, "--") && meantExclude(key) {
			return true
		}
	}
	return entryWord.Match(data)
}

var commentLine = regexp.MustCompile(`(?m)^[ \t]*#.*$`)

// plainText is data for a search: without the mark an editor puts first, the
// zeros of UTF-16 (what PowerShell writes) and the lines that are comments.
func plainText(data []byte) []byte {
	for _, mark := range []string{"\ufeff", "\xff\xfe", "\xfe\xff"} {
		data = bytes.TrimPrefix(data, []byte(mark))
	}
	data = bytes.ReplaceAll(data, []byte{0}, nil)
	data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
	return commentLine.ReplaceAll(data, nil)
}

// excludeKey finds a key in n that is exclude or was meant to be: at the
// top, in windows, in a job, or in what << merges into one of them. in is
// the key n is under.
func excludeKey(n *yaml.Node, in string, depth int) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if depth > 20 { // an anchor inside itself
		return nil
	}
	if n.Kind == yaml.SequenceNode && in == "<<" {
		for _, m := range n.Content {
			if k := excludeKey(m, in, depth+1); k != nil {
				return k
			}
		}
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if in != "jobs" && meantExclude(k.Value) {
			return k
		}
		if in == "jobs" || k.Value == "jobs" || k.Value == "windows" || k.Value == "<<" {
			if found := excludeKey(v, k.Value, depth+1); found != nil {
				return found
			}
		}
	}
	return nil
}

// mergedExclude finds an exclude that << merges in, anywhere below n.
func mergedExclude(n *yaml.Node, depth int) *yaml.Node {
	if n.Kind == yaml.AliasNode || depth > 20 {
		return nil
	}
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 1 && n.Content[i-1].Value == "<<" {
			if k := excludeKey(c, "<<", 0); k != nil {
				return k
			}
		}
		if k := mergedExclude(c, depth+1); k != nil {
			return k
		}
	}
	return nil
}

// hasExclude says whether data, a takt.yml, has a list or may have one.
func hasExclude(data []byte) bool {
	root, err := (&ymlParser{}).top(data)
	if err != nil {
		return mentionsExclude(data)
	}
	return root != nil && excludeKey(root, "", 0) != nil
}

// tomlHasExclude is hasExclude for a takt.toml.
func tomlHasExclude(data []byte) bool {
	md, err := toml.Decode(string(data), &tomlConfig{})
	if err != nil {
		return mentionsExclude(data)
	}
	return slices.ContainsFunc(md.Undecoded(), func(k toml.Key) bool { return meantExclude(k.String()) })
}

// mayList says whether file, which has some mistake, may have a list too, by
// has. Any other mistake is no reason to hold anything back: whoever needs
// the rest of the file reads it, and says so.
func mayList(file string, has func([]byte) bool) bool {
	data, err := os.ReadFile(file)
	return err != nil || has(data)
}

// misnamed refuses a list in a file at root that looks like takt.yml and
// that Takt doesn't read: takt.yaml, .takt.yml, or Takt.yml, which is
// takt.yml on some systems only.
func misnamed(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch name := e.Name(); strings.ToLower(name) {
		case "takt.yml", "takt.yaml", ".takt.yml", ".takt.yaml":
			if name == "takt.yml" {
				continue
			}
			file := filepath.Join(root, name)
			if st, err := os.Stat(file); err != nil || st.IsDir() {
				continue
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if hasExclude(data) {
				return fmt.Errorf("%s: Takt reads takt.yml only, so the files its exclude names would be sent; rename it", file)
			}
		}
	}
	return nil
}

// level is a repository whose exclude holds for another: that one itself,
// or one it is a submodule of, where it sits at prefix.
type level struct {
	root, prefix string
	patterns     []string
}

func (l level) file() string { return filepath.Join(l.root, "takt.yml") }

// levels are the repositories whose lists hold for the one at repoRoot, it
// first. An error means that there may be a list and it can't be known, and
// then nothing of the repository may be sent.
func levels(repoRoot string) ([]level, error) {
	var out []level
	prefix := ""
	for root := repoRoot; ; {
		l := level{root: root, prefix: prefix}
		if err := misnamed(root); err != nil {
			return nil, err
		}
		if there, err := exists(l.file()); err != nil {
			return nil, err
		} else if there {
			if cfg, err := LoadYAML(l.file()); err == nil {
				l.patterns = cfg.Exclude
			} else if mayList(l.file(), hasExclude) {
				return nil, fmt.Errorf("%s: %w", root, err)
			}
		}
		// takt.toml has no exclude, and says so when it is given one.
		if there, err := exists(filepath.Join(root, "takt.toml")); err != nil {
			return nil, err
		} else if there {
			file := filepath.Join(root, "takt.toml")
			if _, err := LoadTOML(file); err != nil && mayList(file, tomlHasExclude) {
				return nil, err
			}
		}
		out = append(out, l)
		super, place, err := gitship.Superproject(root)
		if err != nil {
			return nil, err
		}
		if super == "" {
			return out, excludeBelow(repoRoot, excludes(out))
		}
		prefix = path.Join(place, prefix)
		root = super
	}
}

func excludes(levels []level) gitship.Excludes {
	var ex gitship.Excludes
	for _, l := range levels {
		if len(l.patterns) > 0 {
			ex = append(ex, gitship.ExcludeRule{File: l.file(), Prefix: l.prefix, Patterns: l.patterns})
		}
	}
	return ex
}

// Excludes are the files snapshots of the repository at repoRoot leave out:
// what its top-level takt.yml's exclude names, and that of each repository
// it is a submodule of.
func Excludes(repoRoot string) (gitship.Excludes, error) {
	l, err := levels(repoRoot)
	if err != nil {
		return nil, err
	}
	return excludes(l), nil
}

func exists(file string) (bool, error) {
	_, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// excludeBelow refuses an exclude in a takt.yml below repoRoot's top: a job
// started from the top never reads it, and would send what it names. One
// that ex itself leaves out doesn't count (a vendored project's).
func excludeBelow(repoRoot string, ex gitship.Excludes) error {
	files, err := gitship.FilesBelow(repoRoot, "takt.yml", "takt.toml")
	if err != nil {
		return err
	}
	var found []string
	for _, f := range files {
		p := filepath.Join(repoRoot, filepath.FromSlash(f))
		data, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue // deleted since the last commit
		}
		if err != nil {
			return err
		}
		has := hasExclude
		if strings.EqualFold(filepath.Ext(p), ".toml") {
			has = tomlHasExclude
		}
		if has(data) {
			found = append(found, f)
		}
	}
	if len(found) == 0 {
		return nil
	}
	left, _, err := ex.Match(found)
	if err != nil {
		return err
	}
	for _, f := range found {
		if !left[f] {
			return fmt.Errorf("%s: exclude belongs in the takt.yml at the repository's top, %s, where it holds for every folder", filepath.Join(repoRoot, filepath.FromSlash(f)), repoRoot)
		}
	}
	return nil
}
