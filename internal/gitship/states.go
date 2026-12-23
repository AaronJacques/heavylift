package gitship

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// State is the content a file has at the top of one or more of the states
// of a repository: a branch, a remote's branch, or a worktree, where it may
// not be committed.
type State struct {
	Where   []string
	Data    []byte
	Commits []string // that have it, and the last one of a worktree that does
	Dirs    []string // the worktrees that have it on disk
}

// EachFiles calls fn with the files of the clone at repoRoot in these
// states, from what is read fastest to all they ever had, until it says true.
func (s State) EachFiles(repoRoot string, fn func(files []string) (bool, error)) (bool, error) {
	commits := s.Commits[:min(len(s.Commits), 100)] // they fit in a command
	reads := []func() ([]string, error){}
	if len(commits) > 0 {
		reads = append(reads,
			func() ([]string, error) { files, err := Files(repoRoot, commits[0]); return Paths(files), err },
			func() ([]string, error) { files, err := PastFiles(repoRoot, commits...); return Paths(files), err })
	}
	for _, d := range s.Dirs {
		reads = append(reads, func() ([]string, error) { // new and ignored ones too
			out, err := outputGitEnv(d, OwnEnv(), "ls-files", "-z", "--cached", "--others")
			return splitZ(out), err
		})
	}
	for _, read := range reads {
		files, err := read()
		if err != nil {
			return false, err
		}
		if yes, err := fn(files); yes || err != nil {
			return yes, err
		}
	}
	return false, nil
}

// States reads the file name at the top of every state of the clone that
// repoRoot belongs to: each branch, each branch of a remote as last fetched,
// and each worktree, as committed and as it is on disk. States with the same
// content come as one. It takes three git commands, however many there are.
// What it can't look into is no error: unread says so, a sentence for each,
// and gone of the worktrees that aren't there, "" for none.
func States(repoRoot, name string) (states []State, unread []string, gone string) {
	where := map[string][]string{} // by commit
	var commits []string
	add := func(sha, from string) {
		if strings.Trim(sha, "0") == "" {
			return // no commit yet
		}
		if where[sha] == nil {
			commits = append(commits, sha)
		}
		where[sha] = append(where[sha], from)
	}
	refs, err := outputGitEnv(repoRoot, OwnEnv(), "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		unread = append(unread, fmt.Sprintf("the branches of %s can't be listed: %v", repoRoot, err))
	}
	for _, l := range strings.Split(refs, "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimRight(l, "\r"), " "); ok {
			add(sha, "the branch "+strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/remotes/"))
		}
	}
	last := map[string]string{} // the last commit, by worktree
	dirs, away, err := worktrees(repoRoot, func(sha, dir string) {
		add(sha, "the last commit in "+dir)
		last[dir] = sha
	})
	if err != nil {
		unread = append(unread, fmt.Sprintf("the worktrees of %s can't be listed: %v", repoRoot, err))
	}
	if len(away) > 0 {
		gone = fmt.Sprintf("the worktree %s isn't there, so a %s in it that was never committed can't be read (git worktree prune, if it is gone for good)", andMore(away), name)
	}

	found := func(data, from, commit, dir string) {
		i := slices.IndexFunc(states, func(s State) bool { return string(s.Data) == data })
		if i < 0 {
			i = len(states)
			states = append(states, State{Data: []byte(data)})
		}
		st := &states[i]
		st.Where = append(st.Where, from)
		if strings.Trim(commit, "0") != "" && !slices.Contains(st.Commits, commit) {
			st.Commits = append(st.Commits, commit)
		}
		if dir != "" {
			st.Dirs = append(st.Dirs, dir)
		}
	}
	for _, d := range dirs {
		file := filepath.Join(d, name)
		if data, err := os.ReadFile(file); err == nil {
			found(string(data), d, last[d], d)
		} else if there, lerr := os.Lstat(file); lerr == nil && !there.IsDir() {
			unread = append(unread, fmt.Sprintf("%s can't be read: %v", file, err))
		}
	}
	inCommit := func(c, body string) {
		for _, from := range where[c] {
			found(body, from, c, "")
		}
	}
	links := map[string]string{} // out of the repository, by commit
	var lost, astray []string
	for _, c := range atTop(repoRoot, name, commits, inCommit, func(c, target string) { links[c] = target }) {
		lost = append(lost, where[c]...)
	}
	for _, c := range commits {
		target, ok := links[c]
		if !ok {
			continue
		}
		// What it leads to is on this machine, seen from a checkout.
		read := false
		for _, d := range dirs {
			if data, ok := linked(d, target); ok {
				read = true
				inCommit(c, data)
			}
		}
		if !read {
			astray = append(astray, where[c]...)
		}
	}
	if len(astray) > 0 {
		unread = append(unread, fmt.Sprintf("%s of %s can't be read: it is a link to a file that isn't in the repository", name, andMore(astray)))
	}
	if len(lost) > 0 {
		unread = append(unread, fmt.Sprintf("%s of %s can't be read: this clone doesn't have it (git clone --filter) and its server can't be reached, or it is damaged", name, andMore(lost)))
	}
	return states, unread, gone
}

// linked reads the file that a link at the top of the checkout dir leads to.
// A branch can name anything there, so nothing but a file is opened.
func linked(dir, target string) (string, bool) {
	if target == "" {
		return "", false
	}
	if target = filepath.FromSlash(target); !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	if st, err := os.Stat(target); err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(target)
	return string(data), err == nil
}

func andMore(list []string) string {
	if len(list) == 1 {
		return list[0]
	}
	return fmt.Sprintf("%s (and %d more)", list[0], len(list)-1)
}

// worktrees are the checkouts of repoRoot's clone, and those that aren't
// there, but for locked ones: they are away on purpose. last gets the last
// commit of each.
func worktrees(repoRoot string, last func(sha, dir string)) (dirs, gone []string, err error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "worktree", "list", "--porcelain")
	if err != nil {
		return nil, nil, err
	}
	for i, tree := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n") {
		dir, head, locked := "", "", false
		for _, l := range strings.Split(tree, "\n") {
			switch key, value, _ := strings.Cut(l, " "); key {
			case "worktree":
				dir = filepath.Clean(filepath.FromSlash(value))
			case "HEAD":
				head = value
			case "locked":
				locked = true
			}
		}
		if dir == "" {
			continue
		}
		// Git names a submodule's main checkout by its git directory.
		if st, err := os.Stat(filepath.Join(dir, "HEAD")); i == 0 && err == nil && !st.IsDir() {
			if main := mainCheckout(dir); main != "" {
				dir = main
			}
		}
		if head != "" {
			last(head, dir)
		}
		if _, err := os.Stat(dir); err == nil {
			dirs = append(dirs, dir)
		} else if !locked {
			gone = append(gone, dir)
		}
	}
	return dirs, gone, nil
}

// atTop calls found with the content that name has at the top of each of
// commits, and returns those where it can't be read. Where it is a link that
// git can't follow it calls link, with the target if that is outside the
// repository (from its top, or absolute), and with "" if it leads nowhere.
func atTop(repoRoot, name string, commits []string, found func(commit, body string), link func(commit, target string)) (lost []string) {
	env, asked := OwnEnv(), false
	for len(commits) > 0 {
		data, err := pipeGitEnv(repoRoot, env, strings.NewReader(strings.Join(commits, ":"+name+"\n")+":"+name+"\n"), "cat-file", "--batch", "--follow-symlinks")
		n := 0
		for ; n < len(commits); n++ {
			l, rest, _ := strings.Cut(data, "\n")
			f := strings.Fields(l)
			if len(f) == 2 && f[1] == "missing" {
				if data = rest; asked && !lacks(repoRoot, commits[n], name) {
					lost = append(lost, commits[n])
				}
				continue
			}
			// "<blob> blob <size>", or what became of a link: "symlink <size>"
			// and its target, or "dangling", "loop" or "notdir" and the name.
			size := -1
			if len(f) == 2 || len(f) == 3 {
				if s, err := strconv.Atoi(f[len(f)-1]); err == nil {
					size = s
				}
			}
			if size < 0 || size >= len(rest) {
				break
			}
			data = rest[size+1:]
			switch {
			case len(f) == 3 && f[1] == "blob":
				found(commits[n], rest[:size])
			case len(f) == 2 && f[0] == "symlink":
				link(commits[n], rest[:size])
			case len(f) == 2:
				link(commits[n], "")
			}
		}
		if n == len(commits) {
			break
		}
		// Git stopped at this one. In a clone that leaves files to its server,
		// the others may be here: go on without asking it for each.
		lost, commits = append(lost, commits[n]), commits[n+1:]
		if env = append(env, "GIT_NO_LAZY_FETCH=1"); err == nil {
			return append(lost, commits...)
		}
		asked = true
	}
	return lost
}

// lacks says whether commit surely has no file name at its top.
func lacks(repoRoot, commit, name string) bool {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-tree", "--full-tree", commit, "--", name)
	return err == nil && out == ""
}
