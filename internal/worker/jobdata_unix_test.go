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
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/gitship"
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
			if !strings.Contains(out.String(), "takt: data/images: mounted read-only (2 files, 6 B, checked in ") {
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

// A stopped job's runner removes nothing: whoever stops it does, and the disk
// policy's pass what a runner that was killed left. Neither touches the data
// itself, nor what a link of the job's leads to.
func TestAStoppedJobLeavesNoCopyOfItsData(t *testing.T) {
	if hasSystemdUser() {
		t.Skip("systemd stops the jobs here")
	}
	noOtherReapers(t)
	kill := func(t *testing.T, run string) {
		runner := readPIDFile(run)
		if err := syscall.Kill(runner, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		ended(t, runner)
	}
	for i, c := range []struct {
		how string
		end func(t *testing.T, job, run, root string)
	}{
		{"cancelled", func(t *testing.T, job, _, _ string) { _ = Stop(job) }},
		{"its attempt stopped", func(t *testing.T, job, _, _ string) { _ = StopAttempt(job, 2) }},
		{"reaped", func(t *testing.T, job, _, _ string) {
			if res := Reap(nil, 0, ""); len(res.Reaped) != 1 {
				t.Errorf("reaped %v", res.Reaped)
			}
		}},
		{"its runner killed", func(t *testing.T, job, run, root string) {
			kill(t, run)
			stopProcesses(job, 2) // what is left of the job
			e := &tidyEnv{now: time.Now().Add(time.Hour), root: root, jobs: filepath.Dir(run)}
			_ = e.checkoutItems(context.Background())
		}},
	} {
		t.Run(c.how, func(t *testing.T) {
			req, root := dataJob(t)
			natively(t, &req)
			t.Setenv("TAKT_WORKER_BIN", os.Args[0])
			shortStopGrace(t)
			dir := t.TempDir()
			keep := filepath.Join(dir, "own", "keep.txt")
			if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keep, []byte("a person's"), 0o644); err != nil {
				t.Fatal(err)
			}
			req.JobID, req.Attempt = "20991231-000000-0000da7"+string(rune('0'+i)), 2
			req.Env = append(req.Env, "D="+dir)
			req.Command = `cat labels/l.txt > $D/read; rm -rf labels; ln -s $D/own labels; ln -s $D/own data/images/own
chmod 555 data/images/sub; echo $$ > $D/up.new; mv $D/up.new $D/up; sleep 60; :`
			run := JobRuntimeDir(req.JobID, 2)
			t.Cleanup(func() { _ = os.RemoveAll(run) })
			if err := StartDetached(req); err != nil {
				t.Fatal(err)
			}
			jobPID(t, dir, "up")
			checkout := jobRepoRoot(gitship.JobRoot("", req.RepoID, req.JobID), req)
			if _, err := os.Stat(filepath.Join(checkout, "data", "images", "a.jpg")); err != nil {
				t.Fatalf("it runs without its data, which shows nothing: %v", err)
			}
			// An earlier attempt's stop, that comes late, isn't this one's.
			if err := StopAttempt(req.JobID, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(checkout, "data", "images", "a.jpg")); err != nil {
				t.Fatalf("the stop of an earlier attempt took it: %v", err)
			}
			c.end(t, req.JobID, run, root)
			for _, p := range []string{"data/images", "data/images" + removedData, "labels", "labels" + removedData} {
				if _, err := os.Lstat(filepath.Join(checkout, p)); err == nil {
					t.Errorf("%s is still there", p)
				}
			}
			if _, err := os.Stat(filepath.Join(checkout, "run.sh")); err != nil {
				t.Errorf("more than the data went: %v", err)
			}
			if raw, err := os.ReadFile(keep); err != nil || string(raw) != "a person's" {
				t.Errorf("what the job linked to: %q %v", raw, err)
			}
			for _, d := range req.Data {
				use, err := dataStore(root).Use(d.ID)
				if err != nil {
					t.Fatal(err)
				}
				if found, err := dataStore(root).Verify(context.Background(), use.Manifest); err != nil || found.Damaged != 0 {
					t.Errorf("%s: %+v %v", d.Path, found, err)
				}
				use.Release()
			}
		})
	}
}

// The stop of an attempt comes late, while the next one is only starting: what
// is in the checkout is the next one's.
func TestALateStopKeepsTheNextAttemptsData(t *testing.T) {
	req, _ := dataJob(t)
	natively(t, &req)
	req.JobID = ownJob("20991231-000000-0000da7e")
	file := filepath.Join(jobRepoRoot(gitship.JobRoot("", req.RepoID, req.JobID), req), "labels", "l.txt")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(req)
	for attempt := range 2 {
		run := JobRuntimeDir(req.JobID, attempt)
		t.Cleanup(func() { _ = os.RemoveAll(run) })
		if err := os.MkdirAll(run, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(run, "req.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = StopAttempt(req.JobID, 0)
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the stop of attempt 0 took attempt 1's data: %v", err)
	}
	_ = StopAttempt(req.JobID, 1)
	if _, err := os.Stat(filepath.Dir(file)); err == nil {
		t.Error("the stop of attempt 1 left its data")
	}
}

// A job may take away the right to remove what is in its copy, and around it.
func TestACopyWithoutRightsGoesToo(t *testing.T) {
	req, _ := dataJob(t)
	natively(t, &req)
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	req.Env = append(req.Env, "OUT="+outside)
	req.Command = "mkdir -p data/images/sub/deep/er; ln -s $OUT data/images/sub/out; chmod 000 data/images/sub/deep; chmod 555 data/images/sub data/images; chmod 555 data; chmod 555 ."
	var out bytes.Buffer
	if res := RunExec(context.Background(), req, &out); res.ExitCode != 0 || res.InfraError != "" {
		t.Fatalf("%+v\n%s", res, &out)
	}
	left, err := os.ReadDir(filepath.Join(jobRepoRoot(gitship.JobRoot("", req.RepoID, req.JobID), req), "data"))
	if err != nil || len(left) != 0 {
		t.Errorf("left: %v %v\n%s", left, err, &out)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("a folder the job linked to has other rights now: %v %v", info.Mode(), err)
	}
}
