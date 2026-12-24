package coord

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/gitship"
)

// What stays on this machine does so under any name: a copy of a file that
// exclude keeps here, or that takt.yml reads a secret from, stops a data
// folder as it stops a snapshot.

// checkSecretFiles refuses a folder with a file that a takt.yml reads a
// secret from, before any of it is read.
func (d *jobData) checkSecretFiles(f *dataFolder) error {
	for _, s := range d.secrets {
		for _, p := range f.list.Paths() {
			if strings.EqualFold(p, s.Path) {
				return fmt.Errorf("the data folder %s holds %s, from which %s reads the secret %s. Takt never sends it as data: move it out of the folder, or declare the folders in it that the job needs", f.path, p, s.Where, s.Name)
			}
		}
	}
	return nil
}

// checkContents refuses a folder, once it was read, in which a file holds
// what one that stays here does. Only files of an equal size are compared.
func (d *jobData) checkContents(f *dataFolder) error {
	names := map[string]string{} // by content
	bySize := map[int64][]string{}
	for _, file := range f.read.Manifest.Files {
		if file.Size > 0 {
			names[file.SHA256] = f.path + "/" + file.Path
			bySize[file.Size] = append(bySize[file.Size], filepath.Join(f.root, filepath.FromSlash(f.path), filepath.FromSlash(file.Path)))
		}
	}
	// same is the file of the folder that holds what the one at file does.
	same := func(file string) (string, error) {
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() || len(bySize[info.Size()]) == 0 {
			return "", nil
		}
		sum, err := contentOf(file)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("nobody can tell whether the data folder %s holds a copy of a file that stays on this machine: %w", f.path, err)
		}
		return names[sum], nil
	}
	roots := []string{d.repoRoot}
	if main := config.MainWorktreeRoot(d.repoRoot); main != "" && !sameDir(main, d.repoRoot) {
		roots = append(roots, main)
	}
	for _, root := range roots {
		for _, s := range d.secrets {
			if copy, err := same(filepath.Join(root, filepath.FromSlash(s.Path))); err != nil {
				return err
			} else if copy != "" {
				return fmt.Errorf("%s has the content of %s, from which %s reads the secret %s. Takt never sends it as data: take it out of the data folder", copy, s.Path, s.Where, s.Name)
			}
		}
	}

	kept := func(copy, p, when string) error {
		return fmt.Errorf("%s has the content %s%s, which exclude keeps on this machine. Takt never sends it: take it out of the data folder, or give it other content", copy, p, when)
	}
	for _, top := range roots {
		subs, err := gitship.Submodules(top)
		if err != nil {
			return err
		}
		for _, sub := range append([]string{"."}, subs...) {
			// The main checkout's files are held against this one's lists,
			// which know those of every branch and worktree.
			root, lists := filepath.Join(top, filepath.FromSlash(sub)), filepath.Join(top, filepath.FromSlash(sub))
			if sub == "." {
				lists = d.repoRoot
			}
			if any, err := d.lists.Any(lists); err != nil {
				return err
			} else if !any {
				continue
			}
			files, err := gitship.FilesOnDisk(root)
			if err != nil {
				return err
			}
			var alike []string
			for _, p := range files {
				if root == f.root && strings.HasPrefix(p, f.path+"/") {
					continue // looked at by its name
				}
				if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err == nil && info.Mode().IsRegular() && len(bySize[info.Size()]) > 0 {
					alike = append(alike, p)
				}
			}
			keeps, err := d.lists.Keeps(lists, alike)
			if err != nil {
				return err
			}
			for _, p := range alike {
				if !keeps[p] {
					continue
				}
				if copy, err := same(filepath.Join(root, filepath.FromSlash(p))); err != nil {
					return err
				} else if copy != "" {
					return kept(copy, "of "+path.Join(sub, p), "")
				}
			}
			// And as it was in any commit: it may have moved into the folder.
			if sub == "." && top != d.repoRoot {
				continue // the same clone
			}
			ever, err := gitship.EveryContent(root)
			if err != nil {
				return err
			}
			if keeps, err = d.lists.Keeps(lists, gitship.Paths(ever)); err != nil {
				return err
			}
			var gone []gitship.File
			for _, e := range ever {
				if keeps[e.Path] {
					gone = append(gone, e)
				}
			}
			held, err := gitship.HoldPast(root, gone, bySize)
			if err != nil {
				return err
			}
			for file, p := range held {
				rel, err := filepath.Rel(f.root, file)
				if err != nil {
					rel = file
				}
				return kept(filepath.ToSlash(rel), "that "+path.Join(sub, p)+" had", " in an earlier commit")
			}
		}
	}
	return nil
}

// contentOf is the hash of a file's content, "" for {} and the like, which
// say nothing.
func contentOf(file string) (string, error) {
	r, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer r.Close()
	head := make([]byte, 64)
	n, err := io.ReadFull(r, head)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		if gitship.StandIn(head[:n]) {
			return "", nil
		}
	} else if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(head[:n])
	_, err = io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), err
}
