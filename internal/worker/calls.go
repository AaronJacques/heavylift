package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/power"
)

// errArgs is what a call answers to arguments it can't take: the
// coordinator and the worker are the same build, so it is a bug.
var errArgs = errors.New("wrong arguments")

// Handler serves the coordinator's calls to the worker named name.
func Handler(name string) http.Handler {
	return link.Handler(Calls(name))
}

// serveCalls is Handler for the worker service, which has the jobs of these
// calls hold Windows awake until ctx ends.
func serveCalls(ctx context.Context, name string) http.Handler {
	go jobsAwake.keep(ctx)
	return Handler(name)
}

// Calls are what the coordinator asks of the worker named name over its
// link. They run in the worker's own process; a job's runner is the one
// thing started apart, so the job outlives a worker restart.
func Calls(name string) map[string]link.Command {
	return map[string]link.Command{
		// probe [fresh]: the machine as it is now; fresh reads its power
		// settings again instead of reusing a recent reading.
		"probe": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			return Probe(name, len(args) == 1 && args[0] == "fresh"), nil
		},
		// start: run the ExecRequest on stdin, detached from the worker.
		"start": func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
			var req ExecRequest
			if err := json.NewDecoder(in).Decode(&req); err != nil {
				return nil, fmt.Errorf("the request: %w", err)
			}
			// A Mac woken by network packet can stay in a dark wake, which
			// macOS ends by sleeping mid-job; starting a job makes it a full wake.
			_ = stayAwake()
			forgetGPUPeak(sanitizeUnit(req.JobID))
			err := StartDetached(req)
			// Now, not at its next look: Windows may sleep in the second a
			// short job ends.
			jobsAwake.look(time.Now())
			return nil, err
		},
		// attach <job> <attempt> <offset>: stream the attempt's log from
		// offset until it ends, and answer its result.
		"attach": func(ctx context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			if len(args) != 3 {
				return nil, errArgs
			}
			attempt, _ := strconv.Atoi(args[1])
			offset, _ := strconv.ParseInt(args[2], 10, 64)
			res, ok := Attach(ctx, args[0], attempt, offset, out)
			if !ok {
				return nil, errors.New("attach interrupted")
			}
			jobsAwake.answered(args[0], attempt, res)
			res.PeakGPUMemMB = max(res.PeakGPUMemMB, gpuPeakMB(sanitizeUnit(args[0])))
			return res, nil
		},
		// run-state <job> <attempt>: whether the attempt was ever started
		// here, still runs or has ended.
		"run-state": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, _ := strconv.Atoi(args[1])
			return StateOfRun(args[0], attempt), nil
		},
		// stop <job>: end all of it. Its output is a list of what it left
		// alone (StopNaming), if anything: a result would be lost where the
		// stop also failed.
		"stop": func(_ context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			unsure, err := StopNaming(args[0])
			if len(unsure) > 0 {
				_ = json.NewEncoder(out).Encode(unsure)
			}
			if err == nil {
				jobsAwake.stopped(args[0])
			}
			return nil, err
		},
		// reap: stop job processes the coordinator no longer runs.
		"reap": func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
			var req ReapRequest
			if err := json.NewDecoder(in).Decode(&req); err != nil {
				return nil, fmt.Errorf("the request: %w", err)
			}
			keep := map[string]bool{}
			for _, k := range req.Keep {
				keep[k] = true
			}
			pinData(req.Owner, req.Data)
			return Reap(keep, time.Duration(req.GraceSec)*time.Second, req.Owner), nil
		},
		// receive-bundle <repo>: fetch the snapshot bundle on stdin.
		"receive-bundle": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			return nil, receiveBundle(args[0], in)
		},
		// mirror-haves <repo>: the newest snapshots the mirror of repo has,
		// so the coordinator sends only what is new.
		"mirror-haves": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 || !gitship.ValidRepoID.MatchString(args[0]) {
				return nil, errArgs
			}
			haves := gitship.Haves(gitship.MirrorDir("", args[0]), 64)
			if haves == nil {
				haves = []string{}
			}
			return haves, nil
		},
		// receive-snapshot <repo> <ref>=<sha>...: fetch the bundle on stdin,
		// if any, into the mirror of repo, then point each ref at its
		// commit: refs whose commits the mirror had already aren't in the
		// bundle.
		"receive-snapshot": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) < 2 {
				return nil, errArgs
			}
			return nil, receiveSnapshot(args[0], args[1:], in)
		},
		// collect-artifacts <repo> <job> <work-dir> <pattern>...: a gzipped
		// tar of the matching files.
		"collect-artifacts": func(_ context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			if len(args) < 4 {
				return nil, errArgs
			}
			defer holdAwakeWhile()()
			err := collectArtifacts(args[0], args[1], args[2], args[3:], out)
			if err == nil || errors.Is(err, errNotPacked) { // that is all there is
				jobsAwake.sentArtifacts(args[1])
			}
			return nil, err
		},
		// The data folders of jobs (data.go). <side> is host or vm: where on
		// this machine. The files of one come as its manifest names them.
		//
		// data-missing <side> [folder [extra-bytes]]: what of the manifest
		// on stdin isn't here, a line each: hash, bytes that came already.
		"data-missing": func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			defer holdAwakeWhile()()
			if inVM(args) {
				return nil, vmDataMissing(ctx, args, in, out)
			}
			_, err := dataMissing(args, math.MaxUint64, in, out)
			return nil, err
		},
		// data-put <side>: store the files in the pack on stdin, or answer
		// that too many are on their way.
		"data-put": func(ctx context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			defer holdAwakeWhile()()
			if inVM(args) && len(args) == 1 {
				return vmDataPut(ctx, in)
			}
			return dataPut(args, in)
		},
		// data-commit <side> [folder]: the manifest on stdin is here whole
		// now; if not, what is missing, as data-missing says it.
		"data-commit": func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			defer holdAwakeWhile()()
			if inVM(args) {
				return vmDataCommit(ctx, args, in, out)
			}
			return dataCommit(args, in, out)
		},
		// data-verify <side>: read every file of the manifest on stdin.
		"data-verify": func(ctx context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			defer holdAwakeWhile()()
			if inVM(args) && len(args) == 1 {
				return vmDataVerify(ctx, in)
			}
			return dataVerify(ctx, args, in)
		},
		"fetch-canary": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			return nil, FetchCanary(args[0])
		},
		"sleep": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, sleepSoon()
		},
		// send-wake <mac> <broadcast>: wake a machine on this one's network.
		"send-wake": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			return nil, power.Wake(args[0], args[1], "255.255.255.255")
		},
		"stay-awake": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, stayAwake()
		},
		// role fallback|regular: a fallback Mac stays awake only for jobs.
		"role": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			return nil, ApplyRole(args[0])
		},
		// capabilities key=on|off...: what the machine runs besides
		// containers; answers what it applied, a line each.
		"capabilities": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			return applyCapabilityArgs(args)
		},
		// interactive on|off: optional memory to keep in MB on stdin.
		"interactive": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
				return nil, errArgs
			}
			var keepMB int
			if in != nil {
				err := json.NewDecoder(io.LimitReader(in, 64)).Decode(&keepMB)
				if err != nil && !errors.Is(err, io.EOF) || keepMB < 0 {
					return nil, errArgs
				}
			}
			return ApplyInteractive(args[0] == "on", keepMB), nil
		},
		// windows-vm start (the spec on stdin, its log streamed) or
		// windows-vm stop <job> <attempt>.
		"windows-vm": func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			switch {
			case len(args) == 1 && args[0] == "start":
				// A VM that didn't start says why in its answer, not as
				// the call's error, which means the link failed.
				var spec WinVMStart
				if err := json.NewDecoder(in).Decode(&spec); err != nil {
					return WinVMStarted{Err: "the spec: " + err.Error()}, nil
				}
				ctx, cancel := context.WithTimeout(ctx, 5*time.Minute+WinSetupBudget(spec))
				defer cancel()
				started, err := StartWindowsVM(ctx, spec, out)
				if err != nil {
					started.Err = err.Error()
					var se *WinSetupError
					if errors.As(err, &se) {
						started.SetupFailed, started.SetupCached = true, se.Cached
					}
				}
				return started, nil
			case len(args) == 3 && args[0] == "stop":
				attempt, _ := strconv.Atoi(args[2])
				StopWindowsVM(args[1], attempt)
				return nil, nil
			}
			return nil, errArgs
		},
		"windows-image-retry": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, RetryWindowsImage()
		},
	}
}

// ReapRequest is what the coordinator sends to reap: the attempts it still
// runs ("<job>-r<attempt>"), the age under which attempts are spared, the
// coordinator's id, and the data sets its waiting and running jobs need
// ("<side>/<id>"): empty for none, nil from a coordinator too old to say.
type ReapRequest struct {
	Keep     []string `json:"keep"`
	GraceSec int      `json:"grace_sec"`
	Owner    string   `json:"owner"`
	Data     []string `json:"data"`
}
