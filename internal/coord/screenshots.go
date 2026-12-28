package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// A failed browser test (Rails system tests, Capybara) saves screenshots
// in the job's checkout on its worker and names them in its log, where the
// agent that ran it can't open them. Takt brings back the ones the end of
// the log names, at most maxFailScreenshots, as artifacts, with what the
// job declared (--artifact) itself.

// maxFailScreenshots bounds how many screenshots one failed job brings back.
const maxFailScreenshots = 10

// screenshotPath matches a screenshot or page dump a failed test names:
// "[Screenshot Image]: /work/tmp/screenshots/failures_test_x.png",
// "Image screenshot: file:///app/tmp/capybara/screenshot_1.png". Group 1
// is its path from tmp/ on, which is how it lies in the checkout.
var screenshotPath = regexp.MustCompile(`(?:^|[\s/'"(\[=:])(tmp/(?:screenshots|capybara)/[^\s'"()\[\]*?]+\.(?:png|jpe?g|html))`)

// screenshotPaths are the screenshots a log names, relative to the
// directory the job was submitted from, at most maxFailScreenshots, each
// once, in the order the log names them.
func screenshotPaths(log string) []string {
	var out []string
	for _, m := range screenshotPath.FindAllStringSubmatch(log, -1) {
		p := path.Clean(m[1])
		if strings.Contains(p, "..") || slices.Contains(out, p) {
			continue
		}
		out = append(out, p)
		if len(out) == maxFailScreenshots {
			break
		}
	}
	return out
}

// ArtifactRetryFor is how long Takt tries to bring a job's artifacts back
// over a link that drops.
var ArtifactRetryFor = 10 * time.Minute

// bringBackArtifacts collects j's artifacts from m, and shots, which its log
// names, says in its log what came back, and returns the files and the tarball
// for the jobs attached to it. When they don't come back, the job says so
// (ArtifactsMissing). nothing says which of j's artifacts brought no file, ""
// when each brought one.
func (c *Coordinator) bringBackArtifacts(ctx context.Context, m model.Machine, j model.Job, shots []string, logFile io.Writer) (collected []string, data []byte, nothing string) {
	declared := j.Artifacts
	j.Artifacts = slices.Concat(declared, shots)
	if len(j.Artifacts) == 0 || j.Here || j.WorkDir == "" {
		return nil, nil, ""
	}
	ctx, cancel := c.commandEnded(ctx, j)
	defer cancel()
	collected, kept, data, err := c.collectOverLink(ctx, m, j, logFile)
	if c.isStopping() {
		return nil, nil, "" // the next coordinator attaches again and collects them
	}
	if err != nil {
		_, _ = fmt.Fprintf(logFile, "\ntakt: warning collecting artifacts: %v\n", err)
		// Only what must stay as it is wasn't written: the others came back.
		if len(collected) == 0 || !errors.As(err, new(leftOut)) {
			c.noteArtifactsMissing(j, err)
		}
	}
	switch {
	case len(collected) > 0 && kept:
		_, _ = fmt.Fprintf(logFile, "\ntakt: %d artifact(s) ready for %s: %s (takt run and takt wait write them there; takt artifacts %s does for a detached job)\n", len(collected), j.WorkDir, strings.Join(collected, ", "), j.ID)
	case len(collected) > 0:
		_, _ = fmt.Fprintf(logFile, "\ntakt: collected %d artifact(s): %s\n", len(collected), strings.Join(collected, ", "))
	}
	if err == nil || errors.As(err, new(leftOut)) {
		if names, gits, err := artifactNames(data); err == nil {
			if len(gits) > 0 {
				_, _ = fmt.Fprintf(logFile, "\ntakt: left out %s: artifacts never bring git's own files back, which would replace those of your repository\n", someOf(gits))
			}
			if nothing = broughtNothing(declared, names); nothing != "" {
				_, _ = fmt.Fprintf(logFile, "\ntakt: %s\n", nothing)
			}
		}
	}
	return collected, data, nothing
}

// someOf lists names, but no more than a line takes.
func someOf(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// broughtNothing says which of a job's artifact patterns none of names, the
// files that came back, is there for: neither a match itself nor in a folder
// that is. It gives no reason, as the worker's answer has none. What exclude
// keeps from being written did come back.
func broughtNothing(patterns, names []string) string {
	came := map[string]bool{} // the files, and the folders they are in
	for _, n := range names {
		for n = filepath.ToSlash(n); !came[n]; n = path.Dir(n) {
			came[n] = true
		}
	}
	var none []string
	for _, p := range patterns {
		// Workers take /out for ./out, and a Windows one \ for a slash.
		if !matchesAny(path.Clean("./"+p), came) && !matchesAny(path.Clean("./"+strings.ReplaceAll(p, `\`, "/")), came) && !slices.Contains(none, p) {
			none = append(none, p)
		}
	}
	switch len(none) {
	case 0:
		return ""
	case 1:
		return "no file came back for artifact " + none[0]
	}
	return "no file came back for artifacts " + strings.Join(none, ", ")
}

func matchesAny(pattern string, names map[string]bool) bool {
	for n := range names {
		if ok, _ := path.Match(pattern, n); ok {
			return true
		}
	}
	return false
}

// commandEnded records that j's command ended, and how (j.Result), and its
// artifacts come back next, which its timeout doesn't count, and returns
// the context to collect them with: ctx without its deadline, that
// cancelling the job and stopping the coordinator end.
func (c *Coordinator) commandEnded(ctx context.Context, j model.Job) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		cancel()
		return ctx, cancel
	}
	cur, ok := c.updateRunLocked(j, func(cur *model.Job) {
		if cur.CommandEndedAt.IsZero() { // else the last coordinator noted it
			cur.CommandEndedAt = time.Now()
		}
		cur.Result = j.Result
	})
	if !ok {
		if cur.ID != "" { // over, or on its next attempt
			cancel()
		}
		return ctx, cancel
	}
	c.cancels[j.ID] = cancel
	if cur.Result != nil && cur.Result.ExitCode != 0 {
		c.failGroupLocked(cur) // now, not once its artifacts are here
	}
	return ctx, cancel
}

// collectOverLink is collectArtifacts that waits for m's link and tries
// again when it drops, for ArtifactRetryFor.
func (c *Coordinator) collectOverLink(ctx context.Context, m model.Machine, j model.Job, logFile io.Writer) (files []string, kept bool, data []byte, err error) {
	deadline := time.Now().Add(ArtifactRetryFor)
	for said := false; ; {
		files, kept, data, err = c.collectArtifacts(ctx, m, j)
		if !link.LinkFailed(err) || ctx.Err() != nil {
			return files, kept, data, err
		}
		if !said {
			said = true
			_, _ = fmt.Fprintf(logFile, "\ntakt: the link to %s dropped while the job's artifacts came back; they follow once it reconnects\n", c.hostOf(m).Name)
		}
		// A moment first: a link that just broke can still look connected.
		select {
		case <-ctx.Done():
			return nil, false, nil, err
		case <-time.After(time.Second):
		}
		if !c.waitLinked(ctx, m.Name, time.Until(deadline)) {
			return nil, false, nil, err
		}
	}
}

// noteArtifactsMissing records why the artifacts j declared didn't come back.
func (c *Coordinator) noteArtifactsMissing(j model.Job, err error) {
	c.updateRun(j, func(cur *model.Job) {
		if len(cur.Artifacts) > 0 {
			cur.ArtifactsMissing = err.Error()
		}
	})
}

// failedRunArtifacts brings back what a failed job declared and the
// screenshots its log names. wanted is its artifact patterns with those
// screenshots added; hints say how to get the screenshots that didn't come
// back. A --here job ran in its own checkout, where they already are.
func (c *Coordinator) failedRunArtifacts(ctx context.Context, m model.Machine, j model.Job, tail string, logFile io.Writer) (data []byte, wanted, hints []string) {
	if j.Here || j.WorkDir == "" {
		return nil, j.Artifacts, nil
	}
	shots := screenshotPaths(tail)
	wanted = slices.Clone(j.Artifacts)
	for _, s := range shots {
		if !slices.Contains(wanted, s) {
			wanted = append(wanted, s)
		}
	}
	if len(wanted) == 0 {
		return nil, nil, nil
	}
	// What it declared and didn't make is only in its log: a run that fails
	// often makes no report.
	collected, data, _ := c.bringBackArtifacts(ctx, m, j, wanted[len(j.Artifacts):], logFile)
	var missing []string
	for _, s := range shots {
		if !slices.Contains(collected, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		hints = append(hints, fmt.Sprintf("the log names screenshots Takt couldn't bring back (%s): run it again with --artifact '%s/*'", missing[0], path.Dir(missing[0])))
	}
	return data, wanted, hints
}

// logTail is the last n bytes of the log at path, "" when there is none.
func logTail(path string, n int64) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		if _, err := f.Seek(st.Size()-n, io.SeekStart); err != nil {
			return ""
		}
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return string(b)
}
