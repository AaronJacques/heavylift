package config

import (
	"fmt"
	"maps"
	"path"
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
	// Preview: nobody sends the snapshots, so nothing of them stays in the
	// repositories' object stores.
	Preview bool
	Used    map[string]bool // the patterns that name a file of any repository taken (gitship.PatternKey)
	// Warnings are the lists elsewhere that nobody can read, a sentence each:
	// they stop nothing, as the others hold, and most often there are none.
	// So is an exclude that has nothing left to take back, and a shallow clone
	// under a list.
	Warnings []string
	taken    []level
	others   map[string][]otherList // by repository
}

// otherList is an exclude that another state of a repository has.
type otherList struct {
	where    string
	patterns []string
	state    gitship.State
	parts    map[string][]string // of a pattern that is several in one
}

// Take snapshots the repository at root without the files its lists name.
// It refuses when a list of another state of the clone names a file that
// would be sent, in the history that goes along too: the snapshot's, and
// that of its Base.
func (s *Lists) Take(root string) (gitship.Excludes, gitship.Snapshot, error) {
	l, err := levels(root)
	if err != nil {
		return nil, gitship.Snapshot{}, err
	}
	ex := excludes(l)
	take := gitship.TakeSnapshot
	if s.Preview {
		take = gitship.PreviewSnapshot
	}
	snap, err := take(root, ex)
	if err != nil {
		return nil, gitship.Snapshot{}, err
	}
	defer snap.Drop()
	if len(ex) > 0 && gitship.Shallow(root) {
		s.warn(fmt.Sprintf("%s is a shallow clone (git clone --depth), so nobody can tell what the files that exclude names held in the commits it lacks. A file with such content is sent under any other name. git fetch --unshallow there gets those commits", root))
	}
	// Before the lists are read: what a fetch brings in between is a newer
	// list then, and never a newer commit.
	if !snap.Alone {
		snap.BaseBranch, snap.Base = gitship.DefaultBranch(root)
	}
	if snap.Back, err = s.covered(l, ex, snap); err != nil {
		return nil, gitship.Snapshot{}, err
	}
	snap.Let = slices.DeleteFunc(snap.Let, func(l gitship.LetGo) bool { return slices.Contains(snap.Back, l.Path) }) // said already
	if s.Used == nil {
		s.Used = map[string]bool{}
	}
	for p := range snap.Used {
		s.Used[p] = true
	}
	s.taken = append(s.taken, l[0])
	return ex, snap, nil
}

// TakenBack is what the submitter and the job's log read of files that go
// along because takt.yml takes back another list's entry with !.
func TakenBack(files []string) string {
	return "takt.yml takes back with ! what exclude in another branch or worktree keeps on the submitting machine, so this is sent: " + strings.Join(files, ", ")
}

// LetGo is what the submitter reads of files that go along because the list
// that names them lets them go again: as intended for a .env.example, and
// maybe not for a file that came back after its entry was written.
func LetGo(files []string) string {
	return "exclude in takt.yml names these files and lets them go again with an entry that starts with !, so they are sent: " + strings.Join(files, ", ")
}

// FirstOf are the first n of files, and how many more there are.
func FirstOf(files []string, n int) []string {
	if len(files) <= n {
		return files
	}
	return append(slices.Clone(files[:n]), fmt.Sprintf("and %d more (takt doctor in the project names them all)", len(files)-n))
}

// covered refuses snap when a list elsewhere keeps one of its files
// here, and names those that l's own lists take back from there.
func (s *Lists) covered(l []level, ex gitship.Excludes, snap gitship.Snapshot) (sent []string, err error) {
	others := s.elsewhere(l)
	for _, l := range l {
		s.onlyBack(l)
	}
	if len(others) == 0 && len(s.others[l[0].root]) == 0 {
		return nil, nil
	}
	files, err := snap.Files()
	if err != nil {
		return nil, err
	}
	open, back, err := ex.Uncovered(others, gitship.Paths(files))
	if err != nil {
		return nil, err
	}
	history := ""
	if len(open) == 0 {
		for _, u := range back {
			sent = append(sent, u.Path)
		}
		more, err := s.renamed(l[0], ex, snap, files, history)
		if err != nil {
			return nil, err
		}
		sent = append(sent, more...)
		slices.Sort(sent)
		sent = slices.Compact(sent)
		if len(others) == 0 || snap.Alone {
			return sent, nil
		}
		// Without a list the history goes along.
		if files, err = snap.PastFiles(); err != nil {
			return nil, err
		}
		if open, _, err = ex.Uncovered(others, gitship.Paths(files)); err != nil {
			return nil, err
		}
		history = " in the git history"
		if len(open) == 0 {
			_, err := s.renamed(l[0], ex, snap, files, history)
			return nil, err
		}
	}
	first := open[0]
	own := l[slices.IndexFunc(l, func(l level) bool { return l.prefix == first.Rule.Prefix })]
	msg := first.Path + history
	if len(open) > 1 {
		msg += fmt.Sprintf(" and %d more", len(open)-1)
	}
	msg += fmt.Sprintf(" would be sent, but must stay on this machine by exclude %q in %s", first.Pattern, first.Rule.File)
	if first.Part {
		return nil, fmt.Errorf("%s, which matches no file there and reads like several patterns in one. Write them there one a line, and bring that exclude into %s", msg, own.file())
	}
	takeBack := "!" + first.Pattern
	switch {
	case len(own.patterns) == 0:
		return nil, fmt.Errorf("%s. Bring that exclude into %s. Only if the project's owner decides to end it: remove it from every branch and worktree, or, for one nobody can change, write %q under exclude there", msg, own.file(), takeBack)
	case slices.Contains(own.patterns, first.Pattern):
		return nil, fmt.Errorf("%s. An entry with ! in %s lets it go, and may be older than that list. Take that entry out, or write %q after it. Only if the project's owner decides that jobs may have the file with what it holds now: write %q as the first entry there", msg, own.file(), "/"+path.Join(first.Rule.Prefix, first.Path), takeBack)
	}
	return nil, fmt.Errorf("%s. Add %q to exclude in %s, or bring in the branch that has it. Only if the project's owner decides that jobs may have it: write %q as the first entry there instead", msg, first.Pattern, own.file(), takeBack)
}

// renamed refuses files of snap that have the content of one that a list
// keeps here in another state of l's repository, where it has another
// name: from before it moved to where the list looks for it. l's own list
// may be that one too. It names those that l's list takes back.
func (s *Lists) renamed(l level, ex gitship.Excludes, snap gitship.Snapshot, files []gitship.File, history string) (sent []string, err error) {
	var lists gitship.Excludes
	var commits []string
	for _, o := range s.others[l.root] {
		lists = append(lists, o.rule(""))
		commits = append(commits, o.state.Commits...)
	}
	slices.Sort(commits)
	same, err := snap.SameContent(slices.Compact(commits), files)
	if err != nil {
		s.warn(fmt.Sprintf("the files that stay on this machine can't be compared with those of other branches, so one that has another name there may be sent: %v", err))
		return nil, nil
	}
	// By what l's list takes back only: that it keeps the other name is no help.
	open, back, err := ex.OnlyBack().Uncovered(lists, slices.Sorted(maps.Keys(same)))
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		first, here := open[0], same[open[0].Path][0]
		// Never to exclude the file here: it may be README.md, and the other one
		// its README.md.orig.
		secret := fmt.Sprintf("take it out of %s, move that file out of this checkout, or give it a name that exclude keeps here", here)
		if history != "" {
			secret = fmt.Sprintf("bring that exclude into %s: no history goes along then", l.file())
		}
		// Whoever does as this says must not send a file of this checkout.
		entry := gitship.LetsGo(first.Path)
		if named, err := gitship.NamesOnDisk(l.root, "", []string{entry}); err != nil {
			return nil, err
		} else if named[entry] {
			if history == "" {
				secret += fmt.Sprintf(". Only if it is no secret, change something in %s, an empty line is enough", here)
			}
			return nil, fmt.Errorf("%s%s has the content of %s, which must stay on this machine by exclude %q in %s. If the content is secret, %s. Write no entry with ! for %s: it would send what is in this checkout now", here, history, first.Path, first.Pattern, first.Rule.File, secret, first.Path)
		}
		return nil, fmt.Errorf("%s%s has the content of %s, which must stay on this machine by exclude %q in %s. If the content is secret, %s. Only if it is no secret, let it go in %s: write %q as the first entry of exclude there, and %q and %q as the last ones", here, history, first.Path, first.Pattern, first.Rule.File, secret, l.file(), "!"+first.Pattern, first.Pattern, entry)
	}
	for _, u := range back {
		sent = append(sent, same[u.Path]...)
	}
	return sent, nil
}

func (s *Lists) warn(w string) {
	if !slices.Contains(s.Warnings, w) {
		s.Warnings = append(s.Warnings, w)
	}
}

// onlyBack warns of a list with nothing but entries that take files back
// when some have nothing to take back. Such a list ends exclude while a
// branch that nobody can change still has it; once this clone lacks that
// branch, the list can go. A shallow clone may just never have had it.
func (s *Lists) onlyBack(l level) {
	if !takesBackOnly(l.patterns) || gitship.Shallow(l.root) {
		return
	}
	idle := slices.DeleteFunc(slices.Clone(l.patterns), func(p string) bool { return s.listed(l.root, p[1:]) })
	const name = " (to keep a file whose name starts with !, write ? in place of the !)"
	switch len(idle) {
	case 0:
	case len(l.patterns):
		s.warn(fmt.Sprintf("%s: exclude only takes files back with !, and no other branch or worktree of this clone lists them, so nothing stays on this machine: remove exclude from it%s", l.file(), name))
	default:
		s.warn(fmt.Sprintf("%s: exclude takes back %q, which no other branch or worktree of this clone lists: remove that%s", l.file(), idle, name))
	}
}

// takesBackOnly says whether list has entries, each with !.
func takesBackOnly(list []string) bool {
	return len(list) > 0 && !slices.ContainsFunc(list, func(p string) bool { return !strings.HasPrefix(p, "!") })
}

// listed says whether another state of the repository at root has pattern p.
func (s *Lists) listed(root, p string) bool {
	return slices.ContainsFunc(s.others[root], func(o otherList) bool { return slices.Contains(o.patterns, p) })
}

// elsewhere are the lists other states of l's repositories have and l
// doesn't hold already.
func (s *Lists) elsewhere(l []level) gitship.Excludes {
	var out gitship.Excludes
	for _, l := range l {
		lists, ok := s.others[l.root]
		if !ok {
			var unread []string
			lists, unread = otherLists(l.root)
			if s.others == nil {
				s.others = map[string][]otherList{}
			}
			s.others[l.root] = lists
			for _, w := range unread {
				s.warn(w)
			}
		}
		for _, o := range lists {
			if holds(l.patterns, o.patterns) {
				continue
			}
			out = append(out, o.rule(l.prefix))
		}
	}
	return out
}

// rule is o for a repository at prefix below the one it is in.
func (o otherList) rule(prefix string) gitship.ExcludeRule {
	r := gitship.ExcludeRule{File: o.where, Prefix: prefix, Meant: map[string]string{}}
	for _, p := range o.patterns {
		r.Patterns = append(r.Patterns, p)
		for _, part := range o.parts[p] {
			r.Patterns = append(r.Patterns, part)
			if !slices.Contains(o.patterns, part) {
				r.Meant[part] = p
			}
		}
	}
	return r
}

// split finds the patterns of o that are a list without its dashes (or with
// commas): with one of those in them, and no file there that they name.
func (o *otherList) split(root string) error {
	for _, p := range o.patterns {
		parts := strings.FieldsFunc(p, separates)
		if len(parts) < 2 || strings.HasPrefix(p, "!") {
			continue
		}
		r := gitship.ExcludeRule{Patterns: []string{p}}
		subs, err := gitship.SubmodulePaths(root) // of what is in there, only the folder is known
		if err != nil {
			return err
		}
		if slices.ContainsFunc(subs, func(sub string) bool { return strings.HasPrefix(strings.Trim(p, "/")+"/", sub+"/") }) {
			continue
		}
		whole, err := o.state.EachFiles(root, func(files []string) (bool, error) {
			_, used, err := gitship.Excludes{r}.Match(files)
			return len(used) > 0, err
		})
		if err != nil {
			return err
		}
		if !whole {
			if o.parts == nil {
				o.parts = map[string][]string{}
			}
			o.parts[p] = parts
		}
	}
	return nil
}

// holds says at a glance that list keeps all that other does: a list that
// takes nothing back, and has every entry of it.
func holds(list, other []string) bool {
	takesBack := func(p string) bool { return strings.HasPrefix(p, "!") }
	return slices.Equal(list, other) || !slices.ContainsFunc(list, takesBack) &&
		!slices.ContainsFunc(other, func(p string) bool { return !takesBack(p) && !slices.Contains(list, p) })
}

// otherLists reads every exclude in the clone root belongs to. unread are
// those it can't, which may name anything.
func otherLists(root string) (out []otherList, unread []string) {
	states, unread, gone := gitship.States(root, "takt.yml")
	broken := false
	const lost = ". If it has an exclude list, that one doesn't hold"
	for i, w := range unread {
		unread[i] = w + lost
	}
	for _, st := range states {
		where := "takt.yml of " + st.Where[0]
		if n := len(st.Where) - 1; n > 0 {
			where += fmt.Sprintf(" (and %d more)", n)
		}
		l, err := listIn(st.Data)
		if err != nil {
			unread = append(unread, fmt.Sprintf("exclude can't be read in the %s: %v. What only that list names is sent", where, err))
			broken = true
			continue
		}
		if len(l) > 0 {
			o := otherList{where: where, patterns: l, state: st}
			if err := o.split(root); err != nil {
				unread = append(unread, fmt.Sprintf("the files of the %s can't be looked through: %v", where, err))
			}
			out = append(out, o)
		}
	}
	// Without any list, a worktree that someone deleted is no news.
	if gone != "" && (broken || len(out) > 0) {
		unread = append(unread, gone+lost)
	}
	return out, unread
}

// listIn is the exclude in data, a takt.yml, whatever else is wrong with it.
func listIn(data []byte) ([]string, error) {
	p := &ymlParser{file: "takt.yml"}
	root, err := p.top(data)
	if err != nil {
		if !mentionsExclude(data) {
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
// of the job is taken: a pattern can name files of a submodule only. Where
// the list may be right and only this checkout lacks the files, it doesn't:
// the job's notes name each pattern without a match anyway.
func (s *Lists) Check() error {
	for _, l := range s.taken {
		var unused, joined []string
		hits := false
		for _, p := range l.patterns {
			used := s.Used[gitship.ExcludeRule{File: l.file()}.PatternKey(p)]
			name, back := strings.CutPrefix(p, "!")
			if !used && strings.ContainsFunc(strings.TrimSpace(name), separates) && !(back && (s.listed(l.root, name) || takesBackOnly(l.patterns))) {
				joined = append(joined, p)
			}
			if !back {
				hits = hits || used
				unused = append(unused, p)
			}
		}
		if wrong, err := nowhere(l, joined); err != nil {
			return err
		} else if len(wrong) > 0 {
			return fmt.Errorf("%s: exclude: %q matches no file and reads like several patterns in one, so what they name would be sent: write one a line, each after \"- \" (for a space or comma in a file's name, write ? in its place)", l.file(), wrong[0])
		}
		if hits || gitship.Shallow(l.root) {
			continue // a shallow clone may lack the commit that has the file
		}
		subs, err := s.leftOut(l)
		if err != nil {
			return err
		}
		// One with a wildcard may be there for files still to come.
		unused = slices.DeleteFunc(unused, func(p string) bool {
			return strings.ContainsAny(p, "*?[") || slices.ContainsFunc(subs, func(sub string) bool {
				return strings.HasPrefix(strings.Trim(p, "/")+"/", sub+"/")
			})
		})
		wrong, err := nowhere(l, unused)
		if err != nil {
			return err
		}
		wrong = slices.DeleteFunc(wrong, func(p string) bool { return gitship.Ignores(l.root, p) })
		if len(wrong) > 0 {
			return fmt.Errorf("%s: exclude matches no file, so nothing would stay on this machine, and no branch, earlier commit or .gitignore has %q: check the spelling (a file that is still to come can go into .gitignore first)", l.file(), wrong)
		}
	}
	return nil
}

// leftOut are the submodules of l's repository that aren't sent, so nobody
// looked into them.
func (s *Lists) leftOut(l level) ([]string, error) {
	subs, err := gitship.SubmodulePaths(l.root)
	return slices.DeleteFunc(subs, func(p string) bool {
		dir := filepath.Join(l.root, filepath.FromSlash(p))
		return slices.ContainsFunc(s.taken, func(t level) bool { return t.root == dir })
	}), err
}

// nowhere are those of patterns that name no file of l's repository in any
// state: no branch, no commit, and none git ignores.
func nowhere(l level, patterns []string) ([]string, error) {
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
	return slices.DeleteFunc(slices.Clone(patterns), func(p string) bool { return used[r.PatternKey(p)] }), nil
}

// Any says whether a list holds for the repository at root, its own, one
// above it, or one elsewhere in the same clone.
func (s *Lists) Any(root string) (bool, error) {
	l, err := levels(root)
	if err != nil {
		return false, err
	}
	return len(s.elsewhere(l)) > 0 || len(excludes(l)) > 0, nil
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
	open, _, err := ex.Uncovered(s.elsewhere(l), paths)
	for _, u := range open {
		keeps[u.Path] = true
	}
	return keeps, err
}
