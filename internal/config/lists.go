package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"takt.now/takt/internal/gitship"
)

// Lists takes the snapshots of a job's repositories under their exclude
// lists. It holds each against the lists that the same clone has elsewhere,
// in another branch or worktree: a list that grew on main names files that
// an older branch would still send.
type Lists struct {
	Used   map[string]bool // the patterns that name a file of any repository taken (gitship.PatternKey)
	taken  []level
	others map[string][]otherList // by repository
}

// otherList is an exclude that another state of a repository has.
type otherList struct {
	where    string
	patterns []string
}

// Take snapshots the repository at root without the files its lists name.
// It refuses when a list of another state of the clone names a file that
// would be sent, in the history that goes along too.
func (s *Lists) Take(root string) (gitship.Excludes, gitship.Snapshot, error) {
	l, err := levels(root)
	if err != nil {
		return nil, gitship.Snapshot{}, err
	}
	ex := excludes(l)
	snap, err := gitship.TakeSnapshot(root, ex)
	if err != nil {
		return nil, gitship.Snapshot{}, err
	}
	if err := s.covered(l, ex, snap.SHA); err != nil {
		return nil, gitship.Snapshot{}, err
	}
	if s.Used == nil {
		s.Used = map[string]bool{}
	}
	for p := range snap.Used {
		s.Used[p] = true
	}
	s.taken = append(s.taken, l[0])
	return ex, snap, nil
}

func (s *Lists) covered(l []level, ex gitship.Excludes, sha string) error {
	others, err := s.elsewhere(l)
	if err != nil || len(others) == 0 {
		return err
	}
	root := l[0].root
	files, err := gitship.Files(root, sha)
	if err != nil {
		return err
	}
	open, err := ex.Uncovered(others, files)
	if err != nil {
		return err
	}
	history := ""
	if len(open) == 0 && len(ex) == 0 && !gitship.Shallow(root) {
		revs := []string{sha}
		if branch, base := gitship.DefaultBranch(root); branch != "" {
			revs = append(revs, base)
		}
		if files, err = gitship.PastFiles(root, revs...); err != nil {
			return err
		}
		if open, err = ex.Uncovered(others, files); err != nil {
			return err
		}
		history = " in the git history"
	}
	if len(open) == 0 {
		return nil
	}
	first := open[0]
	own := l[slices.IndexFunc(l, func(l level) bool { return l.prefix == first.Rule.Prefix })]
	msg := first.Path + history
	if len(open) > 1 {
		msg += fmt.Sprintf(" and %d more", len(open)-1)
	}
	msg += fmt.Sprintf(" would be sent, but must stay on this machine by exclude %q in %s", first.Pattern, first.Rule.File)
	if len(own.patterns) > 0 {
		return fmt.Errorf("%s. Add %q to exclude in %s, or bring in the branch that has it. Only if the project's owner decides that jobs may have it: write %q there instead", msg, first.Pattern, own.file(), "!"+first.Pattern)
	}
	return fmt.Errorf("%s. Bring that exclude into %s. Only if the project's owner decides to end it: remove it from every branch and worktree", msg, own.file())
}

// elsewhere are the lists other states of l's repositories have and l
// doesn't hold already.
func (s *Lists) elsewhere(l []level) (gitship.Excludes, error) {
	var out gitship.Excludes
	for _, l := range l {
		lists, ok := s.others[l.root]
		if !ok {
			var err error
			if lists, err = otherLists(l.root); err != nil {
				return nil, err
			}
			if s.others == nil {
				s.others = map[string][]otherList{}
			}
			s.others[l.root] = lists
		}
		for _, o := range lists {
			r := gitship.ExcludeRule{File: o.where, Prefix: l.prefix}
			more := false
			for _, p := range o.patterns {
				r.Patterns = append(r.Patterns, p)
				if strings.HasPrefix(p, "!") || slices.Contains(l.patterns, p) {
					continue
				}
				more = true
				if pieces := strings.FieldsFunc(p, separates); len(pieces) > 1 {
					r.Patterns = append(r.Patterns, pieces...) // a list without its dashes
				}
			}
			if more {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// otherLists reads every exclude in the clone root belongs to. One that
// can't be read may name anything, so it is an error.
func otherLists(root string) ([]otherList, error) {
	states, err := gitship.States(root, "takt.yml")
	if err != nil {
		return nil, fmt.Errorf("read the takt.yml of the other branches and worktrees of %s: %w", root, err)
	}
	var out []otherList
	for _, st := range states {
		where := "takt.yml of " + st.Where[0]
		if n := len(st.Where) - 1; n > 0 {
			where += fmt.Sprintf(" (and %d more)", n)
		}
		l, err := listIn(st.Data)
		if err != nil {
			return nil, fmt.Errorf("which files must stay on this machine is unknown, as exclude can't be read in the %s: %v. Correct it there, or delete that branch or worktree if nobody needs it", where, err)
		}
		if len(l) > 0 {
			out = append(out, otherList{where, l})
		}
	}
	return out, nil
}

// listIn is the exclude in data, a takt.yml, whatever else is wrong with it.
func listIn(data []byte) ([]string, error) {
	p := &ymlParser{file: "takt.yml"}
	root, err := p.top(data)
	if err != nil {
		if !mentionsExclude.Match(data) {
			err = nil
		}
		return nil, err
	}
	if root == nil {
		return nil, nil
	}
	var out []string
	there := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		if v := root.Content[i+1]; root.Content[i].Value == "exclude" {
			there = true
			l, err := p.list(v, "exclude")
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(l, func(s string) bool { return s != "" && !strings.HasPrefix(s, "!") }) {
				if l, err = p.exclude(v); err != nil {
					return nil, err
				}
				out = append(out, l...)
			}
		}
	}
	if k := excludeKey(root, "", 0); k != nil && !there {
		return nil, p.errf(k, k.Value, "is not where or how Takt reads exclude")
	}
	return out, nil
}

// separates says whether r is what someone may write between two patterns.
func separates(r rune) bool { return r == ',' || unicode.IsSpace(r) }

// Check refuses a list that can't be what was meant, once every repository
// of the job is taken: a pattern can name files of a submodule only.
func (s *Lists) Check() error {
	for _, l := range s.taken {
		if len(l.patterns) == 0 {
			continue
		}
		var unused []string
		hits := false
		for _, p := range l.patterns {
			used := s.Used[gitship.ExcludeRule{File: l.file()}.PatternKey(p)]
			name := strings.TrimSpace(strings.TrimPrefix(p, "!"))
			if !used && strings.ContainsFunc(name, separates) {
				return fmt.Errorf("%s: exclude: %q matches no file and reads like several patterns in one, so what they name would be sent: write one a line, each after \"- \" (for a space or comma in a file's name, write ? in its place)", l.file(), p)
			}
			if !strings.HasPrefix(p, "!") {
				hits = hits || used
				unused = append(unused, p)
			}
		}
		if hits {
			continue
		}
		wrong, err := s.nowhere(l, unused)
		if err != nil {
			return err
		}
		if len(wrong) > 0 {
			return fmt.Errorf("%s: exclude matches no file, so nothing would stay on this machine, and no branch or earlier commit has a file for %q: check the spelling, or remove the key if there is nothing to keep here", l.file(), wrong)
		}
	}
	return nil
}

// nowhere are those of patterns that name no file of l's repository in any
// state: no branch, no commit, none git ignores, and nothing in a submodule
// that isn't sent.
func (s *Lists) nowhere(l level, patterns []string) ([]string, error) {
	subs, err := gitship.SubmodulePaths(l.root)
	if err != nil {
		return nil, err
	}
	subs = slices.DeleteFunc(subs, func(p string) bool {
		dir := filepath.Join(l.root, filepath.FromSlash(p))
		return slices.ContainsFunc(s.taken, func(t level) bool { return t.root == dir })
	})
	patterns = slices.DeleteFunc(slices.Clone(patterns), func(p string) bool {
		return slices.ContainsFunc(subs, func(sub string) bool {
			return strings.HasPrefix(strings.Trim(p, "/")+"/", sub+"/")
		})
	})
	if len(patterns) == 0 {
		return nil, nil
	}
	files, err := gitship.EveryFile(l.root)
	if err != nil {
		return nil, err
	}
	ignored, err := gitship.IgnoredFiles(l.root)
	if err != nil {
		return nil, err
	}
	r := gitship.ExcludeRule{File: l.file(), Patterns: patterns}
	_, used, err := gitship.Excludes{r}.Match(append(files, ignored...))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(patterns, func(p string) bool { return used[r.PatternKey(p)] }), nil
}

// Any says whether a list holds for the repository at root, its own, one
// above it, or one elsewhere in the same clone.
func (s *Lists) Any(root string) (bool, error) {
	l, err := levels(root)
	if err != nil {
		return false, err
	}
	others, err := s.elsewhere(l)
	return len(others) > 0 || len(excludes(l)) > 0, err
}

// Keeps says which of paths (slash-separated, from root's top) a list keeps
// on this machine: root's, one above it, or one elsewhere in the same clone
// that root's doesn't take back.
func (s *Lists) Keeps(root string, paths []string) (map[string]bool, error) {
	l, err := levels(root)
	if err != nil {
		return nil, err
	}
	ex := excludes(l)
	keeps, _, err := ex.Match(paths)
	if err != nil {
		return nil, err
	}
	others, err := s.elsewhere(l)
	if err != nil {
		return nil, err
	}
	open, err := ex.Uncovered(others, paths)
	for _, u := range open {
		keeps[u.Path] = true
	}
	return keeps, err
}
