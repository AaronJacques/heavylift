package coord

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/gitship"
)

// What takt.yml's exclude keeps on this machine a job never got, so a file
// of that name among its artifacts is a stand-in it made. Written back, it
// would replace the real one, which may be nowhere else.

// keptFiles are artifacts that weren't written for that reason: an error,
// though the others are in place.
type keptFiles []string

func (k keptFiles) Error() string {
	n := "1 artifact wasn't written, as exclude in takt.yml keeps that file as it is on this machine"
	if len(k) > 1 {
		n = fmt.Sprintf("%d artifacts weren't written, as exclude in takt.yml keeps those files as they are on this machine", len(k))
	}
	return n + ": " + strings.Join(k, ", ") + ". If the job really makes one, have it use another name"
}

// leftOut is why some artifacts weren't written, though the others are in
// place: an error for each reason.
type leftOut []error

func (l leftOut) Error() string {
	var why []string
	for _, err := range l {
		why = append(why, err.Error())
	}
	return strings.Join(why, "; ")
}

func (l leftOut) Unwrap() []error { return l }

// guard writes artifacts below root, but never where a list keeps a file:
// what may be such a file waits in tmp until all of them are known, as git
// answers for many paths as fast as for one. Nor does it write through a link
// to git's own files, or what Windows has in place of a link.
type guard struct {
	root    string
	lists   config.Lists
	listed  map[string]bool   // whether any list holds, by repository
	tmp     string            // a folder for what waits
	waiting map[string]string // where in tmp, by path below root
	toGit   []string          // not written: a link here leads them to git's own files
	links   []string          // not written: a link here, whose name for its target is all they hold
}

// write puts the file rel in place, and says whether it did.
func (g *guard) write(rel string, body io.Reader) (bool, error) {
	root, err := filepath.EvalSymlinks(g.root)
	if err != nil {
		return false, err
	}
	if leadsToGit(root, rel) {
		g.toGit = append(g.toGit, filepath.ToSlash(rel))
		return false, nil
	}
	if to, err := os.Readlink(filepath.Join(root, rel)); err == nil {
		// Git for Windows has a link as a file with its target's name in it.
		// Written, that name would replace what the target holds.
		head, err := io.ReadAll(io.LimitReader(body, int64(len(to))+1))
		if err != nil {
			return false, err
		}
		if string(head) == filepath.ToSlash(to) {
			g.links = append(g.links, filepath.ToSlash(rel))
			return false, nil
		}
		body = io.MultiReader(bytes.NewReader(head), body)
	}
	places, err := g.places(rel)
	if err != nil {
		return false, err
	}
	if len(places) == 0 {
		return true, writeArtifact(g.root, rel, body)
	}
	if g.tmp == "" {
		if g.tmp, err = waitingRoom(places[0].repo); err != nil {
			return false, err
		}
		g.waiting = map[string]string{}
	}
	name := fmt.Sprint(len(g.waiting))
	g.waiting[rel] = filepath.Join(g.tmp, name)
	return false, writeArtifact(g.tmp, name, body)
}

// finish writes what waited, but for the files a list keeps.
func (g *guard) finish() (written []string, kept keptFiles, err error) {
	byRepo := map[string][]string{}
	from := map[string][]string{} // the artifacts that would end up in a repository's file
	for rel := range g.waiting {
		places, err := g.places(rel)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range places {
			byRepo[p.repo] = append(byRepo[p.repo], p.path)
			from[p.repo+"\x00"+p.path] = append(from[p.repo+"\x00"+p.path], rel)
		}
	}
	for repo, paths := range byRepo {
		keeps, err := g.lists.Keeps(repo, paths)
		if err != nil {
			return nil, nil, err
		}
		for p := range keeps {
			for _, rel := range from[repo+"\x00"+p] {
				if !slices.Contains(kept, rel) {
					kept = append(kept, rel)
				}
			}
		}
	}
	slices.Sort(kept)
	for rel, tmp := range g.waiting {
		if slices.Contains(kept, rel) {
			continue
		}
		if err := moveArtifact(g.root, rel, tmp); err != nil {
			return written, kept, err
		}
		written = append(written, rel)
	}
	slices.Sort(written)
	return written, kept, nil
}

// waitingRoom is a new folder in repo's git directory: on the disk the
// files go to, where the system's own for temporary files may be small and
// in memory, and no part of any snapshot. One that a crash left goes.
func waitingRoom(repo string) (string, error) {
	const name = "takt-artifacts-"
	if dir, err := gitship.GitDir(repo); err == nil {
		all, _ := os.ReadDir(dir) // no pattern: the path to it may have a [ in it
		for _, e := range all {
			if !strings.HasPrefix(e.Name(), name) {
				continue
			}
			if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
		if tmp, err := os.MkdirTemp(dir, name+"*"); err == nil {
			return tmp, nil
		}
	}
	return os.MkdirTemp("", name+"*") // one that this process may only read
}

// moveArtifact puts the file from at rel under root as a file of its own:
// written into the one that is there, it would change every other name (a
// hard link) that has, one that exclude keeps among them. A link at rel
// stays one, and the file keeps its permissions: one that can't be written
// isn't replaced either.
func moveArtifact(root, rel, from string) error {
	dst, err := throughLinks(filepath.Join(root, rel), 0)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0)
	if st, err := os.Stat(dst); err == nil {
		if !st.Mode().IsRegular() { // build.log is a link to /dev/null, say
			in, err := os.Open(from)
			if err != nil {
				return err
			}
			defer in.Close()
			return writeArtifact(root, rel, in)
		}
		if f, err := os.OpenFile(dst, os.O_WRONLY, 0); err == nil {
			f.Close()
		} else if os.IsPermission(err) {
			return err // renaming would only ask the folder
		}
		mode = st.Mode().Perm()
	} else if st, err := os.Stat(from); err == nil {
		mode = st.Mode().Perm()
	}
	if os.Chmod(from, mode) == nil && os.Rename(from, dst) == nil {
		return nil
	}
	// On another disk: copied beside it first.
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), ".takt-artifact-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(out.Name(), mode)
	}
	if err != nil {
		return err
	}
	return os.Rename(out.Name(), dst)
}

// left is what finish leaves out as kept, and what write did: nil for nothing.
func (g *guard) left(kept keptFiles) error {
	var all leftOut
	if len(kept) > 0 {
		all = append(all, kept)
	}
	if len(g.toGit) > 0 {
		all = append(all, fmt.Errorf("left out %s: a link in the checkout leads from there to git's own files, which artifacts never replace", someOf(g.toGit)))
	}
	if len(g.links) > 0 {
		all = append(all, fmt.Errorf("left out %s: a link in the checkout, which came back as a file with only its target's name in it, as Windows has links", someOf(g.links)))
	}
	if len(all) == 0 {
		return nil
	}
	return all
}

func (g *guard) close() {
	if g.tmp != "" {
		_ = os.RemoveAll(g.tmp)
	}
}

// repoPlace is a file in a repository that has a list.
type repoPlace struct{ repo, path string }

// places are the files that writing rel would change, by its name and
// through every link on the way, where the repository they are in has a list.
func (g *guard) places(rel string) ([]repoPlace, error) {
	root, err := filepath.EvalSymlinks(g.root)
	if err != nil {
		return nil, err
	}
	named := filepath.Join(root, rel)
	dir, err := throughLinks(filepath.Dir(named), 0)
	if err != nil {
		return nil, err
	}
	end, err := throughLinks(named, 0)
	if err != nil {
		return nil, err
	}
	var out []repoPlace
	for _, file := range []string{named, filepath.Join(dir, filepath.Base(named)), end} {
		repo := repoAround(filepath.Dir(file))
		if repo == "" {
			continue
		}
		listed, ok := g.listed[repo]
		if !ok {
			if listed, err = g.lists.Any(repo); err != nil {
				return nil, fmt.Errorf("which files must stay as they are in %s is unknown, so no artifact is written: %w", repo, err)
			}
			if g.listed == nil {
				g.listed = map[string]bool{}
			}
			g.listed[repo] = listed
		}
		in, err := filepath.Rel(repo, file)
		if err != nil {
			return nil, err
		}
		if p := (repoPlace{repo, filepath.ToSlash(in)}); listed && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// leadsToGit says whether writing rel below root, which has no links in it,
// goes through one that names git's own files (cfg -> .git/config). It looks at
// what each link names, not only at where the last one ends: .git and what is
// in it may be links themselves, to a folder of any name.
func leadsToGit(root, rel string) bool {
	parts := func(p string) []string {
		return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator })
	}
	at, rest := root, parts(rel)
	for links := 0; len(rest) > 0; {
		next := rest[0]
		rest = rest[1:]
		switch {
		case next == ".":
			continue
		case next == "..":
			at = filepath.Dir(at)
			continue
		case gitship.GitPart(next) != "":
			return true
		}
		to, err := os.Readlink(filepath.Join(at, next))
		if err != nil || to == "" {
			at = filepath.Join(at, next)
			continue
		}
		if links++; links > 40 {
			return false // writing there fails
		}
		if vol := filepath.VolumeName(to); vol != "" || os.IsPathSeparator(to[0]) {
			if at = vol; vol == "" {
				at = filepath.VolumeName(root)
			}
			at += string(filepath.Separator)
			to = to[len(vol):]
		}
		rest = append(parts(to), rest...)
	}
	return false
}

// throughLinks is p with every link on the way followed, whether or not p
// is there yet.
func throughLinks(p string, links int) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if !os.IsNotExist(err) {
		return real, err
	}
	if to, err := os.Readlink(p); err == nil {
		if links > 40 {
			return "", fmt.Errorf("%s: too many links", p)
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(filepath.Dir(p), to)
		}
		return throughLinks(to, links+1)
	}
	if filepath.Dir(p) == p {
		return p, nil
	}
	dir, err := throughLinks(filepath.Dir(p), links)
	return filepath.Join(dir, filepath.Base(p)), err
}

// repoAround is the checkout dir is in, "" for none.
func repoAround(dir string) string {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
		dir = filepath.Dir(dir)
	}
}
