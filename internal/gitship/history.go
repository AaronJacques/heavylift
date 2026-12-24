package gitship

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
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

// File is a file of a commit, and its content's blob: "" for a submodule.
type File struct{ Path, Blob string }

// Paths are the paths of files.
func Paths(files []File) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

// Files are the files in commit sha.
func Files(repoRoot, sha string) ([]File, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-tree", "-r", "-z", "--full-tree", sha)
	var files []File
	for _, l := range splitZ(out) {
		meta, p, ok := strings.Cut(l, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: %q", l)
		}
		if f[1] != "blob" {
			f[2] = ""
		}
		files = append(files, File{p, f[2]})
	}
	return files, err
}

// PastFiles are the files that revs (commits, or options that name some)
// ever had, the deleted ones too, each with every content it had. It reads
// the whole history: some 60 µs a commit, so 3 s for 50,000 of them.
func PastFiles(repoRoot string, revs ...string) ([]File, error) {
	seen := map[File]bool{}
	var out []File
	err := history(repoRoot, revs, nil, func(p, blob string) {
		if f := (File{p, blob}); !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	})
	return out, err
}

// SameContent finds the files that go by another name elsewhere: the paths
// in commits, of which commit sha has none with that content, that hold what
// one of files does, and the paths of those. It compares trees, 1,000 of
// them in some 0.1 s, and doesn't look into the history of commits.
func SameContent(repoRoot, sha string, commits []string, files []File) (map[string][]string, error) {
	here := map[string][]string{}
	for _, f := range files {
		if f.Blob != "" && !emptyBlobs[f.Blob] && !slices.Contains(here[f.Blob], f.Path) {
			here[f.Blob] = append(here[f.Blob], f.Path)
		}
	}
	there := map[string][]string{} // by blob
	var pairs strings.Builder
	for _, c := range commits {
		fmt.Fprintln(&pairs, c, sha) // c as if sha were its parent
	}
	err := rawDiff(repoRoot, strings.NewReader(pairs.String()), []string{"diff-tree", "--stdin", "-r", "--raw", "-z", "--no-renames", "--no-commit-id", "--no-abbrev"}, func(p, blob string) {
		if here[blob] != nil && !slices.Contains(there[blob], p) {
			there[blob] = append(there[blob], p)
		}
	})
	if err != nil || len(there) == 0 {
		return nil, err
	}
	if err := dropStandIns(repoRoot, there); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for blob, paths := range there {
		for _, p := range paths {
			out[p] = append(out[p], here[blob]...)
		}
	}
	return out, nil
}

// dropStandIns takes {} and the like out of m, by blob: they are no secret.
func dropStandIns[T any](repoRoot string, m map[string]T) error {
	blobs := slices.Sorted(maps.Keys(m))
	data, err := readBlobs(repoRoot, blobs)
	for i, b := range data {
		if StandIn(b) {
			delete(m, blobs[i])
		}
	}
	return err
}

// history calls fn with each file that a commit revs reach added or
// changed, and its content's blob, in the folders and files of only (all of
// them when there are none). A side branch counts too when its merge kept
// nothing of it.
func history(repoRoot string, revs, only []string, fn func(path, blob string)) error {
	args := []string{"--literal-pathspecs", "-c", "log.showRoot=true", "log", "--no-show-signature", "--full-history", "--no-color", "--format=", "--raw", "-z", "-c", "--no-renames", "--no-abbrev"}
	return rawDiff(repoRoot, nil, slices.Concat(args, revs, []string{"--"}, only), fn)
}

// rawDiff runs a git command that answers in the form of --raw -z, and calls
// fn with each path in it and its new content's blob, all 0 for none.
func rawDiff(repoRoot string, in io.Reader, args []string, fn func(path, blob string)) error {
	FindGit()
	cmd := gitCmd(append(ownRepoArgs(repoRoot), args...)...)
	cmd.Stdin = in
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
	if werr := cmd.Wait(); werr != nil && stderr.Len() > 0 {
		err = fmt.Errorf("git %s in %s: %w (%s)", strings.Join(args[:min(len(args), 4)], " "), repoRoot, werr, strings.TrimSpace(stderr.String()))
	} else if err == nil {
		err = werr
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

// EveryFile are the paths any branch of repoRoot ever had (PastFiles).
func EveryFile(repoRoot string) ([]string, error) {
	files, err := EveryContent(repoRoot)
	return Paths(files), err
}

// EveryContent are the files any branch of repoRoot ever had, each with every
// content it had (PastFiles).
func EveryContent(repoRoot string) ([]File, error) {
	revs := []string{"--branches", "--remotes"}
	if _, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		revs = append(revs, "HEAD")
	}
	return PastFiles(repoRoot, revs...)
}

// FilesOnDisk are the files in repoRoot: versioned, new and ignored ones.
func FilesOnDisk(repoRoot string) ([]string, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "ls-files", "-z", "--cached", "--others")
	return splitZ(out), err
}

// HoldPast finds the files on disk, given by their size, that hold what one
// of past does, and the path of that. Empty files, {} and the like hide
// nothing. Only files of an equal size are read.
func HoldPast(repoRoot string, past []File, bySize map[int64][]string) (map[string]string, error) {
	was := map[string]string{} // by blob
	for _, f := range past {
		if f.Blob != "" && !emptyBlobs[f.Blob] && strings.Trim(f.Blob, "0") != "" {
			was[f.Blob] = f.Path
		}
	}
	if len(was) == 0 {
		return nil, nil
	}
	// A clone made with --filter asks its server for none it lacks.
	env := append(OwnEnv(), "GIT_NO_LAZY_FETCH=1")
	sizes, err := pipeGitEnv(repoRoot, env, strings.NewReader(strings.Join(slices.Collect(maps.Keys(was)), "\n")+"\n"), "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return nil, err
	}
	var read []string
	seen := map[int64]bool{}
	for l := range strings.Lines(sizes) {
		if n, err := strconv.ParseInt(strings.TrimSpace(l), 10, 64); err == nil && !seen[n] {
			seen[n] = true
			read = append(read, bySize[n]...)
		}
	}
	if len(read) == 0 {
		return nil, nil
	}
	blobs, err := pipeGitEnv(repoRoot, env, strings.NewReader(strings.Join(read, "\n")+"\n"), "hash-object", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, err
	}
	same := map[string]string{} // by blob
	held := strings.Fields(blobs)
	if len(held) != len(read) {
		return nil, fmt.Errorf("git hash-object: %d answers for %d files", len(held), len(read))
	}
	for _, b := range held {
		if p, ok := was[b]; ok {
			same[b] = p
		}
	}
	if err := dropStandIns(repoRoot, same); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i, b := range held {
		if p, ok := same[b]; ok {
			out[read[i]] = p
		}
	}
	return out, nil
}

// StandIn says whether content is {} or the like, which is no secret.
func StandIn(content []byte) bool {
	return slices.Contains([]string{"", "{}", "[]", "null"}, string(bytes.TrimSpace(content)))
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
