// Package dataset keeps data folders the same on two machines: folders git
// ignores, declared in takt.yml, that a job needs beside its code. It lists,
// checks and hashes one where it is written, names it by what is in it, and
// stores it on a worker, where a file already there is never sent again.
//
// It knows nothing of jobs, the coordinator or the worker's calls.
package dataset

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The most files, and the longest manifest, a data set may have; tests
// change them.
var (
	maxFiles    = 500_000
	maxManifest = 64 << 20
)

// midScan is told of a file before it is looked at; tests set it.
var midScan func(p string)

// Listing is a data folder's files as they were found, not yet read.
type Listing struct {
	// Notes are things worth a line to the person that stop nothing.
	Notes   []string
	root    string // the project's folder
	folder  string // the data folder's path in it, slash-separated
	entries []entry
	bytes   int64
}

type entry struct {
	path  string // from the data folder, slash-separated
	stamp stamp
}

func (l *Listing) Files() int   { return len(l.entries) }
func (l *Listing) Bytes() int64 { return l.bytes }

// Paths are its files, slash-separated from the project's folder.
func (l *Listing) Paths() []string {
	out := make([]string, len(l.entries))
	for i, e := range l.entries {
		out[i] = l.folder + "/" + e.path
	}
	return out
}

// skipped are files desktops leave in every folder they show.
func skipped(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._") || strings.EqualFold(name, "Thumbs.db") || strings.EqualFold(name, "desktop.ini")
}

// Scan lists the data folder at the slash-separated path folder in root. It
// follows no link, reads only what is named like a key but may be none, and
// refuses a folder that can't travel whole or that holds keys or passwords,
// as far as names tell: Hash looks into the files. What goes while it lists is
// left out: Hash looks again whether the folder is still what was listed.
func Scan(root, folder string) (*Listing, error) {
	if !ValidPath(folder) {
		return nil, fmt.Errorf("%q is not a folder inside the project", folder)
	}
	top, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer top.Close()
	at := ""
	for name := range strings.SplitSeq(folder, "/") {
		at = path.Join(at, name)
		if isSecretDir(name) {
			return nil, secretsError(folder, []finding{{path: at + "/"}})
		}
		info, err := top.Lstat(filepath.FromSlash(at))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s doesn't exist: %w", folder, fs.ErrNotExist)
		case err != nil:
			return nil, err
		case info.Mode().IsRegular():
			return nil, fmt.Errorf("%s is a file, not a folder", at)
		case !info.IsDir():
			return nil, specialError(at, info.Mode())
		}
		if there := otherCase(top, at); there != "" {
			return nil, fmt.Errorf("%s is called %s on this disk: write it so in takt.yml, as git and other machines tell the two apart", at, there)
		}
	}
	dir, err := top.OpenRoot(filepath.FromSlash(folder))
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	l := &Listing{root: root, folder: folder}
	var secret []finding
	var accents []string
	manifest := len(manifestHeader)
	err = fs.WalkDir(dir.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p != "." {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path.Join(folder, p), err)
		}
		if p == "." {
			return nil
		}
		name, full := d.Name(), folder+"/"+p
		if why := nameProblem(name); why != "" {
			return fmt.Errorf("%q can't travel: its name %s", full, why)
		}
		if d.IsDir() {
			if isSecretDir(name) {
				secret = append(secret, finding{path: full + "/"})
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return specialError(full, d.Type())
		}
		if skipped(name) {
			return nil
		}
		isSecret, maybe := isSecretName(name)
		if maybe {
			if isSecret, err = holdsPrivateKey(dir, filepath.FromSlash(p)); errors.Is(err, fs.ErrNotExist) {
				return nil
			} else if err != nil {
				return fmt.Errorf("%s: %w", full, err)
			}
		}
		if isSecret {
			secret = append(secret, finding{full, maybe})
			return nil
		}
		if !ValidPath(p) {
			return fmt.Errorf("%q can't travel: its name is one git keeps for itself", full)
		}
		if midScan != nil {
			midScan(p)
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", full, err)
		}
		if decomposed(name) {
			accents = append(accents, full)
		}
		l.entries = append(l.entries, entry{path: p, stamp: stampOf(info)})
		l.bytes += info.Size()
		manifest += 64 + 1 + len(strconv.FormatInt(info.Size(), 10)) + 1 + len(p) + 1
		if len(l.entries) > maxFiles {
			return fmt.Errorf("%s has more than %d files, the most a data folder may have: pack them into fewer, or declare the folders in it that the job needs", folder, maxFiles)
		}
		if manifest > maxManifest {
			return fmt.Errorf("the list of the files in %s is over %d bytes long, the most Takt sends: declare the folders in it that the job needs", folder, maxManifest)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(secret) > 0 {
		return nil, secretsError(folder, secret)
	}
	if len(l.entries) == 0 {
		return nil, fmt.Errorf("%s holds no files", folder)
	}
	if n := len(accents); n > 0 {
		l.Notes = append(l.Notes, fmt.Sprintf("%s: %d names write an accent as a character of its own (first: %s), and reach the job just so", folder, n, accents[0]))
	}
	slices.SortFunc(l.entries, func(a, b entry) int { return strings.Compare(a.path, b.path) })
	return l, nil
}

// otherCase is the name of the folder at p in top when that differs from p in
// capitals only, else "": some disks find it by either.
func otherCase(top *os.Root, p string) string {
	in, name := path.Split(p)
	d, err := top.Open(filepath.FromSlash(path.Clean("./" + in)))
	if err != nil {
		return ""
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	if slices.Contains(names, name) {
		return ""
	}
	for _, other := range names {
		if strings.EqualFold(other, name) {
			return in + other
		}
	}
	return ""
}

func specialError(p string, mode fs.FileMode) error {
	if mode&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link, which Takt never follows: put the files themselves there, or declare the folder they are in", p)
	}
	return fmt.Errorf("%s is not a file or a folder: a data folder can hold nothing else", p)
}
