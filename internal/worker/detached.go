package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/paths"
)

// JobRuntimeDir returns the per-job runtime directory on the worker where
// detached jobs store req.json (without secrets), output.log, pid, and result.json.
// It stays in the OS's own cache directory when TAKT_CACHE_DIR moves the
// big cache, so a running job is found again after the move; one started
// when every OS used ~/.cache/takt is found there.
func JobRuntimeDir(jobID string, attempt int) string {
	return filepath.Join(paths.DefaultCacheDir(), "jobs", AttemptKey(jobID, attempt))
}

// AttemptKey names a job attempt the way its units, containers, VMs and
// runtime directory do: "<job>-r<attempt>".
func AttemptKey(jobID string, attempt int) string {
	return fmt.Sprintf("%s-r%d", sanitizeUnit(jobID), attempt)
}

// StartDetached persists the non-secret ExecRequest into JobRuntimeDir and
// spawns a detached `takt worker run-detached <dir>` process that survives
// SSH disconnects and coordinator restarts.
func StartDetached(req ExecRequest) error {
	dir := JobRuntimeDir(req.JobID, req.Attempt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir job dir: %w", err)
	}
	sealed := req.SealedSecrets
	diskReq := req
	diskReq.SealedSecrets = "" // Never persist sealed secrets to disk.
	raw, err := json.Marshal(diskReq)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600); err != nil {
		return err
	}
	// Pre-create output.log so immediate attach finds it right away.
	f, err := os.OpenFile(filepath.Join(dir, "output.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = f.Close()
	exe, err := workerExecutable()
	if req.CanaryVersion != "" {
		exe, err = canaryExecutable(req.CanaryVersion)
	}
	if err != nil {
		return err
	}
	return spawnDetachedRunner(exe, dir, req.JobID, req.Attempt, sealed)
}

// RunDetached executes a previously started job directory and writes result.json atomically.
func RunDetached(dir string) int {
	_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	defer leadJob(dir)()
	raw, err := os.ReadFile(filepath.Join(dir, "req.json"))
	if err != nil {
		writeResultFile(dir, ExecResult{ExitCode: 1, InfraError: "read req.json: " + err.Error()})
		return 1
	}
	var req ExecRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeResultFile(dir, ExecResult{ExitCode: 1, InfraError: "parse req.json: " + err.Error()})
		return 1
	}
	if s := os.Getenv("TAKT_SEALED_SECRETS"); s != "" {
		req.SealedSecrets = s
		_ = os.Unsetenv("TAKT_SEALED_SECRETS")
	}

	logFile, err := os.OpenFile(filepath.Join(dir, "output.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		writeResultFile(dir, ExecResult{ExitCode: 1, InfraError: "open output.log: " + err.Error()})
		return 1
	}
	res := RunExec(context.Background(), req, logFile)
	_ = logFile.Sync()
	_ = logFile.Close()
	writeResultFile(dir, res)
	return res.ExitCode
}

func writeResultFile(dir string, res ExecResult) {
	b, _ := json.Marshal(res)
	tmp := filepath.Join(dir, "result.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, "result.json"))
	}
}

// goneSuffix ends the name of the empty file left beside a runtime
// directory that was removed (tidyEnv.checkoutItems).
const goneSuffix = ".gone"

// tookStart says whether this machine took a start of the attempt whose
// runtime directory is dir. A start's first act is that directory, which
// outlives a restart, and once it is tidied away a mark says it was there.
func tookStart(dir string) bool {
	for _, p := range []string{dir, dir + goneSuffix} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

// RunState is what a machine knows of a job attempt.
type RunState string

const (
	RunNone  RunState = "none"    // it never took a start of it
	RunGoing RunState = "running" // its runner is alive
	RunEnded RunState = "ended"   // it has the attempt's result
	RunLost  RunState = "lost"    // it took the start, and has neither
)

// StateOfRun is what this machine knows of the attempt, at once: Attach
// answers only when the attempt has ended.
func StateOfRun(jobID string, attempt int) RunState {
	dir := JobRuntimeDir(jobID, attempt)
	// The runner first: it writes its result before it ends.
	alive := isDetachedRunnerAlive(dir, jobID, attempt)
	switch {
	case fileExists(filepath.Join(dir, "result.json")):
		return RunEnded
	case alive:
		return RunGoing
	case tookStart(dir):
		return RunLost
	}
	return RunNone
}

// removeRecord removes an ended attempt's runtime directory and leaves its
// mark: without it, a coordinator that never heard the answer to its start
// would take the run for one that never was, and start it again.
func removeRecord(ctx context.Context, dir string) error {
	if err := os.WriteFile(dir+goneSuffix, nil, 0o600); err != nil {
		return err
	}
	return removeCache(ctx, dir)
}

// RunnerGone is the InfraError of a job whose detached runner ended
// without writing its result: it was stopped, or its machine restarted.
const RunnerGone = "detached worker exited without result"

// TimedOut is the InfraError of a job its worker stopped at its time limit.
const TimedOut = "timeout"

// Attach streams output.log starting at byte offset until result.json appears
// or ctx is cancelled. Returns (res, true) on completion or (zero, false) if ctx was cancelled.
// Of a job whose runner is gone it first ends what may be left in the Linux VM.
func Attach(ctx context.Context, jobID string, attempt int, offset int64, out io.Writer) (ExecResult, bool) {
	dir := JobRuntimeDir(jobID, attempt)
	logPath := filepath.Join(dir, "output.log")
	resPath := filepath.Join(dir, "result.json")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		// It ran in the per-user install this machine moved from.
		if m, ok := movedJob(jobID, attempt); ok {
			return movedResult(m), true
		}
	}

	pos := offset
	drainLog := func() {
		f, err := os.Open(logPath)
		if err != nil {
			return
		}
		defer f.Close()
		if pos > 0 {
			if _, err := f.Seek(pos, io.SeekStart); err != nil {
				return
			}
		}
		n, _ := io.Copy(out, f)
		pos += n
	}

	var deadSince time.Time
	t := time.NewTicker(150 * time.Millisecond)
	defer t.Stop()
	for {
		drainLog()
		if raw, err := os.ReadFile(resPath); err == nil {
			drainLog()
			var res ExecResult
			if json.Unmarshal(raw, &res) == nil {
				return res, true
			}
		}
		if !isDetachedRunnerAlive(dir, jobID, attempt) {
			if deadSince.IsZero() {
				deadSince = time.Now()
			} else if time.Since(deadSince) > 2*time.Second {
				// Re-check result.json one last time before reporting lost.
				drainLog()
				if raw, err := os.ReadFile(resPath); err == nil {
					var res ExecResult
					if json.Unmarshal(raw, &res) == nil {
						return res, true
					}
				}
				res := ExecResult{ExitCode: 1, InfraError: RunnerGone, NoRun: !tookStart(dir)}
				// A job it handed to the Linux VM goes on there without it, and
				// must not start anywhere else before the VM says that it ended.
				if err := stopAllMarked([]string{dir}); err != nil {
					res.InfraError += "; " + err.Error()
					res.VMGone, res.MayRun = true, true
				}
				return res, true
			}
		} else {
			deadSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return ExecResult{}, false
		case <-t.C:
		}
	}
}

func readPIDFile(dir string) int { return readPID(filepath.Join(dir, "pid")) }

func readPID(file string) int {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}
