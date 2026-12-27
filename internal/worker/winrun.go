package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/paths"
)

// runWindowsRunCLI is `takt worker windows-run [--cores N] [--mem MB]
// [--artifact PATTERN]... -- <command>`: the current directory's git
// checkout (uncommitted changes included) run in a fresh Windows VM from
// this machine's image, the way a job is, without a coordinator. It is for
// trying an image out and for Takt's own end-to-end check.
func runWindowsRunCLI(args []string) int {
	usage := func() int {
		fmt.Fprintln(os.Stderr, "usage: takt worker windows-run [--cores N] [--mem MB] [--artifact PATTERN]... -- <command>")
		return 2
	}
	req := ExecRequest{Cores: 2, MemMB: 4096, Features: []string{"windows"}}
	for len(args) > 0 && args[0] != "--" {
		if len(args) < 2 {
			return usage()
		}
		switch args[0] {
		case "--cores":
			fmt.Sscan(args[1], &req.Cores)
		case "--mem":
			fmt.Sscan(args[1], &req.MemMB)
		case "--artifact":
			req.Artifacts = append(req.Artifacts, args[1])
		default:
			return usage()
		}
		args = args[2:]
	}
	if len(args) < 2 {
		return usage()
	}
	req.Command = joinQuotedWords(args[1:])
	cwd, _ := os.Getwd()
	root, err := exec.Command("git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt worker windows-run: not in a git repository")
		return 2
	}
	repoRoot := strings.TrimSpace(string(root))
	tmp, err := os.MkdirTemp("", "takt-windows-run-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt worker windows-run:", err)
		return 1
	}
	defer os.RemoveAll(tmp)
	req.JobID = "windows-run-" + time.Now().Format("20060102-150405")
	req.RemoteGitURL = filepath.Join(tmp, "repo.git")
	if err := shipWindowsRun(repoRoot, &req); err != nil {
		fmt.Fprintln(os.Stderr, "takt worker windows-run:", err)
		return 1
	}
	req.WorkDir = cwd
	if rel, err := filepath.Rel(repoRoot, cwd); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		req.WorkSubdir = rel
		// Patterns are typed against the current directory; the VM
		// matches them from the checkout's root.
		for i, p := range req.Artifacts {
			req.Artifacts[i] = path.Join(filepath.ToSlash(rel), filepath.ToSlash(p))
		}
	}
	start := time.Now()
	res := RunExec(context.Background(), req, os.Stdout)
	why := ""
	if res.InfraError != "" {
		why = "; " + res.InfraError
	}
	fmt.Fprintf(os.Stderr, "takt: exit %d after %.0fs (VM start and copy %.0fs, command %.0fs)%s\n",
		res.ExitCode, time.Since(start).Seconds(), res.PrepareSec, res.RunSec, why)
	checkout := filepath.Join(paths.CacheDir(), "worktrees", req.RepoID, req.JobID)
	if len(req.Artifacts) > 0 {
		fmt.Fprintf(os.Stderr, "takt: artifacts land in %s\n", checkout)
	} else {
		_ = os.RemoveAll(checkout)
	}
	return res.ExitCode
}

// shipWindowsRun puts a snapshot of repoRoot, without the files takt.yml's
// exclude names, into the bare repository req's VM is given.
func shipWindowsRun(repoRoot string, req *ExecRequest) error {
	var lists config.Lists
	ex, snap, err := lists.Take(repoRoot)
	if err != nil {
		return err
	}
	if err := lists.Check(); err != nil {
		return err
	}
	for _, w := range lists.Warnings {
		fmt.Fprintln(os.Stderr, "takt worker windows-run: warning:", w)
	}
	for _, p := range ex.Unused(snap.Used) {
		fmt.Fprintf(os.Stderr, "takt worker windows-run: warning: exclude %s matches no file, so nothing is left out for it: check its spelling\n", p)
	}
	if len(snap.Back) > 0 {
		fmt.Fprintln(os.Stderr, "takt worker windows-run: warning:", config.TakenBack(config.FirstOf(snap.Back, 20)))
	}
	if len(snap.Let) > 0 {
		var files []string
		for _, l := range snap.Let {
			files = append(files, fmt.Sprintf("%s (%q)", l.Path, l.Entry))
		}
		fmt.Fprintln(os.Stderr, "takt worker windows-run:", config.LetGo(config.FirstOf(files, 20)))
	}
	req.RepoID = ex.StoreID("windows-run")
	req.SnapshotRef = "refs/takt/windows-run"
	if snap.Base != "" {
		if gitship.PushSnapshot(repoRoot, req.RemoteGitURL, req.SnapshotRef+"-base", snap.Base) == nil {
			req.BaseRef, req.BaseBranch = req.SnapshotRef+"-base", snap.BaseBranch
		}
	}
	return gitship.PushSnapshot(repoRoot, req.RemoteGitURL, req.SnapshotRef, snap.SHA)
}

// joinQuotedWords writes argv as takt run's client does: single-quoted
// words for a POSIX shell (one word goes as it is).
func joinQuotedWords(argv []string) string {
	if len(argv) == 1 {
		return argv[0]
	}
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}
