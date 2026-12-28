package gitship

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/filelock"
)

// A key people keep in their checkout may have any name, so no .gitignore
// lists it for sure. Before a snapshot is taken for sending, its new and
// edited files are searched for a private key, in what would travel: their
// blobs, after git's filters.

// newKeys refuses a snapshot that holds a private key which head, the last
// commit ("" for none), doesn't have. env's index holds the snapshot's files,
// without those that ex names.
func newKeys(repoRoot string, env []string, head string, ex Excludes) error {
	var blobs []string
	paths := map[string][]string{} // by blob
	add := func(p, blob string) {
		if strings.Trim(blob, "0") == "" {
			return // deleted
		}
		if paths[blob] == nil {
			blobs = append(blobs, blob)
		}
		paths[blob] = append(paths[blob], p)
	}
	if head == "" {
		files, err := indexEntries(repoRoot, env)
		if err != nil {
			return err
		}
		for _, f := range files {
			add(f.path, f.blob)
		}
	} else if err := streamGitEnv(repoRoot, env, nil, func(r *bufio.Reader) error { return readHistory(r, add) },
		"diff-index", "--cached", "--raw", "-z", "--no-renames", "--no-abbrev", head); err != nil {
		return err
	}
	found := map[string][]dataset.KeySum{} // by blob
	collect := func(blob string, r io.Reader) error {
		b, err := io.ReadAll(r)
		if keys := dataset.PrivateKeys(b); len(keys) > 0 {
			found[blob] = keys
		}
		return err
	}
	small := func(size int64) bool { return size <= dataset.MaxSearched }
	if err := eachBlob(repoRoot, env, blobs, small, collect); err != nil || len(found) == 0 {
		return err
	}

	// Rare enough to look at the last commit only now: a key that it has, in
	// this file or another, travels with every job already.
	inNew := found
	keysOf := func(files []File, err error) (map[dataset.KeySum]bool, error) {
		if err != nil {
			return nil, err
		}
		blobs := map[string]bool{}
		for _, f := range files {
			blobs[f.Blob] = true
		}
		found = map[string][]dataset.KeySum{}
		if err := eachBlob(repoRoot, env, slices.Collect(maps.Keys(blobs)), small, collect); err != nil {
			return nil, err
		}
		keys := map[dataset.KeySum]bool{}
		for _, in := range found {
			for _, k := range in {
				keys[k] = true
			}
		}
		return keys, nil
	}
	known, err := keysOf(keyFiles(repoRoot, head, ex))
	if err != nil {
		return err
	}
	// So will one that a merge under way brings in, for as long as the
	// checkout's own index has it. In whichever file: git may put it in
	// another folder than the commit has it in.
	if coming := bringsIn(repoRoot); len(coming) > 0 {
		staged, err := keysOf(newlyStaged(repoRoot, head, ex))
		if err != nil {
			return err
		}
		for _, c := range coming {
			brings, err := keysOf(keyFiles(repoRoot, c.commit, ex))
			if err != nil {
				return err
			}
			before, err := keysOf(keyFiles(repoRoot, c.parent, ex))
			if err != nil {
				return err
			}
			for k := range brings {
				known[k] = known[k] || staged[k] && !before[k]
			}
		}
	}
	var files []string
	for blob, keys := range inNew {
		if slices.ContainsFunc(keys, func(k dataset.KeySum) bool { return !known[k] }) {
			files = append(files, paths[blob]...)
		}
	}
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	return keysError(files)
}

// newlyStaged are the files in the checkout's own index, but for those that ex
// names, whose content head doesn't have. One in conflict is there up to three
// times.
func newlyStaged(repoRoot, head string, ex Excludes) ([]File, error) {
	had := map[string]bool{}
	if head != "" {
		files, err := Files(repoRoot, head)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			had[f.Blob] = true
		}
	}
	index, err := indexEntries(repoRoot, OwnEnv())
	if err != nil {
		return nil, err
	}
	var files []File
	for _, en := range index {
		if !had[en.blob] {
			files = append(files, File{en.path, en.blob})
		}
	}
	stay, err := ex.names(Paths(files))
	return slices.DeleteFunc(files, func(f File) bool { return stay[f.Path] }), err
}

// change is a commit that comes in, with the one it is a change to: "" for a
// merge, which takes in all that the commit has.
type change struct{ commit, parent string }

// bringsIn are the commits that a merge, a cherry-pick or a rebase under way
// takes in. Git forgets the first two with git reset, but names a rebase's
// commit until it goes on: also after git reset HEAD~1 where it stopped for an
// edit, which is how a key gets out of a commit. So that one counts only while
// nobody but the rebase has moved HEAD.
func bringsIn(repoRoot string) []change {
	var out []change
	for _, c := range comingIn(repoRoot, "MERGE_HEAD") {
		out = append(out, change{commit: c})
	}
	picked := []string{"CHERRY_PICK_HEAD"}
	if rebaseMovedLast(repoRoot) {
		picked = append(picked, "REBASE_HEAD")
	}
	for _, name := range picked {
		for _, c := range comingIn(repoRoot, name) {
			out = append(out, change{c, strings.Join(comingIn(repoRoot, name+"^"), "")})
		}
	}
	return out
}

// rebaseMovedLast says whether a rebase is under way and has stopped after
// whatever moved HEAD last: by what the reflog says of that, or as git wrote
// REBASE_HEAD later. Without a reflog nobody can tell.
func rebaseMovedLast(repoRoot string) bool {
	dir, err := GitDir(repoRoot)
	if err != nil {
		return false
	}
	written := func(name ...string) (at time.Time) {
		if info, err := os.Stat(filepath.Join(append([]string{dir}, name...)...)); err == nil {
			at = info.ModTime()
		}
		return at
	}
	if written("rebase-merge").IsZero() && written("rebase-apply").IsZero() {
		return false
	}
	// git pull --rebase calls its steps "pull --rebase (pick)".
	last, err := outputGitEnv(repoRoot, OwnEnv(), "log", "-g", "-1", "--no-show-signature", "--format=%gs", "HEAD")
	if err == nil && (strings.HasPrefix(last, "rebase") || strings.HasPrefix(last, "pull")) {
		return true
	}
	moved := written("logs", "HEAD")
	return !moved.IsZero() && written("REBASE_HEAD").After(moved)
}

// keyFiles are the files in commit that speak of a private key,
// but for those that ex names: they don't travel.
func keyFiles(repoRoot, commit string, ex Excludes) ([]File, error) {
	if commit == "" {
		return nil, nil
	}
	args := []string{"grep", "--no-recurse-submodules", "--no-color", "-z", "-l", "-a", "-F"}
	for _, w := range dataset.KeyWords() {
		args = append(args, "-e", w)
	}
	out, err := pipeGitEnv(repoRoot, append(OwnEnv(), "GIT_NO_LAZY_FETCH=1"), nil, append(args, commit)...)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // no such file
	} else if err != nil {
		return nil, err
	}
	speaks := map[string]bool{}
	for _, f := range splitZ(out) {
		speaks[strings.TrimPrefix(f, commit+":")] = true
	}
	all, err := Files(repoRoot, commit)
	if err != nil {
		return nil, err
	}
	stay, err := ex.names(slices.DeleteFunc(Paths(all), func(p string) bool { return !speaks[p] }))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(f File) bool { return !speaks[f.Path] || stay[f.Path] }), nil
}

// keysError names the files, never what is in them. An agent acts on it: it
// says first that nothing runs, and offers a commit for a test's key only.
func keysError(files []string) error {
	names := strings.Join(files[:min(len(files), 10)], ", ")
	if n := len(files) - 10; n > 0 {
		names += fmt.Sprintf(" and %d more", n)
	}
	return fmt.Errorf("nothing was sent and no job starts: a private key is in %s, and not in the last commit. "+
		"Never commit a real key: move it out of this checkout, or if git doesn't track the file, add it to .gitignore, then run the same command again. "+
		"A job that needs the key gets it under secrets: in takt.yml. "+
		"Only a key that was made for tests and opens nothing may be committed: Takt sends what is committed", names)
}

// ownObjects is a folder in a repository's object store where git puts what a
// snapshot has it write, so a refused one leaves nothing in the store. No
// other takt touches it while this one holds its lock.
type ownObjects struct {
	env        []string // for git to write there
	dir, store string   // dir is "" where nobody can write
	unlock     func()
}

// ownLock is the file in the folder that is locked for as long as it is used.
const ownLock = "takt.lock"

var tryLock = filelock.TryLock // a test has another takt come first

// newOwnObjects makes one for repoRoot, for git commands with env. It clears
// away those of a takt that was killed.
func newOwnObjects(repoRoot string, env []string) (*ownObjects, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	o := &ownObjects{env: env, store: filepath.FromSlash(strings.TrimRight(out, "\r\n"))}
	// Git gc clears away what is called tmp_, in time.
	name := "tmp_takt_"
	if here := lockScope(); here != "" {
		name += here + "_"
		clearOwnObjects(o.store, name)
	}
	for try := 0; ; try++ {
		if try == 3 {
			name = "tmp_takt_" // no locks here: a name that no takt clears away
		}
		dir, err := os.MkdirTemp(o.store, name)
		if err != nil {
			// A store nobody can write to is fine for a checkout without changes.
			return o, nil
		}
		o.dir = dir
		var ok bool
		if o.unlock, ok = tryLock(filepath.Join(dir, ownLock)); ok || try == 3 {
			break
		}
		o.drop() // another takt took it for an old one
	}
	if err = os.Mkdir(filepath.Join(o.dir, "info"), 0o755); err == nil {
		err = os.WriteFile(filepath.Join(o.dir, "info", "alternates"), []byte(out), 0o644)
	}
	if err != nil {
		o.drop()
		return nil, err
	}
	o.env = append(slices.Clone(env), "GIT_OBJECT_DIRECTORY="+o.dir)
	return o, nil
}

// lockScope names, in a few letters, those who see each other's locks: this
// system on this machine. Others may share the folder, over a network or from
// a container or WSL. It is "" when nobody can tell.
func lockScope() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(host + "\x00" + runtime.GOOS + "\x00" + os.Getenv("WSL_DISTRO_NAME")))
	return hex.EncodeToString(sum[:3])
}

// clearOwnObjects removes the folders in store called name and more whose takt
// is gone: a lock ends with who holds it, however that ended. One without the
// lock's file was made this moment.
func clearOwnObjects(store, name string) {
	dirs, _ := os.ReadDir(store)
	for _, e := range dirs {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), name) {
			continue // takt makes no links: what one leads to is someone else's
		}
		d := filepath.Join(store, e.Name())
		lock := filepath.Join(d, ownLock)
		if _, err := os.Stat(lock); err != nil {
			continue
		}
		if unlock, ok := filelock.TryLock(lock); ok {
			(&ownObjects{dir: d, unlock: unlock}).drop()
		}
	}
}

// forget deletes the files with blobs, which don't travel. A big one may be in
// a pack with others, and stays.
func (o *ownObjects) forget(blobs []string) {
	for _, b := range blobs {
		if o.dir != "" && len(b) > 2 {
			_ = os.Remove(filepath.Join(o.dir, b[:2], b[2:]))
		}
	}
}

// keep moves what git wrote to where it belongs.
func (o *ownObjects) keep() error {
	if o.dir == "" {
		return nil
	}
	return moveObjects(o.dir, o.store)
}

// drop removes the folder, the lock last: what is left of it, should this
// process be killed too, is still known for what it is. The git of a takt that
// was killed may go on writing into it: then the next takt finishes this.
func (o *ownObjects) drop() {
	if o.dir == "" {
		return
	}
	lock := filepath.Join(o.dir, ownLock)
	entries, _ := os.ReadDir(o.dir)
	for _, e := range entries {
		if e.Name() != ownLock {
			_ = os.RemoveAll(filepath.Join(o.dir, e.Name()))
		}
	}
	if left, err := os.ReadDir(o.dir); err != nil || len(left) > 1 {
		o.unlock()
	} else {
		filelock.Remove(lock, o.unlock)
		if err := os.Remove(o.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if f, err := os.OpenFile(lock, os.O_CREATE, 0o644); err == nil { // something came in just now
				_ = f.Close()
			}
		}
	}
	o.dir = ""
}

// moveObjects moves the objects in from, loose or in packs, to store.
func moveObjects(from, store string) error {
	dirs, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		in, to := filepath.Join(from, d.Name()), filepath.Join(store, d.Name())
		if !d.IsDir() || d.Name() == "info" || os.Rename(in, to) == nil {
			continue
		}
		files, err := os.ReadDir(in)
		if err != nil {
			return err
		}
		for _, index := range []bool{false, true} { // last: with it, a pack counts
			for _, f := range files {
				dst := filepath.Join(to, f.Name())
				if (filepath.Ext(dst) == ".idx") != index {
					continue
				}
				if _, err := os.Lstat(dst); err == nil {
					continue // another takt was first: the same name is the same content
				}
				if err := os.Rename(filepath.Join(in, f.Name()), dst); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
