//go:build unix

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// A container sees the machine's own files, so it must not write to them:
// also with another repository beside it, where the checkout is a folder of
// the job's root, and from a subfolder of the project.
func TestContainerMountsDataReadOnly(t *testing.T) {
	for name, change := range map[string]func(*ExecRequest){
		"alone":     func(r *ExecRequest) { r.With, r.RepoPath = nil, "" },
		"with":      func(*ExecRequest) {},
		"subfolder": func(r *ExecRequest) { r.WorkSubdir = "sub" },
	} {
		t.Run(name, func(t *testing.T) {
			req, _ := dataJob(t)
			change(&req)
			req.Command, req.Container = "true", &model.Container{Image: "img", User: "root"}
			path := os.Getenv("PATH")
			calls := fakeDockerCLI(t, "case \"$1 $*\" in\n\"create \"*) echo cid ;;\n\"inspect \"*) echo \"0 false\" ;;\nesac\nexit 0\n")
			t.Setenv("PATH", filepath.SplitList(os.Getenv("PATH"))[0]+":"+path)
			held, err := holdData(req)
			if err != nil {
				t.Fatal(err)
			}
			defer held.release()
			root, repoRoot, _, err := checkoutJob("", req, req.RemoteGitURL, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if req.dataTrees, err = held.trees(&out); err != nil {
				t.Fatal(err)
			}
			req.WorkDir = jobWorkDir(repoRoot, req.WorkSubdir)
			if res := runInContainer(context.Background(), req, repoRoot, &out); res.InfraError != "" || res.FailReason != "" {
				t.Fatalf("%+v\n%s", res, &out)
			}
			created := ""
			for line := range strings.Lines(calls()) {
				if strings.HasPrefix(line, "create ") {
					created = line
				}
			}
			for i, d := range req.Data {
				mount := " -v " + bindVolume(req.dataTrees[i].Tree, filepath.Join(repoRoot, filepath.FromSlash(d.Path)), true) + " "
				if !strings.Contains(created, mount) || !strings.HasSuffix(strings.TrimSpace(mount), "ro") {
					t.Errorf("no mount%s in\n%s", mount, created)
				}
			}
			if at := strings.Index(created, bindVolume(root, root, false)); at < 0 || at > strings.Index(created, req.dataTrees[0].Tree) {
				t.Errorf("the checkout hides the data:\n%s", created)
			}
			if !strings.Contains(out.String(), "takt: data/images: mounted read-only (2 files, 0.0 MB, checked in ") {
				t.Errorf("the log says\n%s", &out)
			}
		})
	}
}

// The Mac's Linux VM gets the folders from the Mac, which has them.
func TestMacsLinuxVMMountsTheMacsData(t *testing.T) {
	oldDisk, oldRun := vmDockerDisk, runInContainerFn
	t.Cleanup(func() { vmDockerDisk, runInContainerFn = oldDisk, oldRun; ownedVM = false })
	vmDockerDisk = func(context.Context) (uint64, uint64, bool) { return 0, 0, false }
	var got []dataTree
	runInContainerFn = func(_ context.Context, req ExecRequest, _ string, _ io.Writer) ExecResult {
		got = req.dataTrees
		return ExecResult{}
	}
	raw, err := json.Marshal(vmJobRequest{RepoRoot: t.TempDir(), DataTrees: []dataTree{{Path: "data", Tree: "/cache/data/trees/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	var vr vmJobRequest
	if err := json.Unmarshal(raw, &vr); err != nil {
		t.Fatal(err)
	}
	runVMJob(context.Background(), vr, io.Discard)
	if len(got) != 1 || got[0].Tree != "/cache/data/trees/x" {
		t.Errorf("mounts %+v", got)
	}
}

// The takt in the distro takes the job's data there, before it tidies, and
// has it mounted.
func TestJobInTheDistroUsesItsData(t *testing.T) {
	req, root := dataJob(t)
	oldDisk, oldRun, oldTidy := vmDockerDisk, runInContainerFn, vmTidyNow
	t.Cleanup(func() { vmDockerDisk, runInContainerFn, vmTidyNow = oldDisk, oldRun, oldTidy; ownedVM = false })
	busy := func() bool { return dataStore(root).Busy(req.Data[0].ID) && dataStore(root).Busy(req.Data[1].ID) }
	tidied, ran := false, false
	vmDockerDisk = func(context.Context) (uint64, uint64, bool) {
		if tidied {
			return 50 << 30, 100 << 30, true
		}
		return 5 << 30, 100 << 30, true
	}
	vmTidyNow = func(context.Context, io.Writer) { tidied = busy() }
	runInContainerFn = func(_ context.Context, got ExecRequest, repoRoot string, _ io.Writer) ExecResult {
		ran = busy() && len(got.dataTrees) == 2 && got.dataTrees[0].Path == "data/images"
		if ran {
			raw, err := os.ReadFile(filepath.Join(got.dataTrees[0].Tree, "a.jpg"))
			ran = err == nil && string(raw) == "one" && strings.HasPrefix(got.WorkDir, repoRoot)
		}
		return ExecResult{}
	}
	mirror := req.RemoteGitURL
	res := runVMJob(context.Background(), vmJobRequest{WSL: true, Request: req, Mirror: mirror}, io.Discard)
	if res.InfraError != "" || !tidied || !ran {
		t.Errorf("tidied with its data held: %v, ran with it: %v, %+v", tidied, ran, res)
	}
	if busy() {
		t.Error("still held after the job")
	}
	req.Data = []model.DataSet{{Path: "data", ID: strings.Repeat("0", 64)}}
	if res := runVMJob(context.Background(), vmJobRequest{WSL: true, Request: req, Mirror: mirror}, io.Discard); !strings.Contains(res.InfraError, "data isn't on ") {
		t.Errorf("without it: %+v", res)
	}
}
