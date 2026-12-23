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
	Where []string
	Data  []byte
}

// States reads the file name at the top of every state of the clone that
// repoRoot belongs to: each branch, each branch of a remote as last fetched,
// and each worktree, as committed and as it is on disk. States with the same
// content come as one. It takes three git commands, however many there are.
func States(repoRoot, name string) ([]State, error) {
	refs, err := outputGitEnv(repoRoot, OwnEnv(), "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}
	trees, err := outputGitEnv(repoRoot, OwnEnv(), "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	where := map[string][]string{} // by commit
	var commits, dirs []string
	add := func(sha, from string) {
		if strings.Trim(sha, "0") == "" {
			return // no commit yet
		}
		if where[sha] == nil {
			commits = append(commits, sha)
		}
		where[sha] = append(where[sha], from)
	}
	for _, l := range strings.Split(refs, "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimRight(l, "\r"), " "); ok {
			add(sha, "the branch "+strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/remotes/"))
		}
	}
	for _, l := range strings.Split(trees, "\n") {
		switch key, value, _ := strings.Cut(strings.TrimRight(l, "\r"), " "); key {
		case "worktree":
			dirs = append(dirs, filepath.Clean(filepath.FromSlash(value)))
		case "HEAD":
			add(value, "the last commit in "+dirs[len(dirs)-1])
		}
	}
	// Git names a submodule's main checkout by its git directory.
	if len(dirs) > 0 {
		if st, err := os.Stat(filepath.Join(dirs[0], "HEAD")); err == nil && !st.IsDir() {
			if main := mainCheckout(dirs[0]); main != "" {
				dirs[0] = main
			}
		}
	}

	var out []State
	found := func(data, from string) {
		i := slices.IndexFunc(out, func(s State) bool { return string(s.Data) == data })
		if i < 0 {
			i = len(out)
			out = append(out, State{Data: []byte(data)})
		}
		out[i].Where = append(out[i].Where, from)
	}
	for _, d := range dirs {
		file := filepath.Join(d, name)
		if data, err := os.ReadFile(file); err == nil {
			found(string(data), d)
		} else if there, lerr := os.Lstat(file); lerr == nil && !there.IsDir() {
			return nil, err
		}
	}
	if len(commits) == 0 {
		return out, nil
	}
	data, err := pipeGitEnv(repoRoot, OwnEnv(), strings.NewReader(strings.Join(commits, ":"+name+"\n")+":"+name+"\n"), "cat-file", "--batch", "--follow-symlinks")
	if err != nil {
		return nil, err
	}
	for _, c := range commits {
		var l, body string
		l, data, _ = strings.Cut(data, "\n")
		f := strings.Fields(l)
		if len(f) == 2 && f[1] == "missing" {
			continue
		}
		// "<blob> blob <size>", or what became of a link: "dangling <size>".
		n := -1
		if len(f) == 2 || len(f) == 3 {
			if size, err := strconv.Atoi(f[len(f)-1]); err == nil {
				n = size
			}
		}
		if n < 0 || n >= len(data) {
			return nil, fmt.Errorf("git cat-file --batch: %q", l)
		}
		body, data = data[:n], data[n+1:]
		if len(f) == 3 && f[1] == "blob" {
			for _, from := range where[c] {
				found(body, from)
			}
		}
	}
	return out, nil
}
