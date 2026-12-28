package gitship

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/paths"
)

// RepoRoot returns the git top-level directory for dir.
func RepoRoot(dir string) (string, error) {
	cmd := gitCmd("-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("not a git repository: %s", dir)
	}
	return strings.TrimSpace(string(out)), nil
}

// RepoID returns a stable filesystem-safe identifier for a repository: the
// coordinator's store of its snapshots and each worker's mirror go by it.
// A linked worktree (git worktree add) has its main checkout's, as they
// share one object store: a new worktree's first job then ships only what
// is new on top of the snapshots its siblings sent, not the whole history.
func RepoID(repoRoot string) string {
	root, bare := sharedRoot(repoRoot)
	base := filepath.Base(root)
	if bare {
		base = strings.TrimSuffix(base, ".git")
	}
	// Git names a checkout with / on Windows too, sharedRoot with \: one ID.
	sum := sha256.Sum256([]byte(filepath.ToSlash(root)))
	id := fmt.Sprintf("%s-%s", base, hex.EncodeToString(sum[:])[:8])
	if !ValidRepoID.MatchString(id) {
		return "repo-" + hex.EncodeToString(sum[:16])
	}
	return id
}

// sharedRoot is the path a linked worktree's RepoID comes from: its main
// checkout's folder, or (bare) a bare repository's own path. Any other
// checkout (a main one, a submodule) keeps its own top level.
func sharedRoot(repoRoot string) (root string, bare bool) {
	out, err := gitCmd("-C", repoRoot, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir").Output()
	if err != nil {
		return repoRoot, false
	}
	dirs := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(dirs) != 2 || filepath.Clean(dirs[0]) == filepath.Clean(dirs[1]) {
		return repoRoot, false
	}
	common := filepath.Clean(dirs[1])
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common), false
	}
	return common, true
}

// ProjectName is the project dir belongs to, the same in each of its
// worktrees: the main checkout's directory (the git common dir's), or a
// bare repository's name. Outside git it is dir's own name. Jobs are
// shown, and sized from history, under it.
func ProjectName(dir string) string {
	out, err := gitCmd("-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return filepath.Base(dir)
	}
	common := filepath.Clean(strings.TrimSpace(string(out)))
	if filepath.Base(common) == ".git" {
		return filepath.Base(filepath.Dir(common))
	}
	return strings.TrimSuffix(filepath.Base(common), ".git")
}

// ProjectKey names a project the same in every worktree and clone: its
// ProjectName and its first root commit. Caches and images are shared
// under it; RepoID stays per repository (a clone has its own).
func ProjectKey(repoRoot string) string {
	name := ProjectName(repoRoot)
	root := ""
	if out, err := gitCmd("-C", repoRoot, "rev-list", "--max-parents=0", "HEAD").Output(); err == nil {
		roots := strings.Fields(string(out))
		if len(roots) > 0 {
			root = roots[len(roots)-1]
		}
	}
	if len(root) >= 8 {
		return name + "-" + root[:8]
	}
	return RepoID(repoRoot)
}

// GitDir is where git keeps what belongs to the checkout at repoRoot.
func GitDir(repoRoot string) (string, error) {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--absolute-git-dir")
	return filepath.FromSlash(strings.TrimRight(out, "\r\n")), err
}

// Shallow says whether repoRoot is a shallow clone (git clone --depth):
// its history stops at commits whose parents it lacks.
func Shallow(repoRoot string) bool {
	out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--is-shallow-repository")
	return err == nil && strings.TrimSpace(out) == "true"
}

// SnapshotCommit creates a throwaway commit object containing HEAD plus all uncommitted
// tracked changes and untracked non-gitignored files, without touching the local stash,
// index, or working tree.
//
// In a shallow clone the snapshot is the working tree alone, a commit with
// no parent: a push or a bundle of a commit whose history stops short is
// refused ("shallow update not allowed"). It is dated like HEAD, so the same
// tree makes the same commit and identical jobs still share a run.
func SnapshotCommit(repoRoot string) (string, error) {
	s, err := TakeSnapshot(repoRoot, nil)
	return s.SHA, err
}

// TakeSnapshot is SnapshotCommit without the files ex names. With rules the
// commit never has a parent, whether or not they match a file today. It
// refuses a private key that the last commit doesn't have (newKeys).
func TakeSnapshot(repoRoot string, ex Excludes) (Snapshot, error) {
	return takeSnapshot(repoRoot, ex, false)
}

// PreviewSnapshot is TakeSnapshot for one that nobody sends: Drop removes all
// that git wrote for it.
func PreviewSnapshot(repoRoot string, ex Excludes) (Snapshot, error) {
	return takeSnapshot(repoRoot, ex, true)
}

func takeSnapshot(repoRoot string, ex Excludes, preview bool) (Snapshot, error) {
	// A repository with no commits yet (fresh git init) has an unborn HEAD:
	// its snapshot is a commit of the working tree with no parent.
	head := ""
	if headOut, err := gitCmd("-C", repoRoot, "rev-parse", "--verify", "--quiet", "HEAD^{commit}").Output(); err == nil {
		head = strings.TrimSpace(string(headOut))
	} else if _, err := gitCmd("-C", repoRoot, "rev-parse", "--git-dir").Output(); err != nil {
		return Snapshot{}, fmt.Errorf("git rev-parse --git-dir: %w", err)
	}

	tmpIndex, err := os.CreateTemp("", "takt-index-*")
	if err != nil {
		return Snapshot{}, err
	}
	indexPath := tmpIndex.Name()
	_ = tmpIndex.Close()
	_ = os.Remove(indexPath)
	defer os.Remove(indexPath)

	env := append(OwnEnv(), "GIT_INDEX_FILE="+indexPath)

	// Load HEAD into temp index, then stage working tree (tracked + untracked-not-ignored).
	if head != "" {
		if err := runGitEnv(repoRoot, env, "read-tree", head); err != nil {
			return Snapshot{}, fmt.Errorf("git read-tree: %w", err)
		}
	}
	var headFiles []indexEntry
	if len(ex) > 0 {
		if headFiles, err = indexEntries(repoRoot, env); err != nil {
			return Snapshot{}, err
		}
	}
	own, err := newOwnObjects(repoRoot, env)
	if err != nil {
		return Snapshot{}, err
	}
	previewed := false
	defer func() {
		if !previewed {
			own.drop()
		}
	}()
	if err := runGitEnv(repoRoot, own.env, "add", "-A"); err != nil {
		return Snapshot{}, fmt.Errorf("git add -A: %w", err)
	}
	var s Snapshot
	if len(ex) > 0 {
		if s, err = ex.drop(repoRoot, own.env, headFiles); err != nil {
			return Snapshot{}, fmt.Errorf("exclude: %w", err)
		}
		own.forget(s.leftBlobs)
	}
	if err := newKeys(repoRoot, own.env, head, ex); err != nil {
		return Snapshot{}, err
	}
	s.root, s.env = repoRoot, OwnEnv()
	if preview {
		env, s.env, s.own = own.env, own.env, own
	} else if err := own.keep(); err != nil {
		return Snapshot{}, fmt.Errorf("keep the snapshot's files: %w", err)
	}
	treeOut, err := outputGitEnv(repoRoot, env, "write-tree")
	if err != nil {
		return Snapshot{}, fmt.Errorf("git write-tree: %w", err)
	}
	tree := strings.TrimSpace(treeOut)

	s.Alone = len(ex) > 0 || Shallow(repoRoot)
	// If tree matches HEAD's tree, reuse HEAD directly.
	if head != "" && !s.Alone {
		headTreeOut, err := gitCmd("-C", repoRoot, "rev-parse", head+"^{tree}").Output()
		if err == nil && strings.TrimSpace(string(headTreeOut)) == tree {
			s.SHA = head
			previewed = preview
			return s, nil
		}
	}

	commitEnv := append(env,
		"GIT_AUTHOR_NAME=Takt Snapshot",
		"GIT_AUTHOR_EMAIL=takt@localhost",
		"GIT_COMMITTER_NAME=Takt Snapshot",
		"GIT_COMMITTER_EMAIL=takt@localhost",
	)
	args := []string{"commit-tree", tree, "-m", "takt working-tree snapshot"}
	// Dated like HEAD, never now: the same working tree on the same HEAD
	// is the same commit in any checkout at any time, so identical jobs
	// share a run, and different uncommitted or untracked files never do.
	date := "2000-01-01T00:00:00Z" // a repository with no commits yet
	if head != "" {
		if d, err := outputGitEnv(repoRoot, OwnEnv(), "show", "--no-show-signature", "-s", "--format=%cI", head); err == nil {
			date = strings.TrimSpace(d)
		}
	}
	commitEnv = append(commitEnv, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	if head != "" && !s.Alone {
		args = append(args, "-p", head)
	}
	commitOut, err := outputGitEnv(repoRoot, commitEnv, args...)
	if err != nil {
		return Snapshot{}, fmt.Errorf("git commit-tree: %w", err)
	}
	s.SHA = strings.TrimSpace(commitOut)
	previewed = preview
	return s, nil
}

// PushSnapshot pushes commitSHA to bareRepoPath at refName (creating the bare repo if needed).
// Uses an advisory flock around bare repo creation so parallel `takt run` calls in a fresh
// repo never race on `git init --bare`.
func PushSnapshot(repoRoot, bareRepoPath, refName, commitSHA string) error {
	if err := needGit(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(bareRepoPath), 0o755); err != nil {
		return err
	}
	if unlock, err := filelock.Lock(bareRepoPath + ".lock"); err == nil {
		defer unlock()
	}
	if _, err := os.Stat(filepath.Join(bareRepoPath, "HEAD")); os.IsNotExist(err) {
		if err := os.MkdirAll(bareRepoPath, 0o755); err != nil {
			return err
		}
		if err := runGitEnv(bareRepoPath, OwnEnv(), "init", "--bare", "-q"); err != nil {
			return fmt.Errorf("init bare repo: %w", err)
		}
	}
	spec := fmt.Sprintf("%s:%s", commitSHA, refName)
	return runGitEnv(repoRoot, OwnEnv(), "push", "--no-verify", "--force", "-q", bareRepoPath, spec)
}

// DefaultBranch returns the repository's upstream default branch and its
// commit: origin/HEAD's target, else origin/main, else origin/master. It
// returns "" when there is none.
func DefaultBranch(repoRoot string) (branch, sha string) {
	if out, err := outputGitEnv(repoRoot, OwnEnv(), "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		branch = strings.TrimPrefix(strings.TrimSpace(out), "refs/remotes/origin/")
	}
	for _, b := range []string{branch, "main", "master"} {
		if b == "" {
			continue
		}
		if out, err := outputGitEnv(repoRoot, OwnEnv(), "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b+"^{commit}"); err == nil {
			return b, strings.TrimSpace(out)
		}
	}
	return "", ""
}

// SetBase makes refs/remotes/origin/<branch> (and origin/HEAD) in a job's
// checkout point at baseRef's commit, fetching baseRef into the mirror first
// when remoteURL is set, so tools that diff against origin/main work there.
func SetBase(cacheBase, repoID, remoteURL, baseRef, branch, workDir string) error {
	if baseRef == "" || branch == "" {
		return nil
	}
	mirrorDir, env, err := fetchIntoMirror(cacheBase, repoID, remoteURL, baseRef)
	if err != nil {
		return err
	}
	sha, err := outputGitEnv(mirrorDir, env, "rev-parse", "--verify", baseRef+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve %s: %w", baseRef, err)
	}
	ref := "refs/remotes/origin/" + branch
	if err := runGitEnv(workDir, env, "update-ref", ref, strings.TrimSpace(sha)); err != nil {
		return err
	}
	return runGitEnv(workDir, env, "symbolic-ref", "refs/remotes/origin/HEAD", ref)
}

// MirrorDir is a worker's mirror of a repository: the snapshots it was
// sent, which job checkouts are made from.
func MirrorDir(cacheBase, repoID string) string {
	if cacheBase == "" {
		cacheBase = paths.CacheDir()
	}
	return filepath.Join(cacheBase, "mirrors", repoID+".git")
}

// fetchIntoMirror makes sure the worker's mirror of repoID exists and,
// when remoteURL is set, fetches refName into it. It returns the mirror and
// the environment git runs in there.
func fetchIntoMirror(cacheBase, repoID, remoteURL, refName string) (mirrorDir string, env []string, err error) {
	mirrorDir = MirrorDir(cacheBase, repoID)
	if err := ensureBare(mirrorDir); err != nil {
		return "", nil, err
	}
	env = append(OwnEnv(), "GIT_LFS_SKIP_SMUDGE=1")
	if remoteURL != "" {
		if err := runGitEnv(mirrorDir, env, "fetch", "--force", "-q", remoteURL, refName+":"+refName); err != nil {
			return "", nil, fmt.Errorf("fetch %s: %w", refName, err)
		}
	}
	return mirrorDir, env, nil
}

// JobRoot is where a worker checks job jobID of repository repoID out: its
// checkout, or the folder that holds it and the repositories it builds
// against (Layout). Artifacts are collected from it.
func JobRoot(cacheBase, repoID, jobID string) string {
	if cacheBase == "" {
		cacheBase = paths.CacheDir()
	}
	return filepath.Join(cacheBase, "worktrees", repoID, jobID)
}

// WorkerCheckout checks refName out for jobID as a clean detached worktree
// of the worker's mirror.
func WorkerCheckout(cacheBase, repoID, remoteURL, refName, jobID string) (string, error) {
	workDir := JobRoot(cacheBase, repoID, jobID)
	return workDir, WorkerCheckoutAt(cacheBase, repoID, remoteURL, refName, workDir)
}

// RemoveTree deletes a checkout before a job's code goes into it. The worker
// replaces it with one that falls back to a root container, for files a job
// that ran as another user left behind (a retry reuses its job's folder).
var RemoveTree = os.RemoveAll

// clearWorkDir empties workDir for a fresh checkout. What can't be removed
// is moved aside, never checked out over: an earlier attempt's untracked
// files make git refuse the checkout, or leak into the next run.
func clearWorkDir(workDir string) error {
	if err := RemoveTree(workDir); err == nil {
		return nil
	}
	if _, err := os.Lstat(workDir); os.IsNotExist(err) {
		return nil
	}
	aside := fmt.Sprintf("%s.stale-%d", workDir, time.Now().UnixNano())
	if err := os.Rename(workDir, aside); err != nil {
		return fmt.Errorf("clear %s for a fresh checkout: %w", workDir, err)
	}
	_ = RemoveTree(aside)
	return nil
}

// WorkerCheckoutAt checks refName out at workDir as a clean detached
// worktree of the worker's mirror of repoID.
func WorkerCheckoutAt(cacheBase, repoID, remoteURL, refName, workDir string) error {
	if cacheBase == "" {
		cacheBase = paths.CacheDir()
	}
	mirrorDir, fetchEnv, err := fetchIntoMirror(cacheBase, repoID, remoteURL, refName)
	if err != nil {
		return err
	}
	if err := clearWorkDir(workDir); err != nil {
		return err
	}
	_ = runGitEnv(mirrorDir, fetchEnv, "worktree", "prune")
	if err := os.MkdirAll(filepath.Dir(workDir), 0o755); err != nil {
		return err
	}
	if err := runGitEnv(mirrorDir, fetchEnv,
		"-c", "filter.lfs.process=",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.clean=",
		"-c", "filter.lfs.required=false",
		"worktree", "add", "--force", "--detach", "-q", workDir, refName,
	); err != nil {
		return fmt.Errorf("worktree add: %w", err)
	}
	return nil
}

// WorkerClone checks refName out for jobID like WorkerCheckout, but as a
// repository of its own that borrows the mirror's objects (alternates), so a
// container can run any git command in it, git lfs install included, without
// touching the mirror. It returns the checkout and the mirror's objects
// directory, which the container needs to see (read-only is enough).
func WorkerClone(cacheBase, repoID, remoteURL, refName, jobID string) (workDir, objectsDir string, err error) {
	workDir = JobRoot(cacheBase, repoID, jobID)
	if objectsDir, err = WorkerCloneAt(cacheBase, repoID, remoteURL, refName, workDir); err != nil {
		return "", "", err
	}
	return workDir, objectsDir, nil
}

// WorkerCloneAt is WorkerClone into workDir. It returns the mirror's
// objects directory the checkout borrows.
func WorkerCloneAt(cacheBase, repoID, remoteURL, refName, workDir string) (objectsDir string, err error) {
	if cacheBase == "" {
		cacheBase = paths.CacheDir()
	}
	mirrorDir, env, err := fetchIntoMirror(cacheBase, repoID, remoteURL, refName)
	if err != nil {
		return "", err
	}
	sha, err := outputGitEnv(mirrorDir, env, "rev-parse", "--verify", refName+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", refName, err)
	}
	sha = strings.TrimSpace(sha)
	objectsDir = filepath.Join(mirrorDir, "objects")
	if err := clearWorkDir(workDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	if err := runGitEnv(workDir, env, "init", "-q"); err != nil {
		return "", fmt.Errorf("init checkout: %w", err)
	}
	alt := filepath.Join(workDir, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(objectsDir+"\n"), 0o644); err != nil {
		return "", err
	}
	if err := runGitEnv(workDir, env,
		"-c", "filter.lfs.process=", "-c", "filter.lfs.smudge=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false",
		"checkout", "-q", "--detach", sha,
	); err != nil {
		return "", fmt.Errorf("checkout: %w", err)
	}
	return objectsDir, nil
}

// ownRepoArgs open the git command line for one of Takt's own repositories
// (mirrors, bare stores, checkouts) in dir: safe whoever owns its files, as
// after a move to the system install where a moved cache can keep the
// person as owner, which git otherwise refuses ("dubious ownership").
func ownRepoArgs(dir string) []string {
	return []string{"-c", "safe.directory=*", "-C", dir}
}

// OwnEnv is this process's environment without the variables Git sets for a
// hook it runs (and a person may have exported): each points a git command
// at one repository, index or folder, and Takt's commands name their own
// with -C. A takt run started inside a pre-commit hook would otherwise
// snapshot, or initialize its bare store in, the repository being committed.
//
// Git then shows every object as it is, not what git replace put in its
// place: that is what a push or a bundle sends, so exclude must see it too.
func OwnEnv() []string {
	env := []string{"GIT_NO_REPLACE_OBJECTS=1"}
	for _, v := range os.Environ() {
		switch name, _, _ := strings.Cut(v, "="); name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NO_REPLACE_OBJECTS":
		default:
			env = append(env, v)
		}
	}
	return env
}

// gitCmd is a git command with OwnEnv, for every git this package runs.
func gitCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Env = OwnEnv()
	return cmd
}

func runGitEnv(dir string, env []string, args ...string) error {
	return inputGitEnv(dir, env, nil, args...)
}

func inputGitEnv(dir string, env []string, in io.Reader, args ...string) error {
	FindGit()
	cmd := gitCmd(append(ownRepoArgs(dir), args...)...)
	cmd.Env = env
	cmd.Stdin = in
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func outputGitEnv(dir string, env []string, args ...string) (string, error) {
	out, err := pipeGitEnv(dir, env, nil, args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

// pipeGitEnv gives in to git and returns what it says, up to where it failed.
func pipeGitEnv(dir string, env []string, in io.Reader, args ...string) (string, error) {
	FindGit()
	cmd := gitCmd(append(ownRepoArgs(dir), args...)...)
	cmd.Env = env
	cmd.Stdin = in
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
