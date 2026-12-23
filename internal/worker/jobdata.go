package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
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
// for this job alone. remove takes them away again, whatever became of them.
// bad is how the job ends when that didn't work.
func (h jobData) copyTo(ctx context.Context, repoRoot string, out io.Writer) (remove func(), bad *ExecResult) {
	done := 0
	remove = func() {
		for _, s := range h[:done] {
			if err := removeDataCopy(repoRoot, s.Path); err != nil {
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

// removeDataCopy removes the copy at place in the checkout at root. The job
// may have put a link in its way, so it stays inside the checkout. Windows
// removes no file a program still has open, as a virus scanner may for a
// moment.
func removeDataCopy(root, place string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer r.Close()
	for try := 1; ; try++ {
		if err = r.RemoveAll(filepath.FromSlash(place)); err == nil || runtime.GOOS != "windows" || try == 5 {
			return err
		}
		time.Sleep(2500 * time.Millisecond)
	}
}
