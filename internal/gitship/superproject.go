package gitship

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Superproject is the repository that repoRoot is a submodule of, "" for
// none, and place where in it. Git answers only from the submodule's own
// folder, and says "none" when it can't tell, so a linked worktree of a
// submodule is looked up from its main checkout, and what git keeps in the
// other repository's .git/modules is one whatever git says. An error means
// there is one, and which can't be known.
func Superproject(repoRoot string) (super, place string, err error) {
	gitDir, common, super, err := gitDirs(repoRoot)
	if err != nil {
		return "", "", err
	}
	if super != "" {
		return placeIn(super, repoRoot)
	}
	checkout := repoRoot
	if gitDir != common {
		checkout = mainCheckout(common)
		if isDir(checkout) && checkout != filepath.Clean(repoRoot) {
			if super, place, err = Superproject(checkout); err != nil || super != "" {
				return super, place, err
			}
		}
	}
	if owner, name := modulesOwner(common); owner != "" {
		unknown := fmt.Errorf("%s is a submodule (its git directory is %s), and the repository around it can't be found: what that one's takt.yml keeps on this machine is unknown", repoRoot, common)
		super := mainCheckout(owner)
		if !isDir(super) {
			return "", "", unknown
		}
		if checkout != "" {
			if super, place, err := placeIn(super, checkout); err == nil {
				return super, place, nil
			}
		}
		// Not checked out there now: .gitmodules still has its folder.
		out, err := outputGitEnv(super, OwnEnv(), "config", "--file", ".gitmodules", "--get", "submodule."+name+".path")
		if place = strings.TrimSpace(out); err != nil || !ValidPlace(place) {
			return "", "", unknown
		}
		return super, place, nil
	}
	if gitDir != common {
		return "", "", nil
	}
	return namedAbove(repoRoot)
}

// namedAbove finds the superproject of a submodule with its git directory
// in its own folder, where git couldn't ask the repository around it.
func namedAbove(repoRoot string) (super, place string, err error) {
	for dir := filepath.Dir(filepath.Clean(repoRoot)); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			_, place, err := placeIn(dir, repoRoot)
			if err != nil {
				return "", "", err
			}
			if _, err := os.Stat(filepath.Join(dir, ".gitmodules")); err == nil {
				out, err := outputGitEnv(dir, OwnEnv(), "config", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
				if err != nil && out == "" && fileSays(filepath.Join(dir, ".gitmodules"), place) {
					return "", "", fmt.Errorf("%s may be a submodule of %s: %w", repoRoot, dir, err)
				}
				for _, l := range strings.Split(out, "\n") {
					if _, p, ok := strings.Cut(l, " "); ok && p == place {
						return dir, place, nil
					}
				}
			}
			if root, err := RepoRoot(dir); err != nil || !sameFile(root, dir) {
				return "", "", nil // no repository, whatever its .git is
			}
			if _, err := outputGitEnv(dir, OwnEnv(), "ls-files", "--stage", "--", place); err != nil {
				return "", "", fmt.Errorf("%s may be a submodule of %s: %w", repoRoot, dir, err)
			}
			return "", "", nil
		}
		if dir == filepath.Dir(dir) {
			return "", "", nil
		}
	}
}

func fileSays(file, s string) bool {
	b, err := os.ReadFile(file)
	return err != nil || strings.Contains(string(b), s)
}

// gitDirs are the git directory of the checkout at repoRoot, the one it
// shares with its main checkout (the same, but in a linked worktree), and
// the superproject, where git knows of one.
func gitDirs(repoRoot string) (gitDir, common, super string, err error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--git-dir", "--git-common-dir", "--show-superproject-working-tree")
	if err != nil {
		return "", "", "", err
	}
	l := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(l) < 2 || len(l) > 3 {
		return "", "", "", fmt.Errorf("git rev-parse --git-dir --git-common-dir --show-superproject-working-tree in %s: %q", repoRoot, out)
	}
	for i := range l {
		l[i] = filepath.FromSlash(strings.TrimRight(l[i], "\r"))
		if !filepath.IsAbs(l[i]) {
			l[i] = filepath.Join(repoRoot, l[i])
		}
		l[i] = filepath.Clean(l[i])
	}
	if len(l) == 3 {
		super = l[2]
	}
	return l[0], l[1], super, nil
}

// RepoOfItsOwn says whether dir, a folder that git lists in the checkout at
// repoRoot without looking into it, is another repository: no submodule that
// isn't checked out, nor a worktree of the same clone.
func RepoOfItsOwn(dir, repoRoot string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return false, nil // git would answer for the repository around it
	}
	_, common, _, err := gitDirs(dir)
	if err != nil {
		return false, err
	}
	_, ours, _, err := gitDirs(repoRoot)
	if err != nil {
		return false, err
	}
	a, err := os.Stat(common)
	if err != nil {
		return false, err
	}
	b, err := os.Stat(ours)
	return err == nil && !os.SameFile(a, b), err
}

// mainCheckout is the folder checked out from the git directory dir, "" for
// none: a bare repository, or a submodule that isn't checked out now.
func mainCheckout(dir string) string {
	resolve := func(p string) string {
		if p = filepath.FromSlash(strings.TrimSpace(p)); !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return filepath.Clean(p)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "gitdir")); err == nil { // a linked worktree's
		return filepath.Dir(resolve(string(b)))
	}
	for _, file := range []string{"config.worktree", "config"} {
		if b, err := os.ReadFile(filepath.Join(dir, file)); err != nil || !bytes.Contains(bytes.ToLower(b), []byte("worktree")) {
			continue
		}
		if out, err := outputGitEnv(dir, OwnEnv(), "config", "--file", filepath.Join(dir, file), "--get", "core.worktree"); err == nil {
			return resolve(out)
		}
	}
	if filepath.Base(dir) == ".git" {
		return filepath.Dir(dir)
	}
	return ""
}

// modulesOwner is the git directory that has the git directory dir as its
// submodule name, below its modules folder; "" when dir is no submodule's.
func modulesOwner(dir string) (owner, name string) {
	for d := filepath.Dir(dir); d != filepath.Dir(d); d = filepath.Dir(d) {
		if filepath.Base(d) != "modules" {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(d), "HEAD")); err == nil {
			rel, _ := filepath.Rel(d, dir)
			return filepath.Dir(d), filepath.ToSlash(rel)
		}
	}
	return "", ""
}

func placeIn(super, checkout string) (string, string, error) {
	rel, err := filepath.Rel(super, checkout)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("%s is no folder of %s", checkout, super)
	}
	return super, filepath.ToSlash(rel), nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return p != "" && err == nil && st.IsDir()
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}
