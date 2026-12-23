package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// dataJob is withJob's job with two data folders this worker has.
func dataJob(t *testing.T) (req ExecRequest, root string) {
	t.Helper()
	root, _ = dataWorker(t, 50*gb, 100*gb)
	req, remote := withJob(t)
	req.RemoteGitURL = remote
	req.Data = []model.DataSet{
		{Path: "data/images", ID: sendData(t, "data/images", map[string]string{"a.jpg": "one", "sub/b.jpg": "two"})},
		{Path: "labels", ID: sendData(t, "labels", map[string]string{"l.txt": "three"})},
	}
	req.MemMB, req.Cores = 1024, 1
	return req, root
}

// natively makes req one this computer runs without a container, or skips.
func natively(t *testing.T, req *ExecRequest) {
	t.Helper()
	switch {
	case runtime.GOOS == "darwin":
		req.NativeMac = true
	case runtime.GOOS == "linux" && os.Geteuid() != 0:
		t.Setenv("TAKT_LINUX_NATIVE", "1")
		req.Features = []string{"linux-native"}
	default:
		t.Skip("this computer runs no native jobs as this user")
	}
}

// A native job may do to its data what it likes: it has files of its own,
// and the next job finds all as it was sent.
func TestNativeJobCannotChangeTheStore(t *testing.T) {
	req, root := dataJob(t)
	natively(t, &req)
	req.Command = `cat data/images/a.jpg data/images/sub/b.jpg labels/l.txt && echo " prepared=$(cat data/images/new)" &&
echo changed > data/images/a.jpg && echo more >> data/images/sub/b.jpg && rm labels/l.txt && chmod -R 000 labels; chmod 755 labels`
	req.PrepareCmd = "cat data/images/a.jpg > data/images/new" // prepare finds the data too
	for range 2 {
		var out bytes.Buffer
		res := RunExec(context.Background(), req, &out)
		if res.ExitCode != 0 || res.InfraError != "" || !strings.Contains(out.String(), "onetwothree prepared=one") {
			t.Fatalf("%+v\n%s", res, &out)
		}
		if !strings.Contains(out.String(), "takt: data/images: copied for this job") {
			t.Errorf("the log says\n%s", &out)
		}
	}
	for _, d := range req.Data {
		use, err := dataStore(root).Use(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		found, err := dataStore(root).Verify(context.Background(), use.Manifest)
		use.Release()
		if err != nil || found.Damaged != 0 {
			t.Errorf("%s: %+v %v", d.Path, found, err)
		}
	}
}

// Artifacts are read into memory: a pattern that covers a data folder must
// not bring back all of it.
func TestJobDataIsGoneBeforeArtifacts(t *testing.T) {
	req, root := dataJob(t)
	natively(t, &req)
	req.Command = "echo result > data/result.txt; rm -rf labels; ln -s ../../../../.. labels"
	var out bytes.Buffer
	if res := RunExec(context.Background(), req, &out); res.ExitCode != 0 || res.InfraError != "" {
		t.Fatalf("%+v\n%s", res, &out)
	}
	checkout := jobRepoRoot(gitship.JobRoot("", req.RepoID, req.JobID), req)
	left, err := os.ReadDir(filepath.Join(checkout, "data"))
	if err != nil || len(left) != 1 || left[0].Name() != "result.txt" {
		t.Errorf("in data there is %v (%v)\n%s", left, err, &out)
	}
	if _, err := os.Lstat(filepath.Join(checkout, "labels")); err == nil {
		t.Error("labels is still there")
	}
	if _, err := os.Stat(filepath.Join(root, "data")); err != nil {
		t.Errorf("removing a copy followed the job's link: %v", err)
	}
	// Also when it is another job's turn to fail.
	req.Command = "exit 3"
	if res := RunExec(context.Background(), req, &out); res.ExitCode != 3 {
		t.Fatalf("%+v\n%s", res, &out)
	}
	if _, err := os.Lstat(filepath.Join(checkout, "data", "images")); err == nil {
		t.Error("a failed job left its copy")
	}
}

// A link the repository tracks could point the data, and what is cleared for
// it, anywhere on the machine.
func TestDataPlaceNeverFollowsALink(t *testing.T) {
	outside := t.TempDir()
	keep := filepath.Join(outside, "images", "keep.txt")
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(keep)
	for _, link := range []string{"data", "data/images"} {
		root := t.TempDir()
		to := outside
		if link == "data/images" {
			to = filepath.Join(outside, "images")
			if err := os.Mkdir(filepath.Join(root, "data"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(to, filepath.Join(root, filepath.FromSlash(link))); err != nil {
			t.Skip(err) // Windows without the right to make links
		}
		if place, err := emptyDataPlace(root, "data/images"); err == nil || !strings.Contains(err.Error(), link+" is a link there") {
			t.Errorf("a link at %s: %q %v", link, place, err)
		}
		_ = removeDataCopy(root, "data/images")
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("a link at %s led out of the checkout: %v", link, err)
		}
	}
	// The job may have put one where its own root was, or a folder on the way.
	for _, link := range []string{"job", "job/app", "job/app/data"} {
		base, own := t.TempDir(), t.TempDir()
		rest, _ := strings.CutPrefix("job/app/data/images/keep.txt", link+"/")
		keep := filepath.Join(own, filepath.FromSlash(rest))
		write(keep)
		at := filepath.Join(base, filepath.FromSlash(link))
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(own, at); err != nil {
			t.Skip(err)
		}
		if err := removeDataCopy(filepath.Join(base, "job"), "app/data/images"); err == nil {
			t.Errorf("a link at %s was followed", link)
		}
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("a link at %s led to a person's files: %v", link, err)
		}
	}
	// Nor one that stays beside the job: another job's checkout is there.
	repo := t.TempDir()
	other := filepath.Join(repo, "other", "app", "data", "images", "keep.txt")
	write(other)
	if err := os.Symlink("other", filepath.Join(repo, "job")); err != nil {
		t.Skip(err)
	}
	if err := removeDataCopy(filepath.Join(repo, "job"), "app/data/images"); err == nil {
		t.Error("a link to another job's checkout was followed")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a link led to another job's data: %v", err)
	}
	// What the repository tracks there makes way; beside it nothing changes.
	root := t.TempDir()
	write(filepath.Join(root, "data", "images", "tracked.jpg"))
	write(filepath.Join(root, "data", "list.txt"))
	place, err := emptyDataPlace(root, "data/images")
	if err != nil || place != filepath.Join(root, "data", "images") {
		t.Fatalf("%q %v", place, err)
	}
	if left, err := os.ReadDir(place); err != nil || len(left) != 0 {
		t.Errorf("in the way: %v %v", left, err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "list.txt")); err != nil {
		t.Error(err)
	}
	if _, err := emptyDataPlace(root, "data/list.txt/images"); err == nil {
		t.Error("a file was taken for a folder")
	}
}

// What a job reads when its data isn't as it was sent.
func TestJobWithoutItsDataSaysWhatHelps(t *testing.T) {
	req, root := dataJob(t)
	natively(t, &req)
	req.Command = "true"
	name := tidyMachineName()
	run := func() string {
		t.Helper()
		res := RunExec(context.Background(), req, io.Discard)
		if res.ExitCode == 0 {
			t.Fatal("it ran")
		}
		return res.InfraError
	}
	blob := ""
	_ = filepath.WalkDir(filepath.Join(root, "data"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "7692c3ad3540bb80") { // "one"
			blob = p
		}
		return nil
	})
	if blob == "" {
		t.Fatal("no stored file")
	}
	_ = os.Chmod(blob, 0o644)
	if err := os.WriteFile(blob, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := run(), "data/images on "+name+" was changed outside Takt (1 file): run it again, and Takt sends them again"; got != want {
		t.Errorf("changed: %q, want %q", got, want)
	}
	req.Data[0].ID = strings.Repeat("0", 64)
	if got, want := run(), "data/images isn't on "+name+" any more: run it again, and Takt sends it again"; got != want {
		t.Errorf("gone: %q, want %q", got, want)
	}
	req.Data[0].Path = "../x"
	if got := run(); !strings.HasPrefix(got, "bad data folder") {
		t.Errorf("a bad place: %q", got)
	}
}

// Whatever kept a copy from being removed, no artifact comes from it: a
// pattern that covers it would read all of it into memory.
func TestArtifactsNeverComeFromDataFolders(t *testing.T) {
	dataWorker(t, 50*gb, 100*gb)
	req := ExecRequest{JobID: "20991231-000000-0000da7f", RepoID: strings.Repeat("a", 16), RepoPath: "app", With: []model.WithRepo{{Path: "lib"}},
		Data: []model.DataSet{{Path: "data/images"}, {Path: "labels"}}}
	run := JobRuntimeDir(req.JobID, 0)
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	root := gitship.JobRoot("", req.RepoID, req.JobID)
	raw, _ := json.Marshal(req)
	for p, content := range map[string]string{
		filepath.Join(run, "req.json"):                                      string(raw),
		filepath.Join(root, "app", "data", "images", "a.jpg"):               "one",
		filepath.Join(root, "app", "data", "images", "sub", "b.jpg"):        "two",
		filepath.Join(root, "app", "labels"+removedData, "l.txt"):           "three",
		filepath.Join(root, "app", "data", "result.txt"):                    "result",
		filepath.Join(root, "app", "data", "images-small", "thumbnail.jpg"): "small",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ pattern, want string }{
		{"app/data", "app/data/images-small/thumbnail.jpg app/data/result.txt"},
		{"app/data/*", "app/data/images-small/thumbnail.jpg app/data/result.txt"},
		{"app/data/images/sub/*.jpg", ""},
		{"app/*/*.txt", "app/data/result.txt"},
	} {
		var out bytes.Buffer
		if err := collectArtifacts(req.RepoID, req.JobID, "", []string{c.pattern}, &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		if out.Len() > 0 {
			gz, err := gzip.NewReader(&out)
			if err != nil {
				t.Fatal(err)
			}
			for tr := tar.NewReader(gz); ; {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, h.Name)
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s brings %q, want %q", c.pattern, s, c.want)
		}
	}
}
