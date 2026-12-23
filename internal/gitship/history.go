package gitship

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// readBlobs are the contents of blobs, in their order.
func readBlobs(repoRoot string, blobs []string) ([][]byte, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	rest, err := pipeGitEnv(repoRoot, OwnEnv(), strings.NewReader(strings.Join(blobs, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	var data [][]byte
	for range blobs {
		var l string
		l, rest, _ = strings.Cut(rest, "\n")
		f := strings.Fields(l)
		n := -1
		if len(f) == 3 {
			n, _ = strconv.Atoi(f[2])
		}
		if n < 0 || n >= len(rest) {
			return nil, fmt.Errorf("git cat-file --batch: %q", l)
		}
		data = append(data, []byte(rest[:n]))
		rest = rest[n+1:]
	}
	return data, nil
}

// Files are the files in commit sha.
func Files(repoRoot, sha string) ([]string, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-tree", "-r", "-z", "--name-only", "--full-tree", sha)
	return splitZ(out), err
}

// PastFiles are the files that revs (commits, or options that name some)
// ever had, the deleted ones too. It reads the whole history: some 60 µs a
// commit, so 3 s for 50,000 of them.
func PastFiles(repoRoot string, revs ...string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	err := history(repoRoot, revs, nil, func(p, _ string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	})
	return out, err
}

// history calls fn with each file that a commit revs reach added or
// changed, and its content's blob, in the folders and files of only (all of
// them when there are none). A side branch counts too when its merge kept
// nothing of it.
func history(repoRoot string, revs, only []string, fn func(path, blob string)) error {
	args := []string{"--literal-pathspecs", "-c", "log.showRoot=true", "log", "--no-show-signature", "--full-history", "--no-color", "--format=", "--raw", "-z", "-c", "--no-renames", "--no-abbrev"}
	args = append(append(args, revs...), "--")
	FindGit()
	cmd := gitCmd(append(ownRepoArgs(repoRoot), append(args, only...)...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = readHistory(bufio.NewReader(out), fn)
	if err != nil {
		_ = cmd.Process.Kill()
	}
	if werr := cmd.Wait(); err == nil && werr != nil {
		err = fmt.Errorf("git log --raw in %s: %w (%s)", repoRoot, werr, strings.TrimSpace(stderr.String()))
	}
	return err
}

// readHistory reads git log's answer as it comes, as it can be long:
// ":100644 100644 <old> <new> M\0path\0", and for a merge that made content
// of its own a colon, a mode and a blob more for each parent but the first.
func readHistory(r *bufio.Reader, fn func(path, blob string)) error {
	for {
		meta, err := r.ReadString(0)
		if err == io.EOF && strings.Trim(meta, "\n") == "" {
			return nil
		}
		if err != nil {
			return err
		}
		if meta = strings.Trim(meta, "\n\x00"); meta == "" {
			continue // between two commits
		}
		rest := strings.TrimLeft(meta, ":")
		parents := len(meta) - len(rest)
		fields := strings.Fields(rest)
		if parents == 0 || len(fields) != 2*(parents+1)+1 {
			return fmt.Errorf("git log --raw: %q", meta)
		}
		p, err := r.ReadString(0)
		if err != nil {
			return err
		}
		if fields[parents] != "160000" { // a submodule's commit is no file
			fn(strings.TrimSuffix(p, "\x00"), fields[2*parents+1])
		}
	}
}

// EveryFile are the files any branch of repoRoot ever had (PastFiles).
func EveryFile(repoRoot string) ([]string, error) {
	revs := []string{"--branches", "--remotes"}
	if _, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		revs = append(revs, "HEAD")
	}
	return PastFiles(repoRoot, revs...)
}

// IgnoredFiles are the files in repoRoot that git ignores: no snapshot has them.
func IgnoredFiles(repoRoot string) ([]string, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	return splitZ(out), err
}

// Ignores says whether a .gitignore of repoRoot names what pattern p does (a
// path, or a name in any folder), whether or not there is such a file.
func Ignores(repoRoot, p string) bool {
	p = strings.TrimPrefix(p, "/")
	paths := []string{p}
	if !strings.Contains(strings.TrimSuffix(p, "/"), "/") {
		below, _ := FilesBelow(repoRoot, ".gitignore")
		for _, f := range below {
			paths = append(paths, strings.TrimSuffix(f, path.Base(f))+p)
		}
	}
	// It fails when none of them is ignored.
	_, err := pipeGitEnv(repoRoot, OwnEnv(), strings.NewReader(strings.Join(paths, "\x00")+"\x00"), "check-ignore", "-z", "--stdin", "--no-index")
	return err == nil
}

// SubmodulePaths are the folders of repoRoot's submodules, checked out or not.
func SubmodulePaths(repoRoot string) ([]string, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-files", "-z", "--stage")
	var paths []string
	for _, l := range splitZ(out) {
		if meta, p, ok := strings.Cut(l, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			paths = append(paths, p)
		}
	}
	return paths, err
}
