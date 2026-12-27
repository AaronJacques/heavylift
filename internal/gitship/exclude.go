package gitship

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// takt.yml's exclude: names versioned files that never leave the machine a
// job is submitted from. A snapshot under it is a commit with no parent, as
// a history that ever held such a file would carry it, and goes to a store
// of its own (StoreID), apart from snapshots sent before it.

// ExcludeRule is one takt.yml's list, in .gitignore's syntax.
type ExcludeRule struct {
	File     string // the takt.yml, for messages
	Prefix   string // where the repository sits under File's folder, "" for its own
	Patterns []string
	Meant    map[string]string // what a pattern is a part of, for those that aren't in the file like that
}

// Excludes are the rules for one repository: its own takt.yml's, and those
// of each repository it is a submodule of. A file one of them names stays.
type Excludes []ExcludeRule

// fold is a name as the lists compare it: whatever the machine's file system
// says, Prod.json is prod.json, SCHLÜSSEL is schlüssel, and an ü is one
// however it was typed (one character, or a u and two dots).
func fold(s string) string {
	return norm.NFC.String(strings.Map(func(r rune) rune {
		r = unicode.ToLower(r)
		if r < utf8.RuneSelf {
			return r
		}
		first := r
		for o := unicode.SimpleFold(r); o != r; o = unicode.SimpleFold(o) {
			first = min(first, o)
		}
		return unicode.ToLower(first)
	}, norm.NFD.String(s)))
}

// ignoreLines are pattern p as lines of a .gitignore: as it reads there, and
// as the plain name it may be too, so app/[env]/keys.json names that file.
func ignoreLines(p string) []string {
	p = fold(p)
	not := ""
	if strings.HasPrefix(p, "!") {
		not, p = "!", p[1:]
	}
	short := strings.TrimSpace(p)
	first := short
	if strings.HasPrefix(short, "#") || strings.HasPrefix(short, "!") {
		first = `\` + short // a name, neither a comment nor another !
	}
	var out []string
	for _, l := range []string{first, plainName(short), plainName(p)} {
		if !slices.Contains(out, not+l) {
			out = append(out, not+l)
		}
	}
	return out
}

// plainName is name in a .gitignore with nothing in it special.
func plainName(name string) string {
	var b strings.Builder
	text := strings.TrimRight(name, " ")
	for i, r := range text {
		if strings.ContainsRune(`\*?[`, r) || i == 0 && (r == '#' || r == '!') {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String() + strings.Repeat(`\ `, len(name)-len(text))
}

// nameSet holds paths, in an empty repository, for git to hold lists
// against: no .gitignore or setting of the project has a say.
type nameSet struct {
	dir     string
	indexes []string            // files of dir's repository
	paths   map[string][]string // the paths as they were given, by their folded name
}

// names puts paths, which sit under prefix in the repository a list is of,
// into a nameSet in dir.
func names(dir, prefix string, paths []string) (*nameSet, error) {
	n := &nameSet{dir: dir, paths: map[string][]string{}}
	if err := os.MkdirAll(filepath.Join(dir, "repo"), 0o755); err != nil {
		return nil, err
	}
	if err := runGitEnv(filepath.Join(dir, "repo"), n.env(""), "init", "-q", "--template="); err != nil {
		return nil, err
	}
	for _, p := range paths {
		f := fold(path.Join(prefix, p))
		n.paths[f] = append(n.paths[f], p)
	}
	// No index holds both config and config/prod.json (a file that became a
	// folder, or Config beside config/): what is below another of the names
	// goes into the next one.
	var in []*bytes.Buffer
	for f := range n.paths {
		level := 0
		for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
			if _, ok := n.paths[d]; ok {
				level++
			}
		}
		for len(in) <= level {
			in = append(in, &bytes.Buffer{})
		}
		fmt.Fprintf(in[level], "100644 e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 0\t%s\x00", f)
	}
	for i, b := range in {
		index := filepath.Join(dir, fmt.Sprintf("index%d", i))
		if err := inputGitEnv(filepath.Join(dir, "repo"), n.env(index), b, "-c", "core.ignorecase=false", "update-index", "-z", "--index-info"); err != nil {
			return nil, err
		}
		n.indexes = append(n.indexes, index)
	}
	return n, nil
}

func (n *nameSet) env(index string) []string {
	env := append(OwnEnv(), "GIT_DEFAULT_HASH=sha1") // of the blob in names
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
	}
	return env
}

// match says which of n's paths patterns, read as one .gitignore, name.
func (n *nameSet) match(patterns []string) (map[string]bool, error) {
	list := filepath.Join(n.dir, "patterns")
	var b strings.Builder
	for _, p := range patterns {
		for _, l := range ignoreLines(p) {
			b.WriteString(l + "\n")
		}
	}
	if err := os.WriteFile(list, []byte(b.String()), 0o600); err != nil {
		return nil, err
	}
	hit := map[string]bool{}
	for _, index := range n.indexes {
		out, err := outputGitEnv(filepath.Join(n.dir, "repo"), n.env(index), "-c", "core.ignorecase=true", "ls-files", "-z", "--cached", "--ignored", "--exclude-from="+list)
		if err != nil {
			return nil, err
		}
		for _, f := range splitZ(out) {
			for _, p := range n.paths[f] {
				hit[p] = true
			}
		}
	}
	return hit, nil
}

// eachRule calls fn with the names of paths as each rule of e sees them.
func (e Excludes) eachRule(paths []string, fn func(r ExcludeRule, n *nameSet) error) error {
	if len(e) == 0 || len(paths) == 0 {
		return nil
	}
	tmp, err := os.MkdirTemp("", "takt-exclude-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	sets := map[string]*nameSet{}
	for _, r := range e {
		if sets[r.Prefix] == nil {
			if sets[r.Prefix], err = names(filepath.Join(tmp, fmt.Sprint(len(sets))), r.Prefix, paths); err != nil {
				return err
			}
		}
		if err := fn(r, sets[r.Prefix]); err != nil {
			return err
		}
	}
	return nil
}

// Match says which of paths (slash-separated, from the repository's top)
// e keeps out, and which patterns (PatternKey) match any; one that starts
// with ! when what it names is there. Git decides.
func (e Excludes) Match(paths []string) (out map[string]bool, used map[string]bool, err error) {
	out, used = map[string]bool{}, map[string]bool{}
	err = e.eachRule(paths, func(r ExcludeRule, n *nameSet) error {
		hit, err := n.match(r.Patterns)
		if err != nil {
			return err
		}
		maps.Copy(out, hit)
		for _, p := range r.Patterns {
			one, err := n.match([]string{strings.TrimPrefix(p, "!")})
			if err != nil {
				return err
			}
			if len(one) > 0 {
				used[r.PatternKey(p)] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return out, used, nil
}

// Uncovered is a file that a list keeps on this machine and another lets go.
type Uncovered struct {
	Path, Pattern string // Pattern as it is in the file
	Rule          ExcludeRule
	Part          bool // only a part of Pattern names it (ExcludeRule.Meant)
}

// OnlyBack is e without the patterns that keep files here.
func (e Excludes) OnlyBack() Excludes {
	var out Excludes
	for _, r := range e {
		r.Patterns = slices.DeleteFunc(slices.Clone(r.Patterns), func(p string) bool { return !strings.HasPrefix(p, "!") })
		out = append(out, r)
	}
	return out
}

// TakesBack says whether e has pattern p of another list for the same
// repository (prefix) word for word, with a ! before it. Any other pattern
// with ! may be older than p, and was never meant for it.
func (e Excludes) TakesBack(prefix, p string) bool {
	return slices.ContainsFunc(e, func(r ExcludeRule) bool { return r.Prefix == prefix && slices.Contains(r.Patterns, "!"+p) })
}

// Uncovered are the files of paths that a list in others keeps here and e
// doesn't, by their names: those nobody decided about, and those e takes
// back from every list that keeps them.
func (e Excludes) Uncovered(others Excludes, paths []string) (open, back []Uncovered, err error) {
	// All that any of them could name, in one go: most often nothing.
	var all Excludes
	byPrefix := map[string]int{}
	for _, r := range others {
		i, ok := byPrefix[r.Prefix]
		if !ok {
			i = len(all)
			byPrefix[r.Prefix] = i
			all = append(all, ExcludeRule{Prefix: r.Prefix})
		}
		for _, p := range r.Patterns {
			if !strings.HasPrefix(p, "!") && !slices.Contains(all[i].Patterns, p) {
				all[i].Patterns = append(all[i].Patterns, p)
			}
		}
	}
	named, err := all.names(paths)
	if err != nil || len(named) == 0 {
		return nil, nil, err
	}
	kept, err := e.names(slices.Sorted(maps.Keys(named)))
	if err != nil {
		return nil, nil, err
	}
	maps.DeleteFunc(named, func(p string, _ bool) bool { return kept[p] })
	left := slices.Sorted(maps.Keys(named))
	held, freed := map[string]Uncovered{}, map[string]Uncovered{}
	err = others.eachRule(left, func(r ExcludeRule, n *nameSet) error {
		whole := func(p string) string {
			if w, ok := r.Meant[p]; ok {
				return w
			}
			return p
		}
		taken := func(p string) bool { return e.TakesBack(r.Prefix, whole(p)) }
		// look adds the files that patterns name, by those of them that by has.
		look := func(found map[string]Uncovered, patterns []string, by func(p string) bool) error {
			hit, err := n.match(patterns)
			if err != nil || len(hit) == 0 {
				return err
			}
			for _, p := range slices.Backward(patterns) { // the last one decides
				if strings.HasPrefix(p, "!") || !by(p) {
					continue
				}
				one, err := n.match([]string{p})
				if err != nil {
					return err
				}
				for _, f := range left {
					if _, ok := found[f]; one[f] && hit[f] && !ok {
						found[f] = Uncovered{Path: f, Pattern: whole(p), Rule: r, Part: whole(p) != p}
					}
				}
			}
			return nil
		}
		holds := slices.DeleteFunc(slices.Clone(r.Patterns), taken)
		if err := look(held, holds, func(string) bool { return true }); err != nil || len(holds) == len(r.Patterns) {
			return err
		}
		return look(freed, r.Patterns, taken)
	})
	for _, f := range left {
		if u, ok := held[f]; ok {
			open = append(open, u)
		} else if u, ok := freed[f]; ok {
			back = append(back, u)
		}
	}
	return open, back, err
}

// names are those of paths that e keeps out: Match without the patterns.
func (e Excludes) names(paths []string) (map[string]bool, error) {
	out := map[string]bool{}
	err := e.eachRule(paths, func(r ExcludeRule, n *nameSet) error {
		hit, err := n.match(r.Patterns)
		maps.Copy(out, hit)
		return err
	})
	return out, err
}

// PatternKey names pattern p of r's list, the same from any repository.
func (r ExcludeRule) PatternKey(p string) string { return r.File + "\x00" + p }

// Unused names the patterns of the repository's own list that match no
// file, by Match's used: most likely misspelled. A list above it may name
// files elsewhere.
func (e Excludes) Unused(used map[string]bool) []string {
	var out []string
	for _, r := range e {
		for _, p := range r.Patterns {
			if r.Prefix == "" && !strings.HasPrefix(p, "!") && !used[r.PatternKey(p)] {
				out = append(out, fmt.Sprintf("%q in %s", p, filepath.Join(filepath.Base(filepath.Dir(r.File)), filepath.Base(r.File))))
			}
		}
	}
	return out
}

// StoreID is the store of repoID's snapshots under e: another list is
// another store, so none holds what a later list keeps out.
func (e Excludes) StoreID(repoID string) string {
	if len(e) == 0 {
		return repoID
	}
	h := sha256.New()
	for _, r := range e {
		fmt.Fprintf(h, "%q %q\n", r.Prefix, r.Patterns)
	}
	return storeBase(repoID) + "-x" + hex.EncodeToString(h.Sum(nil))[:8]
}

// storeBase is repoID as the stores under exclude have it in their names:
// itself, unless a long folder name leaves no room for their ending.
func storeBase(repoID string) string {
	if ValidRepoID.MatchString(repoID + "-x00000000") {
		return repoID
	}
	sum := sha256.Sum256([]byte(repoID))
	return "repo-" + hex.EncodeToString(sum[:16])
}

var filteredStore = regexp.MustCompile(`^(.+)-x[0-9a-f]{8}$`)

// CheckStore is asked before a snapshot goes into the store repoID in dir.
// Once a repository sent one under exclude (ClaimStore), one without it is
// refused: it comes from a branch whose takt.yml has no exclude, or from an
// older takt.
func CheckStore(dir, repoID string) error {
	mark, filtered := excludeMark(dir, repoID)
	if filtered {
		return nil
	}
	if _, err := os.Stat(mark); err == nil {
		return fmt.Errorf("snapshots of %s leave files out (exclude in its takt.yml), and this one doesn't, so it was not taken: this branch's takt.yml has no exclude, or this takt is too old to know it. Bring exclude into the branch, or update takt and restart the agents. To send the whole project again, delete %s on the coordinator", repoID, mark)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ClaimStore is CheckStore for a snapshot that has arrived: one under
// exclude makes the repository one that sends no other.
func ClaimStore(dir, repoID string) error {
	if mark, filtered := excludeMark(dir, repoID); filtered {
		return os.WriteFile(mark, nil, 0o644)
	}
	return CheckStore(dir, repoID)
}

// excludeMark is the file in dir that says repoID's repository sends
// snapshots under exclude, and whether repoID is a store of those.
func excludeMark(dir, repoID string) (mark string, filtered bool) {
	base := storeBase(repoID)
	if m := filteredStore.FindStringSubmatch(repoID); m != nil {
		base, filtered = m[1], true
	}
	return filepath.Join(dir, base+".exclude"), filtered
}

// Filtered says whether repoID is a store of snapshots under exclude.
func Filtered(repoID string) bool { return filteredStore.MatchString(repoID) }

// OtherStores are the stores in dir of repoID's repository under another
// exclude list or none: they may hold what the list now keeps out. None
// when repoID's own snapshots are of the whole project.
func OtherStores(dir, repoID string) []string {
	m := filteredStore.FindStringSubmatch(repoID)
	if m == nil {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".git")
		if !ok || !e.IsDir() || id == repoID {
			continue
		}
		base := storeBase(id)
		if f := filteredStore.FindStringSubmatch(id); f != nil {
			base = f[1]
		}
		if base == m[1] {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// OldCopyLine is what a job's log says of one of OtherStores on machine:
// Takt leaves it, as a running job may borrow its objects, so it says how
// to remove it, with what else goes (paths).
func OldCopyLine(machine, store string, paths ...string) string {
	return oldCopyLine(runtime.GOOS == "windows", machine, store, paths...)
}

func oldCopyLine(windows bool, machine, store string, paths ...string) string {
	rm, sep, apostrophe := "rm -rf ", " ", `'\''`
	if windows {
		rm, sep, apostrophe = "Remove-Item -Recurse -Force ", ", ", "''"
	}
	var quoted []string
	for _, p := range append([]string{store}, paths...) {
		quoted = append(quoted, "'"+strings.ReplaceAll(p, "'", apostrophe)+"'")
	}
	return fmt.Sprintf("%s still holds this project as it was sent under another exclude list or none: %s. When none of its jobs run: %s%s", machine, store, rm, strings.Join(quoted, sep))
}

// Snapshot is a commit of repoRoot's working tree (SnapshotCommit) without
// the files e names. Left are those, from the repository's top.
type Snapshot struct {
	SHA  string
	Left []string
	Used map[string]bool // the patterns that matched a file (PatternKey)
	Back []string        // the files in it that a list elsewhere keeps and its own takes back (config.Lists.Take)
	Let  []LetGo         // the files in it that its own list names, and lets go with a later entry
	// Alone says it has no parent, so no history goes along: under rules, and
	// in a shallow clone.
	Alone bool
	// Base is the default branch's commit, BaseBranch its name, "" for none:
	// what may be sent beside the snapshot. Whoever sends it sends this one.
	// The branch itself can move on while the snapshot is on its way, to a
	// commit that no list was held against.
	Base, BaseBranch string

	leftBlobs []string // what only the files in Left hold
	root      string
	env       []string    // for git to find the snapshot
	own       *ownObjects // where a preview is, until Drop
}

// Drop removes what git wrote for a preview (PreviewSnapshot). A snapshot
// that was taken stays.
func (s Snapshot) Drop() {
	if s.own != nil {
		s.own.drop()
	}
}

type indexEntry struct{ mode, blob, path string }

func indexEntries(repoRoot string, env []string) ([]indexEntry, error) {
	out, err := outputGitEnv(repoRoot, env, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	var list []indexEntry
	for _, l := range splitZ(out) {
		meta, p, ok := strings.Cut(l, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-files --stage: %q", l)
		}
		if f[0] != "160000" { // a submodule's commit id says nothing; its files ship on their own
			list = append(list, indexEntry{f[0], f[1], p})
		}
	}
	return list, nil
}

// Empty files are all the same blob and hide nothing.
var emptyBlobs = map[string]bool{
	"e69de29bb2d1d6434b8b29ae775ad8c2e48c5391":                         true,
	"473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813": true, // in a SHA-256 repository
}

// drop takes the files e names out of the index in env, which holds
// repoRoot's working tree. head are the files of the last commit.
func (e Excludes) drop(repoRoot string, env []string, head []indexEntry) (Snapshot, error) {
	entries, err := indexEntries(repoRoot, env)
	if err != nil {
		return Snapshot{}, err
	}
	now := map[string]bool{}
	var paths []string
	for _, en := range entries {
		now[en.path] = true
		paths = append(paths, en.path)
	}
	hit, used, err := e.Match(paths)
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{Used: used}
	// What the last commit had and the working tree doesn't: deleted, or
	// renamed. On its own, as a file may be a folder now.
	var gone []string
	for _, en := range head {
		if !now[en.path] {
			gone = append(gone, en.path)
		}
	}
	if len(gone) > 0 {
		was, _, err := e.Match(gone)
		if err != nil {
			return Snapshot{}, err
		}
		maps.Copy(hit, was)
	}
	if s.Let, err = e.letGo(slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return hit[p] })); err != nil {
		return Snapshot{}, err
	}
	// What must not travel, by blob: the files as they are, and as the last
	// commit had them.
	goes := map[string]bool{}
	for _, en := range entries {
		goes[en.blob] = goes[en.blob] || !hit[en.path]
	}
	held := func(entries []indexEntry) (map[string][]string, error) {
		m := map[string][]string{}
		for _, en := range entries {
			if hit[en.path] && goes[en.blob] && !emptyBlobs[en.blob] {
				m[en.blob] = append(m[en.blob], en.path)
			}
		}
		return m, dropStandIns(repoRoot, env, m)
	}
	content, err := held(entries)
	if err != nil {
		return Snapshot{}, err
	}
	last, err := held(head)
	if err != nil {
		return Snapshot{}, err
	}
	// And as any other commit had them.
	past, err := e.pastContent(repoRoot, env, hit, entries)
	if err != nil {
		return Snapshot{}, err
	}
	// The same content under a name the list doesn't have (a copy, or a
	// file renamed since) would travel all the same.
	var in bytes.Buffer
	var twins []twin
	for _, en := range entries {
		if hit[en.path] {
			s.Left = append(s.Left, en.path)
			in.WriteString(en.path + "\x00")
			continue
		}
		var seen []string
		for _, from := range []struct {
			held map[string][]string
			when string
		}{{content, ""}, {last, "the last commit"}, {past, "another commit of this clone"}} {
			for _, p := range from.held[en.blob] {
				if !slices.Contains(seen, p) {
					seen = append(seen, p)
					twins = append(twins, twin{goes: en.path, stays: p, when: from.when})
				}
			}
		}
	}
	ignored, err := e.ignoredTwins(repoRoot, env, hit, entries)
	if err != nil {
		return Snapshot{}, err
	}
	if err := e.refuse(repoRoot, append(ignored, twins...)); err != nil {
		return Snapshot{}, err
	}
	for _, en := range entries {
		if !goes[en.blob] {
			s.leftBlobs = append(s.leftBlobs, en.blob)
		}
	}
	if len(s.Left) == 0 {
		return s, nil
	}
	if err := inputGitEnv(repoRoot, env, &in, "update-index", "-z", "--force-remove", "--stdin"); err != nil {
		return Snapshot{}, err
	}
	// Never trust the removal: look again.
	left, err := indexEntries(repoRoot, env)
	if err != nil {
		return Snapshot{}, err
	}
	for _, en := range left {
		if hit[en.path] {
			return Snapshot{}, fmt.Errorf("%s is still in the snapshot", en.path)
		}
	}
	return s, nil
}

// mayName are those of paths that e could name, at a glance: they have the
// longest part of one of its patterns in them that is no wildcard. Git takes a
// while to decide about all that a project ignores.
func (e Excludes) mayName(paths []string) []string {
	prefixes, parts := []string{}, []string{}
	for _, r := range e {
		if !slices.Contains(prefixes, r.Prefix) {
			prefixes = append(prefixes, r.Prefix)
		}
		for _, p := range r.Patterns {
			if strings.HasPrefix(p, "!") {
				continue
			}
			if open, end := strings.Index(p, "["), strings.LastIndex(p, "]"); open >= 0 {
				p = p[:open] + "*" + p[max(open, end)+1:] // what is between matches one character, or itself
			}
			longest := ""
			for _, part := range strings.FieldsFunc(fold(p), func(r rune) bool { return strings.ContainsRune(`/*?\ `, r) }) {
				if len(part) > len(longest) {
					longest = part
				}
			}
			parts = append(parts, longest)
		}
	}
	return slices.DeleteFunc(paths, func(p string) bool {
		return !slices.ContainsFunc(prefixes, func(prefix string) bool {
			name := path.Join(prefix, p)
			if strings.ContainsFunc(name, func(r rune) bool { return r >= utf8.RuneSelf }) {
				name = fold(name)
			} else {
				name = strings.ToLower(name)
			}
			return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(name, part) })
		})
	})
}

// ignoredTwins are the files that travel with the content of one that e names
// and git ignores. Git has no blob of those, so it compares the files on disk,
// and reads only what is of one size and begins alike: a list may name a
// folder with more data than anyone wants to read. With 178,000 ignored files,
// 14 GB of them on the list, it takes some 0.3 s.
func (e Excludes) ignoredTwins(repoRoot string, env []string, hit map[string]bool, entries []indexEntry) ([]twin, error) {
	out, err := outputGitEnv(repoRoot, env, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	paths := e.mayName(splitZ(out))
	if len(paths) == 0 {
		return nil, nil
	}
	at := func(p string) string { return filepath.Join(repoRoot, filepath.FromSlash(p)) }
	bySize := map[int64][]string{}
	for _, en := range entries {
		if info, err := os.Lstat(at(en.path)); !hit[en.path] && err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			bySize[info.Size()] = append(bySize[info.Size()], en.path)
		}
	}
	sizes := map[string]int64{}
	paths = slices.DeleteFunc(paths, func(p string) bool {
		info, err := os.Stat(at(p))
		if err != nil || !info.Mode().IsRegular() || bySize[info.Size()] == nil {
			return true
		}
		sizes[p] = info.Size()
		return false
	})
	kept, err := e.names(paths)
	if err != nil {
		return nil, err
	}
	// sum is that of a file's first bytes, "" for {} and the like.
	sum := func(p string, limit int64) (string, error) {
		f, err := os.Open(at(p))
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil // gone since
		} else if err != nil {
			return "", fmt.Errorf("nobody can tell whether a file that is sent is a copy of one that exclude names: %w", err)
		}
		defer f.Close()
		return ContentSum(io.LimitReader(f, limit))
	}
	const start = 4 << 10
	byStart := map[int64]map[string][]string{} // of the files of a size
	whole := map[string]string{}
	var twins []twin
	for _, stays := range slices.Sorted(maps.Keys(kept)) {
		size := sizes[stays]
		if byStart[size] == nil {
			byStart[size] = map[string][]string{}
			for _, p := range bySize[size] {
				s, err := sum(p, start)
				if err != nil {
					return nil, err
				}
				byStart[size][s] = append(byStart[size][s], p)
			}
		}
		begins, err := sum(stays, start)
		if err != nil {
			return nil, err
		}
		alike := byStart[size][begins]
		if begins == "" || len(alike) == 0 {
			continue
		}
		is, err := sum(stays, size)
		if err != nil {
			return nil, err
		}
		for _, p := range alike {
			if whole[p] == "" {
				if whole[p], err = sum(p, size); err != nil {
					return nil, err
				}
			}
			if is != "" && whole[p] == is {
				twins = append(twins, twin{goes: p, stays: stays})
			}
		}
	}
	return twins, nil
}

// pastContent are the contents of files that travel which one that e names
// held in any commit of the clone (everyCommit): by blob, the names it was
// under. env's object store has what travels. A file of the list may have been
// anywhere, in any case, so it looks through all of the history: 1.2 s for
// 50,000 commits, a third of them merges, and 3 s on a busy machine.
func (e Excludes) pastContent(repoRoot string, env []string, hit map[string]bool, entries []indexEntry) (map[string][]string, error) {
	goes, here := map[string]bool{}, map[string]bool{}
	for _, en := range entries {
		here[en.path] = true
		if !hit[en.path] && !emptyBlobs[en.blob] {
			goes[en.blob] = true
		}
	}
	if len(goes) == 0 {
		return nil, nil
	}
	env = append(slices.Clone(env), "GIT_NO_LAZY_FETCH=1")
	was := map[string][]string{} // the blobs that go, by a name they were under
	err := history(repoRoot, env, everyCommit(repoRoot), func(p, blob string) {
		if goes[blob] && (hit[p] || !here[p]) && !slices.Contains(was[p], blob) {
			was[p] = append(was[p], blob)
		}
	})
	if err != nil {
		return nil, notCompared(repoRoot, err)
	}
	kept, err := e.names(slices.Sorted(maps.Keys(was)))
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, p := range slices.Sorted(maps.Keys(kept)) {
		for _, blob := range was[p] {
			out[blob] = append(out[blob], p)
		}
	}
	return out, dropStandIns(repoRoot, env, out)
}

// notCompared is err from the history of repoRoot, some of which can't be
// read: nobody knows then what an excluded file held.
func notCompared(repoRoot string, err error) error {
	err = fmt.Errorf("what is sent can't be compared with what excluded files held in the commits of %s: %w", repoRoot, err)
	if _, perr := outputGitEnv(repoRoot, OwnEnv(), "config", "--get-regexp", `^remote\..*\.promisor$`); perr == nil {
		err = fmt.Errorf("%w. This clone left the folders of earlier commits on its server (git clone --filter=tree:0), and Takt fetches nothing for you. Run git fetch --refetch --filter=blob:none once: that gets the folders, not the files", err)
	}
	return err
}

// LetGo is a file that a list names and lets go with a later entry.
type LetGo struct{ Path, Entry string }

// letGo finds the files among paths, which travel, that e would keep here but
// for an entry of its own that starts with !.
func (e Excludes) letGo(paths []string) ([]LetGo, error) {
	back := func(p string) bool { return strings.HasPrefix(p, "!") }
	if !slices.ContainsFunc(e, func(r ExcludeRule) bool { return slices.ContainsFunc(r.Patterns, back) }) {
		return nil, nil
	}
	by := map[string]string{}
	err := e.eachRule(paths, func(r ExcludeRule, n *nameSet) error {
		named, err := n.match(slices.DeleteFunc(slices.Clone(r.Patterns), back))
		if err != nil {
			return err
		}
		for _, p := range slices.Backward(r.Patterns) { // the last one decides
			if !back(p) || len(named) == 0 {
				continue
			}
			one, err := n.match([]string{p[1:]})
			if err != nil {
				return err
			}
			for f := range one {
				if named[f] {
					delete(named, f)
					by[f] = p
				}
			}
		}
		return nil
	})
	var out []LetGo
	for _, f := range slices.Sorted(maps.Keys(by)) {
		out = append(out, LetGo{f, by[f]})
	}
	return out, err
}

// twin is a file that would travel with the content of one that stays.
type twin struct {
	goes, stays string
	when        string // the commit in which the other one had it, "" for now
	by          ExcludeRule
	pattern     string // of by, that keeps the other one here
	here        bool   // an entry for the other one would name a file of the checkout
}

// entry is the one that lets go what the file that stays held.
func (t twin) entry() string { return LetsGo(path.Join(t.by.Prefix, t.stays)) }

// refuse is the error for those of twins that no entry of e lets go, nil when
// there are none: an entry that is ! and the very path of the file that stays,
// after the one that keeps it, says that what it once held is no secret. What
// it holds now goes by no entry. For .gitignore, such an entry does nothing
// below an excluded folder.
func (e Excludes) refuse(repoRoot string, twins []twin) error {
	if len(twins) == 0 {
		return nil
	}
	var stay []string
	for _, t := range twins {
		if !slices.Contains(stay, t.stays) {
			stay = append(stay, t.stays)
		}
	}
	type keeper struct {
		by      ExcludeRule
		pattern string
	}
	now, once := map[string]keeper{}, map[string]keeper{} // who keeps what a file holds, and what it held
	err := e.eachRule(stay, func(r ExcludeRule, n *nameSet) error {
		hit, err := n.match(r.Patterns)
		if err != nil {
			return err
		}
		let := map[string]bool{}
		for _, p := range slices.Backward(r.Patterns) { // the last one decides
			if len(hit) == 0 {
				break
			}
			if name, back := strings.CutPrefix(p, "!"); back {
				for f := range hit {
					let[f] = let[f] || fold(strings.TrimPrefix(name, "/")) == fold(path.Join(r.Prefix, f))
				}
				continue
			}
			one, err := n.match([]string{p})
			if err != nil {
				return err
			}
			for f := range hit {
				if !one[f] {
					continue
				}
				delete(hit, f)
				if _, ok := now[f]; !ok {
					now[f] = keeper{r, p}
				}
				if _, ok := once[f]; !ok && !let[f] {
					once[f] = keeper{r, p}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var left []twin
	for _, t := range twins {
		from := now
		if t.when != "" {
			from = once
		}
		if k, ok := from[t.stays]; ok {
			t.by, t.pattern = k.by, k.pattern
			left = append(left, t)
		}
	}
	if len(left) == 0 {
		return nil
	}
	entries := map[string][]string{} // by prefix
	for _, t := range left {
		if t.when != "" {
			entries[t.by.Prefix] = append(entries[t.by.Prefix], t.entry())
		}
	}
	for prefix, all := range entries {
		here, err := NamesOnDisk(repoRoot, prefix, all)
		if err != nil {
			return err
		}
		for i, t := range left {
			left[i].here = left[i].here || t.by.Prefix == prefix && here[t.entry()]
		}
	}
	return twinsError(left)
}

// NamesOnDisk says which of entries (LetsGo) name a file that is in repoRoot
// now, git's or not: not only the one meant, when a name reads as a pattern
// too or is a folder's by now. prefix is where repoRoot is for the entries.
func NamesOnDisk(repoRoot, prefix string, entries []string) (map[string]bool, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	files, err := FilesOnDisk(repoRoot)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	err = Excludes{{Prefix: prefix}}.eachRule(files, func(_ ExcludeRule, n *nameSet) error {
		there := func(patterns []string) (bool, error) {
			hit, err := n.match(patterns)
			for f := range hit {
				// Git's index has files that were deleted since.
				if _, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(f))); err == nil {
					return true, nil
				}
			}
			return false, err
		}
		var all []string
		for _, e := range entries {
			all = append(all, strings.TrimPrefix(e, "!"))
		}
		if any, err := there(all); err != nil || !any { // most often
			return err
		}
		for i, e := range entries {
			if _, ok := names[e]; ok {
				continue
			}
			if names[e], err = there(all[i : i+1]); err != nil {
				return err
			}
		}
		return nil
	})
	return names, err
}

// twinsError names the files and the ways out. It never says to exclude the
// file that travels: that may be README.md, and what stays its README.md.orig.
// It offers an entry only when that names no file of the checkout: whoever
// does as it says must not send one. Twins with another way out wait until
// these are gone.
func twinsError(twins []twin) error {
	is := func(kind int) func(t twin) bool {
		return func(t twin) bool {
			return kind == 0 && t.when == "" || kind == 1 && t.when != "" && t.here || kind == 2
		}
	}
	kind := 0
	for !slices.ContainsFunc(twins, is(kind)) {
		kind++
	}
	twins = slices.DeleteFunc(twins, func(t twin) bool { return !is(kind)(t) })
	first := twins[0]
	had := "has the content of " + first.stays
	if first.when != "" {
		had = "has the content that " + first.stays + " had in " + first.when
	}
	var more, back []string
	for i, t := range twins {
		if t.by.File != first.by.File || len(more) == 10 {
			continue
		}
		if i > 0 {
			more = append(more, fmt.Sprintf("%s (%s)", t.goes, t.stays))
		}
		if b := fmt.Sprintf("%q", t.entry()); !slices.Contains(back, b) {
			back = append(back, b)
		}
	}
	also := ""
	if len(twins) > 1 {
		if rest := len(twins) - 1 - len(more); rest > 0 {
			more = append(more, fmt.Sprintf("and %d more", rest))
		}
		also = " The same goes for " + strings.Join(more, ", ") + "."
	}
	keep := fmt.Sprintf("take it out of %s, move %[1]s out of this checkout, or give it a name that exclude keeps here", first.goes)
	noEntry := fmt.Sprintf("Write no entry with ! for %s: it would send what is in this checkout now", first.stays)
	var do string
	switch kind {
	case 0:
		do = fmt.Sprintf("Take that content out of %s, move %[1]s out of this checkout, or give it a name that exclude keeps here. %s", first.goes, noEntry)
	case 1:
		do = fmt.Sprintf("If that content is secret, %s. Only if it is no secret, change something in %s, an empty line is enough. %s", keep, first.goes, noEntry)
	default:
		do = fmt.Sprintf("If the content is secret, %s. Only if it is no secret, add %s at the end of exclude in %s", keep, strings.Join(back, ", "), first.by.File)
	}
	return fmt.Errorf("%s %s, and exclude (%q in %s) keeps that file on this machine.%s %s", first.goes, had, first.pattern, first.by.File, also, do)
}

// LetsGo is the entry that says what the file at p, from the repository's
// top, held is no secret. It lets the file itself go too, should there be one
// again. The / keeps it from naming others below.
func LetsGo(p string) string {
	if strings.Contains(p, "/") {
		return "!" + p
	}
	return "!/" + p
}

func splitZ(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == 0 })
}

// FilesBelow lists the files with one of names in the folders below
// repoRoot's top that a snapshot takes in: versioned ones, and new ones git
// doesn't ignore.
func FilesBelow(repoRoot string, names ...string) ([]string, error) {
	args := []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard", "--"}
	for _, n := range names {
		args = append(args, ":(glob,icase)*/**/"+n)
	}
	out, err := outputGitEnv(repoRoot, OwnEnv(), args...)
	return splitZ(out), err
}
