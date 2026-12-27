package gitship

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/dataset"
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
	found = map[string][]dataset.KeySum{}
	was, err := keyFiles(repoRoot, head, ex)
	if err != nil {
		return err
	}
	if err := eachBlob(repoRoot, env, was, small, collect); err != nil {
		return err
	}
	known := map[dataset.KeySum]bool{}
	for _, keys := range found {
		for _, k := range keys {
			known[k] = true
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

// keyFiles are the blobs of the files in head that speak of a private key,
// but for those that ex names: they don't travel.
func keyFiles(repoRoot, head string, ex Excludes) ([]string, error) {
	if head == "" {
		return nil, nil
	}
	args := []string{"grep", "--no-recurse-submodules", "--no-color", "-z", "-l", "-a", "-F"}
	for _, w := range dataset.KeyWords() {
		args = append(args, "-e", w)
	}
	out, err := pipeGitEnv(repoRoot, append(OwnEnv(), "GIT_NO_LAZY_FETCH=1"), nil, append(args, head)...)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // no such file
	} else if err != nil {
		return nil, err
	}
	speaks := map[string]bool{}
	for _, f := range splitZ(out) {
		speaks[strings.TrimPrefix(f, head+":")] = true
	}
	all, err := Files(repoRoot, head)
	if err != nil {
		return nil, err
	}
	stay, err := ex.names(slices.DeleteFunc(Paths(all), func(p string) bool { return !speaks[p] }))
	if err != nil {
		return nil, err
	}
	var blobs []string
	for _, f := range all {
		if speaks[f.Path] && !stay[f.Path] && !slices.Contains(blobs, f.Blob) {
			blobs = append(blobs, f.Blob)
		}
	}
	return blobs, nil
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

// ownObjects has git put what env's commands write into a folder of its own
// in repoRoot's object store, so a refused snapshot leaves nothing there.
// keep moves it to where it belongs, drop removes the folder. Its name is one
// that git gc clears away, should this process be killed.
func ownObjects(repoRoot string, env []string) (own []string, keep func() error, drop func(), err error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, nil, nil, err
	}
	store := filepath.FromSlash(strings.TrimRight(out, "\r\n"))
	tmp, err := os.MkdirTemp(store, "tmp_takt_")
	if err != nil {
		// A store nobody can write to is fine for a checkout without changes.
		return env, func() error { return nil }, func() {}, nil
	}
	drop = func() { _ = os.RemoveAll(tmp) }
	if err = os.Mkdir(filepath.Join(tmp, "info"), 0o755); err == nil {
		err = os.WriteFile(filepath.Join(tmp, "info", "alternates"), []byte(out), 0o644)
	}
	if err != nil {
		drop()
		return nil, nil, nil, err
	}
	return append(slices.Clone(env), "GIT_OBJECT_DIRECTORY="+tmp), func() error { return moveObjects(tmp, store) }, drop, nil
}

// moveObjects moves the objects in from, loose or in packs, to store.
func moveObjects(from, store string) error {
	dirs, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		in, to := filepath.Join(from, d.Name()), filepath.Join(store, d.Name())
		if d.Name() == "info" || os.Rename(in, to) == nil {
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
