package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// remote is how the coordinator reaches one worker machine: calls over the
// link its worker dialed in on. A machine that isn't connected answers
// every call with link.ErrNotConnected.
type remote struct {
	hub  *link.Hub
	name string
}

func (c *Coordinator) remoteFor(m model.Machine) remote {
	return remote{hub: c.hub, name: m.Name}
}

// Probe reads the machine's specs and live numbers; fresh detects its power
// settings again instead of reusing a recent reading.
func (r remote) Probe(ctx context.Context, fresh bool) (model.Machine, error) {
	args := []string{"probe"}
	if fresh {
		args = append(args, "fresh")
	}
	var m model.Machine
	if err := r.hub.Call(ctx, r.name, args, nil, nil, &m); err != nil {
		return model.Machine{}, err
	}
	return m, nil
}

func (r remote) StartDetachedJob(ctx context.Context, req worker.ExecRequest) error {
	body, _ := json.Marshal(req)
	return r.hub.Call(ctx, r.name, []string{"start"}, bytes.NewReader(body), nil, nil)
}

// AttachJob streams an attempt's log from offset to out until it ends, and
// returns its result.
func (r remote) AttachJob(ctx context.Context, jobID string, attempt int, offset int64, out io.Writer) worker.ExecResult {
	var res worker.ExecResult
	args := []string{"attach", jobID, strconv.Itoa(attempt), strconv.FormatInt(offset, 10)}
	if err := r.hub.Call(ctx, r.name, args, nil, out, &res); err != nil {
		return worker.ExecResult{ExitCode: 1, InfraError: "link: " + err.Error()}
	}
	return res
}

// RunState asks at once what the worker knows of an attempt. A worker from
// before the call refuses it.
func (r remote) RunState(ctx context.Context, jobID string, attempt int) (worker.RunState, error) {
	var state worker.RunState
	err := r.hub.Call(ctx, r.name, []string{"run-state", jobID, strconv.Itoa(attempt)}, nil, nil, &state)
	return state, err
}

// StopJob has the worker end a job, and names what it left alone, as it can't
// tell whether the job started it (worker.StopNaming). A worker from before
// that says nothing of it, or has it in its error.
func (r remote) StopJob(ctx context.Context, jobID string) (unsure []string, err error) {
	var out bytes.Buffer
	err = r.hub.Call(ctx, r.name, []string{"stop", jobID}, nil, &out, nil)
	_ = json.Unmarshal(out.Bytes(), &unsure)
	return unsure, err
}

// ReapJobs stops the job attempts that aren't in keep, and names the data
// sets jobs need, as <side>/<id>: data is never nil, which would say this
// coordinator is too old to know (worker.ReapRequest).
func (r remote) ReapJobs(ctx context.Context, keep, data []string, grace time.Duration, owner string) (worker.ReapResult, error) {
	if data == nil {
		data = []string{}
	}
	body, _ := json.Marshal(worker.ReapRequest{Keep: keep, GraceSec: int(grace.Seconds()), Owner: owner, Data: data})
	var res worker.ReapResult
	err := r.hub.Call(ctx, r.name, []string{"reap"}, bytes.NewReader(body), nil, &res)
	return res, err
}

// ReceiveBundle fetches a snapshot bundle into the worker's mirror of repoID.
func (r remote) ReceiveBundle(ctx context.Context, repoID string, bundle io.Reader) error {
	return r.hub.Call(ctx, r.name, []string{"receive-bundle", repoID}, bundle, nil, nil)
}

// MirrorHaves lists the newest snapshots the worker's mirror of repoID has.
// A worker from before the call refuses it.
func (r remote) MirrorHaves(ctx context.Context, repoID string) ([]string, error) {
	var haves []string
	err := r.hub.Call(ctx, r.name, []string{"mirror-haves", repoID}, nil, nil, &haves)
	return haves, err
}

// ReceiveSnapshot fetches bundle (which may be empty) into the worker's
// mirror of repoID and points each ref=sha of refs at its commit.
func (r remote) ReceiveSnapshot(ctx context.Context, repoID string, refs []string, bundle io.Reader) error {
	return r.hub.Call(ctx, r.name, append([]string{"receive-snapshot", repoID}, refs...), bundle, nil, nil)
}

// CollectArtifacts returns a gzipped tar of the files matching patterns in
// job jobID's checkout of repoID on the worker, or in workDir for a job
// that ran in place.
func (r remote) CollectArtifacts(ctx context.Context, repoID, jobID, workDir string, patterns []string) ([]byte, error) {
	var out bytes.Buffer
	err := r.hub.Call(ctx, r.name, append([]string{"collect-artifacts", repoID, jobID, workDir}, patterns...), nil, &out, nil)
	return out.Bytes(), err
}
