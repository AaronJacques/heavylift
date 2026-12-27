package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/config"
)

// The hook reads takt.yml before the line runs, and takt run reads it again
// when it is the job's turn. The line itself may change it in between: git
// checkout other && ls -la, git pull, git stash, a script, a cd through a
// link. So a line that starts a job says what the hook read, and takt run
// starts the job only when it reads the same.

// jobAt is what the hook goes by for a job: takt.yml's own words for it, and
// the mark of all that decides what runs where.
// The hook and takt run --from-hook both ask here. ok is false where the job
// doesn't count: takt.yml hasn't got it, or stands in a folder above dir.
func jobAt(cfg *config.Config, root, dir, name string) (j config.Job, mark string, ok bool) {
	j, ok = cfg.Job(name)
	abs, err := filepath.Abs(dir)
	if !ok || err != nil || dir == "" || root != abs {
		return j, "", false
	}
	mark = markOf(cfg, name)
	return j, mark, mark != ""
}

// markOf is a hash of everything in cfg that a run of the job goes by. What
// isn't in it is left out by name, so a new key counts until someone decides
// otherwise. Whoever writes takt.yml may look for two that match: it is long.
func markOf(cfg *config.Config, name string) string {
	c, j := *cfg, cfg.Jobs[name]
	c.Move, c.Local, c.Hook, c.Warnings, j.Move = nil, nil, "", nil, nil
	c.With, j.With = realPaths(c.With), realPaths(j.With)
	if c.Dockerfile != "" {
		c.Dockerfile = realPath(c.Dockerfile)
	}
	c.Jobs = map[string]config.Job{name: j}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:20])
}

// realPaths are paths without links and as the disk spells them: a folder
// counts as the same however the shell came to it, by a link or, where case
// makes no difference, by other letters. A link that leads elsewhere now, and
// a folder of the same name in another place, don't.
func realPaths(paths []string) (out []string) {
	for _, p := range paths {
		out = append(out, realPath(p))
	}
	return out
}

func realPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	dir, name := filepath.Dir(p), filepath.Base(p)
	if dir == p || !filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(realPath(dir), spelled(dir, name))
}

// spelled is name as dir lists it.
func spelled(dir, name string) string {
	st, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return name
	}
	entries, _ := os.ReadDir(dir)
	if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name }) {
		return name
	}
	for _, e := range entries {
		if other, err := e.Info(); err == nil && os.SameFile(st, other) {
			return e.Name()
		}
	}
	return name // a folder that can't be listed
}

// Bound is the job name of the takt.yml in dir, for a line the hook wrote with
// --from-hook said, or why takt run must not start it: takt.yml isn't what
// the hook read any more, or the line doesn't say what that was.
func Bound(said, dir, name string) (*config.Job, error) {
	cfg, root, err := config.FindAndLoad(dir)
	return BoundIn(said, dir, name, cfg, root, err)
}

// BoundIn is Bound for a takt.yml that was read already, with what
// config.FindAndLoad gave for it.
func BoundIn(said, dir, name string, cfg *config.Config, root string, err error) (*config.Job, error) {
	const nothing = "Nothing was started. "
	const again = "type your command again, on a line of its own: the hook then goes by what takt.yml says now."
	kind, mark, _ := strings.Cut(said, ":")
	if mark == "" || name == "" || kind != kindTyped && kind != kindSwapped {
		return nil, errors.New("this line doesn't say what takt.yml held when Takt's hook wrote it, as lines from an older Takt don't. " + nothing + "Don't run it again: " + again)
	}
	why := "takt.yml isn't what Takt's hook read when it put the job " + brief(name) + " in place of your command: something changed it since, such as a git checkout, a git pull, a cd or a script earlier on the line. " + nothing
	if err != nil {
		return nil, errors.New(why + "It can't be read now. The error, with text from the repository in it:\n\n  " + quoted(err.Error()))
	}
	j, now, ok := jobAt(cfg, root, dir, name)
	switch {
	case !ok:
		return nil, errors.New(why + "There is no such job here now. To go on, " + again)
	case runsBare(j):
		why += "The job may now run without a container or VM around it, with everything the account there can reach. "
	case now == mark && (Swapped(said) || startsPlainly(cfg, name) != nil):
		return &j, nil
	}
	return nil, errors.New(why + startsLine(&Finding{JobRun: j.Run}) + "If that is what you want, run takt run " + name + ". Otherwise " + again)
}
