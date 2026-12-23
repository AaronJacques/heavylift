package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// A job finds its data folders in its checkout, where the project has them.
// A container gets this machine's own files, read-only. Any other job could
// write to those, so it gets a copy, which goes again before the job's
// artifacts are collected: those are read into memory.

// dataTree is a data folder a container job mounts: Tree, at Path in its
// checkout.
type dataTree struct {
	Path string `json:"path"`
	Tree string `json:"tree"`
}

// jobData are a job's data folders while it uses them: nothing removes them.
type jobData []heldSet

type heldSet struct {
	model.DataSet
	use *dataset.InUse
}

// holdData takes the data folders of req. That comes before anything that may
// tidy the disk for the job.
func holdData(req ExecRequest) (jobData, error) {
	var held jobData
	for _, d := range req.Data {
		if !dataset.ValidID(d.ID) || !dataset.ValidPath(d.Path) || !gitship.ValidPlace(d.Path) {
			held.release()
			return nil, fmt.Errorf("bad data folder %q", d.Path)
		}
		use, err := dataStore(cacheRoot()).Use(d.ID)
		if err != nil {
			held.release()
			return nil, dataUnusable(d.Path, err)
		}
		held = append(held, heldSet{d, use})
	}
	return held, nil
}

func (h jobData) release() {
	for _, s := range h {
		s.use.Release()
	}
}

// dataUnusable words why the data folder path can't be used. Only sending it
// again brings back what is gone; anything else, a person has to look at.
func dataUnusable(path string, err error) error {
	var damaged *dataset.DamagedError
	switch {
	case errors.As(err, &damaged):
		files := fmt.Sprintf("%d files", damaged.Files)
		if damaged.Files == 1 {
			files = "1 file"
		}
		return fmt.Errorf("%s on %s was changed outside Takt (%s): run it again, and Takt sends them again", path, tidyMachineName(), files)
	case errors.Is(err, dataset.ErrNoSet):
		return fmt.Errorf("%s isn't on %s any more: run it again, and Takt sends it again", path, tidyMachineName())
	}
	return fmt.Errorf("%s on %s: %w", path, tidyMachineName(), err)
}

// trees are the folders to mount, every file's size and time looked at.
func (h jobData) trees(out io.Writer) ([]dataTree, error) {
	var trees []dataTree
	for _, s := range h {
		start := time.Now()
		dir, err := s.use.Tree()
		if err != nil {
			return nil, dataUnusable(s.Path, err)
		}
		trees = append(trees, dataTree{Path: s.Path, Tree: dir})
		sayData(out, "%s: mounted read-only (%d files, %s, checked in %.1fs)", s.Path, len(s.use.Manifest.Files), model.DataSize(s.use.Manifest.Bytes()), time.Since(start).Seconds())
	}
	return trees, nil
}

func sayData(out io.Writer, format string, args ...any) {
	if out != nil {
		fmt.Fprintf(out, "takt: "+format+"\n", args...)
	}
}

// copyTo puts a copy of each folder in its place in the checkout at repoRoot,
// in the job's root, for this job alone. remove takes them away again,
// whatever became of them. bad is how the job ends when that didn't work.
func (h jobData) copyTo(ctx context.Context, root, repoRoot string, out io.Writer) (remove func(), bad *ExecResult) {
	done := 0
	remove = func() {
		in, _ := filepath.Rel(root, repoRoot)
		for _, s := range h[:done] {
			if err := removeDataCopy(root, path.Join(filepath.ToSlash(in), s.Path)); err != nil {
				sayData(out, "couldn't remove this job's copy of %s: %v", s.Path, err)
			}
		}
	}
	for _, s := range h {
		start := time.Now()
		if err := roomForCopy(s); err != nil {
			remove()
			return nil, &ExecResult{ExitCode: 1, InfraError: err.Error()}
		}
		place, err := emptyDataPlace(repoRoot, s.Path)
		if err != nil {
			remove()
			return nil, &ExecResult{ExitCode: 1, FailReason: err.Error()}
		}
		done++
		verified, err := s.use.Copy(ctx, place)
		if err != nil {
			remove()
			return nil, &ExecResult{ExitCode: 1, InfraError: dataUnusable(s.Path, err).Error()}
		}
		how := "copied for this job"
		if verified {
			how += ", every file verified"
		}
		sayData(out, "%s: %s (%d files, %s, %.1fs)", s.Path, how, len(s.use.Manifest.Files), model.DataSize(s.use.Manifest.Bytes()), time.Since(start).Seconds())
	}
	return remove, nil
}

// roomForCopy refuses a copy that would fill the disk. A Mac's disk keeps a
// copy's files once until the job changes them.
func roomForCopy(s heldSet) error {
	need := uint64(s.use.Manifest.Bytes())
	free, size, ok := dataDisk()
	if runtime.GOOS == "darwin" || !ok || free >= need+size/100*minFreePercent {
		return nil
	}
	return fmt.Errorf("%s has %s free; this job's copy of %s needs %s and Takt leaves %d%% free", tidyMachineName(), fmtBytes(free), s.Path, fmtBytes(need), minFreePercent)
}

// emptyDataPlace makes place, a data folder's path in the checkout at root,
// an empty folder there. What the repository tracks in it makes way for the
// data. It never follows a link: the repository could point it anywhere on
// this machine.
func emptyDataPlace(root, place string) (string, error) {
	dir, full := root, filepath.Join(root, filepath.FromSlash(place))
	for part := range strings.SplitSeq(place, "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		rel, _ := filepath.Rel(root, dir)
		switch {
		case info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0: // irregular: a junction on Windows
			return "", fmt.Errorf("the data folder %s can't be put in the checkout: %s is a link there", place, filepath.ToSlash(rel))
		case dir == full:
			if err := os.RemoveAll(dir); err != nil {
				return "", err
			}
		case !info.IsDir():
			return "", fmt.Errorf("the data folder %s can't be put in the checkout: %s is a file there", place, filepath.ToSlash(rel))
		}
	}
	return full, os.MkdirAll(full, 0o755)
}

// removeDataCopy removes the copy at place in a job's root. The job may have
// put a link anywhere, also where its root was, and taken away the right to
// remove things: no link is followed, and only folders inside the root change
// their mode. Windows removes no file a program still has open, as a virus
// scanner may for a moment.
func removeDataCopy(root, place string) error {
	dir, err := openFolder(filepath.Dir(root), path.Join(filepath.Base(root), path.Dir(place)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer dir.Close()
	name := path.Base(place)
	aside := name + removedData
	remove := func() error {
		if err := dir.RemoveAll(aside); err != nil {
			return err
		}
		// Out of the way first: what is still being removed is nobody's data
		// folder, and another attempt's may come.
		if err := dir.Rename(name, aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return dir.RemoveAll(name) // Windows moves no folder with an open file in it
		}
		return dir.RemoveAll(aside)
	}
	for try := 1; ; try++ {
		if err = remove(); err == nil || try == 5 || try > 1 && runtime.GOOS != "windows" {
			return err
		}
		makeRemovable(dir, name)
		makeRemovable(dir, aside)
		if try > 1 {
			time.Sleep(2500 * time.Millisecond)
		}
	}
}

// removedData ends the name of a copy that is being removed.
const removedData = ".takt-removed"

// openFolder opens folder rel under base, each part of it a real folder.
func openFolder(base, rel string) (*os.Root, error) {
	dir, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(path.Clean(rel), "/") {
		if part == "." {
			continue
		}
		next, err := openIn(dir, part)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

// openIn opens the real folder name in dir, and gives its owner all rights
// to it first.
func openIn(dir *os.Root, name string) (*os.Root, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 { // irregular: a junction on Windows
		return nil, fmt.Errorf("%s is no folder any more", filepath.Join(dir.Name(), name))
	}
	if mode := info.Mode().Perm(); mode&0o700 != 0o700 {
		if err := dir.Chmod(name, mode|0o700); err != nil {
			return nil, err
		}
	}
	in, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if now, err := in.Stat("."); err != nil || !os.SameFile(info, now) {
		in.Close()
		return nil, fmt.Errorf("%s changed while it was opened", filepath.Join(dir.Name(), name))
	}
	return in, nil
}

// makeRemovable gives back the rights to remove what is in folder name.
func makeRemovable(dir *os.Root, name string) {
	in, err := openIn(dir, name)
	if err != nil {
		return
	}
	defer in.Close()
	f, err := in.Open(".")
	if err != nil {
		return
	}
	entries, _ := f.ReadDir(-1)
	f.Close()
	for _, e := range entries {
		if e.IsDir() {
			makeRemovable(in, e.Name())
		}
	}
}

// --- Jobs that were stopped -------------------------------------------------

// A stopped job's runner is stopped too, so it removes nothing. Whoever
// stops it does, and the disk policy's pass what a machine that went down
// left (tidyEnv.checkoutItems).

// stopAndClear has stop end attempts of a job (one, or all with -1), then
// removes the job's copies of its data. A checkout is its job's, whatever
// the attempt: they stay while a later attempt may have begun.
func stopAndClear(clean string, attempt int, stop func()) {
	dir, last := lastAttempt(jobRuntimeDirs(clean, -1))
	stop()
	if last < 0 || attempt >= 0 && attempt != last {
		return
	}
	if _, places := dataCopies("", dir); len(places) == 0 {
		return
	}
	for end := time.Now().Add(5 * time.Second); checkoutRunnerAlive(dir, clean, last); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			return // the stop failed
		}
	}
	if _, now := lastAttempt(jobRuntimeDirs(clean, -1)); now == last {
		dropDataCopies("", dir)
	}
}

// lastAttempt is the last attempt among a job's runtime directories, or -1.
func lastAttempt(dirs []string) (dir string, attempt int) {
	attempt = -1
	for _, d := range dirs {
		if _, n, ok := splitAttemptKey(filepath.Base(d)); ok && n > attempt {
			dir, attempt = d, n
		}
	}
	return dir, attempt
}

// dropDataCopies removes the copies of its data that the job whose runtime
// directory is dir left in its checkout, in the cache at base ("" for this
// machine's).
func dropDataCopies(base, dir string) {
	root, places := dataCopies(base, dir)
	for _, p := range places {
		if err := removeDataCopy(root, p); err != nil {
			fmt.Fprintf(os.Stderr, "takt: couldn't remove a stopped job's copy of %s: %v\n", p, err)
		}
	}
}

// dataCopies are the places in a job's root, of the job whose runtime
// directory is dir, that hold copies of its data. A container job has none,
// and a --here job, in a person's own folder, uses that person's files.
func dataCopies(base, dir string) (root string, places []string) {
	var req ExecRequest
	if readNativeRequest(dir, &req) != nil || req.Container != nil ||
		!gitship.ValidRepoID.MatchString(req.RepoID) || filepath.Base(req.JobID) != req.JobID || !filepath.IsLocal(req.JobID) || req.JobID == "." {
		return "", nil
	}
	root = gitship.JobRoot(base, req.RepoID, req.JobID)
	in, _ := filepath.Rel(root, jobRepoRoot(root, req))
	for _, d := range req.Data {
		if dataset.ValidPath(d.Path) && gitship.ValidPlace(d.Path) {
			places = append(places, path.Join(filepath.ToSlash(in), d.Path))
		}
	}
	return root, places
}

// keptData are what is left of the data folders of a job in its checkout,
// which its artifacts never include: they are read into memory.
func keptData(jobID string) (left []fs.FileInfo) {
	dir, _ := lastAttempt(jobRuntimeDirs(sanitizeUnit(jobID), -1))
	root, places := dataCopies("", dir)
	for _, p := range places {
		for _, p := range []string{p, p + removedData} {
			if info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p))); err == nil && info.IsDir() {
				left = append(left, info)
			}
		}
	}
	return left
}
