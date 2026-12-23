package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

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
	return l, nil
}

// quoted is entry s of n with the spaces around it, if they were written in
// quotes: a file's name can end in one.
func quoted(n *yaml.Node, s string) string {
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		return n.Value
	}
	return s
}

// meantExclude matches a key Takt doesn't read that was meant to be
// exclude: under a job (jobs.test.exclude), or misspelled (excludes, exlude).
// Other unknown keys only warn, but with this one files would travel.
var meantExclude = regexp.MustCompile(`(?i)(^|\.)ex[clu]{2}[a-z]*$`)

// Excludes are the files snapshots of the repository at repoRoot leave out:
// what its top-level takt.yml's exclude names, and that of each repository
// it is a submodule of. An error means the list can't be known, and then
// nothing of the repository may be sent.
func Excludes(repoRoot string) (gitship.Excludes, error) {
	var ex gitship.Excludes
	prefix := ""
	for root := repoRoot; ; {
		file := filepath.Join(root, "takt.yml")
		cfg := &Config{}
		if there, err := exists(file); err != nil {
			return nil, err
		} else if there {
			if cfg, err = LoadYAML(file); err != nil {
				return nil, fmt.Errorf("%s: %w", root, err)
			}
		}
		// takt.toml has no exclude, and says so when it is given one.
		if there, err := exists(filepath.Join(root, "takt.toml")); err != nil {
			return nil, err
		} else if there {
			if _, err := LoadTOML(filepath.Join(root, "takt.toml")); err != nil {
				return nil, err
			}
		}
		if len(cfg.Exclude) > 0 {
			ex = append(ex, gitship.ExcludeRule{File: file, Prefix: prefix, Patterns: cfg.Exclude})
		}
		super, err := gitship.Superproject(root)
		if err != nil {
			return nil, err
		}
		if super == "" {
			return ex, excludeBelow(repoRoot, ex)
		}
		rel, err := filepath.Rel(super, root)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("%s is no folder of %s", root, super)
		}
		prefix = filepath.ToSlash(filepath.Join(rel, filepath.FromSlash(prefix)))
		root = super
	}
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
		if !bytes.Contains(bytes.ToLower(data), []byte("exclu")) {
			continue
		}
		var cfg *Config
		if strings.EqualFold(filepath.Ext(p), ".yml") {
			cfg, err = LoadYAML(p)
		} else {
			cfg, err = LoadTOML(p)
		}
		if err != nil || len(cfg.Exclude) > 0 {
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
