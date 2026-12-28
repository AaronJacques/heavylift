package coord

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/container"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// A job identical to one already queued or running attaches to it instead
// of running again: it shares that job's run, its result and its
// artifacts, which its own client writes into its own checkout. Identical
// means the same code (GitCommit, the snapshot of the submitter's working
// tree, uncommitted and untracked files included), run the same way: the
// same command, in the same subdirectory, with the same prepare step,
// features, environment, Windows image and artifact patterns, the same
// snapshots of the repositories it builds against (--with) in the same
// places, and data folders with the same files in them.

// dedupeKey is what makes two jobs one run, or "" when j never shares one:
// without a snapshot there is no code identity, and a --here job runs in
// its own working directory as it is.
func dedupeKey(j model.Job) string {
	if j.Command == "" || j.GitCommit == "" || j.Here {
		return ""
	}
	arts := slices.Clone(j.Artifacts)
	slices.Sort(arts)
	arts = slices.Compact(arts)
	key := strings.Join([]string{
		j.Command,
		j.GitCommit,
		j.PrepareCmd,
		j.Canary,
		strings.Join(j.Needs.Features, ","),
		strings.Join(j.Env, "\x01"),
		filepath.ToSlash(filepath.Clean("/" + j.WorkSubdir)),
		strings.Join(arts, "\x01"),
	}, "\x00")
	if j.WindowsDeclared() { // another Windows image is another run
		key += "\x00" + j.WindowsSetup + "\x00" + strings.Join(j.WindowsEnv, "\x01")
	}
	// A machine default lives outside the snapshot: two submitters, or one
	// whose default changed, may pick different containers for the same code.
	if c := j.Container; container.IsMachineDefault(c) {
		// What the default sets; encoding/json writes Env's keys sorted.
		spec, _ := json.Marshal([]any{c.Source, c.Image, c.User, c.GPU, c.Env})
		key += "\x00default\x00" + string(spec)
	}
	if len(j.With) > 0 { // the code it builds against, and where it sits
		key += "\x00with\x00" + j.RepoPath
		for _, w := range j.With {
			key += "\x00" + w.Path + "\x01" + w.Commit
		}
	}
	if len(j.Data) > 0 { // and what it reads: other pictures are another run
		data := slices.Clone(j.Data)
		slices.SortFunc(data, func(a, b model.DataSet) int { return strings.Compare(a.Path, b.Path) })
		key += "\x00data"
		for _, d := range data {
			key += "\x00" + d.Path + "\x01" + d.ID
		}
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// checkWith refuses a job whose --with repositories a worker couldn't
// place safely: names that leave the coordinator's repos directory or the
// job's root. A --here job runs where it is, so it drops them.
func checkWith(j *model.Job) error {
	if j.Here || j.SnapshotRef == "" {
		// The repositories are where they are already; the job still
		// learns where (TAKT_WITH_<NAME>), as in any other job.
		j.With, j.RepoPath = nil, ""
		for _, d := range j.WithDirs {
			if !filepath.IsAbs(d) && j.WorkDir != "" {
				d = filepath.Join(j.WorkDir, d)
			}
			j.Env = append(j.Env, model.WithEnvName(filepath.ToSlash(filepath.Clean(d)))+"="+filepath.Clean(d))
		}
		return nil
	}
	beside := false
	for _, w := range j.With {
		beside = beside || !w.Submodule
	}
	if !beside {
		j.RepoPath = "" // no other repository, or only submodules: the checkout is the job's root
	} else if !gitship.ValidPlace(j.RepoPath) {
		return fmt.Errorf("bad place %q for the job's checkout", j.RepoPath)
	}
	places := map[string]bool{j.RepoPath: true}
	for _, w := range j.With {
		// a submodule sits inside the job's checkout, any other repository beside it
		inside := !w.Submodule || j.RepoPath == "" || strings.HasPrefix(w.Path, j.RepoPath+"/")
		if !gitship.ValidRepoID.MatchString(w.RepoID) || !gitship.ValidSnapRef.MatchString(w.SnapshotRef) ||
			!gitship.ValidPlace(w.Path) || places[w.Path] || !inside {
			return fmt.Errorf("bad --with repository %q at %q", w.RepoID, w.Path)
		}
		places[w.Path] = true
	}
	return nil
}

// attachReason says, in the attached job's reason and to its submitter,
// which job it shares and where that one came from. It names no state:
// the reason stays on the job while the shared one goes from queued to
// running, and "already queued" read as stale once it had started.
func attachReason(dup model.Job) string {
	s := "identical to job " + dup.ID
	if dup.WorkDir != "" {
		s += ", submitted from " + dup.WorkDir
		if dup.Submitter != "" {
			s += " on " + dup.Submitter
		}
	}
	return s + "; sharing its result and artifacts"
}

// attachedToLocked are the jobs still waiting on the run of job id.
func (c *Coordinator) attachedToLocked(id string) []model.Job {
	active, _ := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
	var out []model.Job
	for _, j := range active {
		if j.AttachedTo == id {
			out = append(out, j)
		}
	}
	slices.SortStableFunc(out, func(a, b model.Job) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// releaseAttachedLocked frees the jobs attached to orig, which ended
// without a result to share (cancelled, or failed before it ran): the
// first runs on its own and the others attach to it, so each submitter
// still gets the run it asked for.
func (c *Coordinator) releaseAttachedLocked(orig model.Job) {
	attached := c.attachedToLocked(orig.ID)
	if len(attached) == 0 {
		return
	}
	why := "job " + orig.ID + " it shared ended (" + orig.Reason + ")"
	lead := attached[0]
	lead.AttachedTo = ""
	lead.State = model.StateQueued
	lead.Machine, lead.VM = "", ""
	lead.LogPath = filepath.Join(c.logsDir, lead.ID+".log")
	lead.Reason = why + "; running it on its own"
	_ = c.store.SaveJob(lead)
	for _, aj := range attached[1:] {
		aj.AttachedTo = lead.ID
		aj.State = model.StateQueued
		aj.Machine, aj.VM = "", ""
		aj.LogPath = lead.LogPath
		aj.Reason = why + "; " + attachReason(lead)
		_ = c.store.SaveJob(aj)
	}
	c.triggerTick()
}

// settleAttachedLocked sees to it that each attached job shares a run that goes on,
// before a new coordinator follows any: an earlier version attached jobs to
// attached ones too, which outlived the run they shared, and a coordinator
// that stopped just as a run ended may not have ended the jobs attached to
// it. One whose run goes on is attached to that, and one whose run ended by
// itself ends as that did; the others get a run, as when it is cancelled.
func (c *Coordinator) settleAttachedLocked() {
	active, _ := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
	over := map[string]model.Job{}
	for _, j := range active {
		if j.AttachedTo == "" {
			continue
		}
		orig, seen := model.Job{AttachedTo: j.AttachedTo}, map[string]bool{j.ID: true}
		for orig.AttachedTo != "" && !seen[orig.AttachedTo] {
			id := orig.AttachedTo
			seen[id] = true
			var ok bool
			if orig, ok, _ = c.store.GetJob(id); !ok {
				orig = model.Job{ID: id, State: model.StateCancelled, Reason: "Takt no longer has it"}
			}
		}
		if orig.ID != j.AttachedTo {
			j.AttachedTo, j.State, j.Machine, j.VM = orig.ID, orig.State, orig.Machine, orig.VM
			if orig.State.Terminal() {
				j.State = model.StateQueued // until it is released below
			}
			j.LogPath, j.Reason = orig.LogPath, attachReason(orig)
			_ = c.store.SaveJob(j)
		}
		if orig.State.Terminal() && !c.takeResultLocked(j, orig) {
			over[orig.ID] = orig
		}
	}
	for _, orig := range over {
		if orig.Reason == "" {
			orig.Reason = string(orig.State)
		}
		fmt.Fprintf(os.Stderr, "takt: jobs still shared the run of job %s, which is over; they get one of their own\n", orig.ID)
		c.releaseAttachedLocked(orig)
	}
}

// takeResultLocked ends attached job aj as orig did, whose run is over, and
// says whether it could: the run must have ended by itself, and its artifacts,
// when aj wants them, still be here, where orig's client fetches them.
func (c *Coordinator) takeResultLocked(aj, orig model.Job) bool {
	// One that failed before it got a machine had no run.
	if orig.State != model.StateDone && orig.State != model.StateFailed || orig.Machine == "" {
		return false
	}
	if len(aj.Artifacts) > 0 && orig.ArtifactsMissing == "" {
		data, err := os.ReadFile(c.artifactPath(orig.ID))
		if err != nil {
			return false
		}
		if err := c.shareArtifacts(aj, data); err != nil {
			fmt.Fprintf(os.Stderr, "takt: artifacts of %s for attached job %s: %v\n", orig.ID, aj.ID, err)
			if !errors.As(err, new(leftOut)) { // a run of its own would leave them out again
				return false
			}
		}
	}
	aj = endedAs(aj, orig)
	_ = c.store.SaveJob(aj)
	fmt.Fprintf(os.Stderr, "takt: job %s ends as job %s did, whose run it shared\n", aj.ID, orig.ID)
	go c.notifyWaiters(aj)
	return true
}

// endedAs is attached job aj once the run of orig that it shared has ended.
func endedAs(aj, orig model.Job) model.Job {
	aj.State, aj.ExitCode = orig.State, orig.ExitCode
	aj.PeakMemMB, aj.PeakGPUMemMB = orig.PeakMemMB, orig.PeakGPUMemMB
	aj.Machine, aj.VM = orig.Machine, orig.VM
	if len(aj.Artifacts) > 0 {
		aj.ArtifactsMissing = orig.ArtifactsMissing
	}
	aj.FailHints = orig.FailHints
	if orig.Reason != "" {
		aj.Reason = orig.Reason + " (in job " + orig.ID + ", whose run it shared)"
	}
	// It ran as the job it attached to: without that job's start, its
	// duration came out as the time since year 1.
	aj.StartedAt, aj.EndedAt = orig.StartedAt, orig.EndedAt
	return aj
}

// endAttachedLocked ends the jobs attached to orig as orig ended, when its
// run would end theirs the same way (it ran out of its time).
func (c *Coordinator) endAttachedLocked(orig model.Job) {
	for _, aj := range c.attachedToLocked(orig.ID) {
		aj.State = orig.State
		aj.ExitCode = orig.ExitCode
		aj.WasteCause = orig.WasteCause
		aj.Reason = orig.Reason + " (in job " + orig.ID + ", whose run it shared)"
		aj.StartedAt = orig.StartedAt
		aj.EndedAt = orig.EndedAt
		_ = c.store.SaveJob(aj)
		go c.notifyWaiters(aj)
	}
}

// shareArtifacts gives attached job aj the artifacts of the run it shared,
// as if it had made them: kept under its own id for its client to write
// into its own checkout, or written there by a coordinator that runs as
// the submitter (keepsArtifacts).
func (c *Coordinator) shareArtifacts(aj model.Job, data []byte) error {
	if len(data) == 0 || len(aj.Artifacts) == 0 || aj.Here || aj.WorkDir == "" {
		return nil
	}
	if st, err := os.Stat(aj.WorkDir); !c.keepsArtifacts(aj) && (err != nil || !st.IsDir()) {
		return fmt.Errorf("%s isn't a folder here", aj.WorkDir)
	}
	_, _, err := c.putArtifacts(aj, data)
	return err
}
