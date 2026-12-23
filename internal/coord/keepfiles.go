package coord

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/config"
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

// guard writes artifacts below root, but never where a list keeps a file:
// what may be such a file waits in tmp until all of them are known, as git
// answers for many paths as fast as for one.
type guard struct {
	root    string
	lists   config.Lists
	listed  map[string]bool   // whether any list holds, by repository
	tmp     string            // a folder for what waits
	waiting map[string]string // where in tmp, by path below root
}

// write puts the file rel in place, and says whether it did.
func (g *guard) write(rel string, body io.Reader) (bool, error) {
	places, err := g.places(rel)
	if err != nil {
		return false, err
	}
	if len(places) == 0 {
		return true, writeArtifact(g.root, rel, body)
	}
	if g.tmp == "" {
		if g.tmp, err = os.MkdirTemp("", "takt-artifacts-*"); err != nil {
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
		f, err := os.Open(tmp)
		if err != nil {
			return written, kept, err
		}
		err = writeArtifact(g.root, rel, f)
		f.Close()
		if err != nil {
			return written, kept, err
		}
		written = append(written, rel)
	}
	slices.Sort(written)
	return written, kept, nil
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
