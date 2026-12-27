//go:build !windows

package simfleet

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// holds says where below dir mark is: in a file as it is, or in any object
// of a git repository there, packed and unreachable ones included. A file it
// can't look into counts too.
func holds(t testing.TB, dir, mark string) (where []string) {
	t.Helper()
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil // a running service's own file, gone since
		}
		if err != nil {
			return err
		}
		var b []byte
		closed := false
		if d.IsDir() {
			if st, err := os.Stat(filepath.Join(p, "objects")); err != nil || !st.IsDir() {
				return nil
			}
			cmd := exec.Command("git", "-c", "safe.directory=*", "--git-dir", p, "cat-file", "--batch-all-objects", "--batch", "--unordered")
			if b, err = cmd.Output(); err != nil {
				t.Fatalf("read every object of %s: %v", p, err)
			}
		} else if d.Type().IsRegular() {
			if b, err = os.ReadFile(p); err != nil && !os.IsNotExist(err) {
				return err
			}
			b, closed = unpacked(p, b)
		}
		if closed || bytes.Contains(b, []byte(mark)) {
			where = append(where, p)
		}
		return nil
	}))
	return where
}

// unpacked is b, the file p, as the search can read it: what is in a gzipped
// tar too. closed says it can't be, a pack or a bundle: git reads the objects
// of the packs it knows, and any other is left over from a transfer.
func unpacked(p string, b []byte) (text []byte, closed bool) {
	if bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return b, true
		}
		all, err := io.ReadAll(gz)
		return append(all, b...), err != nil
	}
	known, _ := filepath.Match("pack-*.pack", filepath.Base(p))
	known = known && filepath.Base(filepath.Dir(p)) == "pack"
	return b, bytes.HasPrefix(b, []byte("PACK")) && !known || bytes.HasPrefix(b, []byte("# v2 git bundle")) || bytes.HasPrefix(b, []byte("# v3 git bundle"))
}

func TestTheSearchLooksIntoWhatIsLeftOver(t *testing.T) {
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte("MARK\n"))
	must(t, w.Close())
	for name, body := range map[string]string{"j.tar.gz": gz.String(), "upload-1.bundle": "# v2 git bundle\n", "tmp_pack_x1": "PACK...."} {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
		if len(holds(t, dir, "MARK")) == 0 {
			t.Errorf("nothing found in %s", name)
		}
	}
}

// What takt.yml's exclude names stays on the laptop however a job is sent:
// by hand, with --detach, by the agents' hook or by the MCP server. Each
// says what stays and warns of a pattern that matches nothing, and the
// job's log does too, without a name.
func TestExcludeOnEveryWayIn(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	dir, err := f.Project("laptop", "webapp")
	must(t, err)
	put := func(name, body string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	put("prod.json", "MARK-old\n")
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=Sim", "-c", "user.email=sim@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "Second"}} {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put("prod.json", "MARK-new\n")
	put("takt.yml", "exclude: [prod.json, prdo.json]\n")

	// takt runs it from the project, and returns stdout and stderr.
	takt := func(stdin string, args ...string) (string, string, error) {
		t.Helper()
		var out, errs bytes.Buffer
		cmd := f.CLI("laptop", args...)
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, strings.NewReader(stdin), &out, &errs
		must(t, cmd.Start())
		stop := time.AfterFunc(patience, func() { _ = cmd.Process.Kill() })
		defer stop.Stop()
		err := cmd.Wait()
		return out.String(), errs.String(), err
	}
	const stays, typo, logged = "1 file stays on this machine", `exclude "prdo.json" in webapp/takt.yml matches no file`, "takt: 1 file stayed on the submitting machine (exclude in takt.yml), and so did the git history\n"
	check := func(way, said, log string) {
		t.Helper()
		if !strings.Contains(said, stays) || !strings.Contains(said, typo) {
			t.Errorf("%s: the submitter reads\n%s", way, said)
		}
		if !strings.Contains(log, logged) || !strings.Contains(log, "warning: 1 of the exclude patterns") || strings.Contains(log, "prod.json") || !strings.Contains(log, "\nran "+way+"\n") {
			t.Errorf("%s: the log reads\n%s", way, log)
		}
	}
	// The files the job has, told apart from any other job's by way.
	command := func(way string) string { return "ls p*d*.json; echo ran " + way }

	out, said, err := takt("", "run", "--", command("run"))
	if err != nil {
		t.Fatalf("takt run: %v\n%s%s", err, out, said)
	}
	check("run", said, out)

	out, said, err = takt("", "run", "--from-hook", "command", "--", command("hook"))
	if err != nil {
		t.Fatalf("from the hook: %v\n%s%s", err, out, said)
	}
	check("hook", said, out)

	out, said, err = takt("", "run", "--detach", "-q", "--", command("detach"))
	must(t, err)
	log, _, err := takt("", "wait", strings.TrimSpace(out))
	must(t, err)
	if log2, _, err := takt("", "logs", strings.TrimSpace(out)); err == nil {
		log += log2
	}
	check("detach", said, log)

	ask, err := json.Marshal(map[string]any{"input": map[string]any{"command": command("mcp"), "work_dir": dir}, "requester": "test"})
	must(t, err)
	out, said, err = takt(string(ask), "mcp-submit")
	if err != nil {
		t.Fatalf("mcp-submit: %v\n%s", err, said)
	}
	var sent struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
		Notes []string `json:"notes"`
		Error string   `json:"error"`
	}
	must(t, json.Unmarshal([]byte(out), &sent))
	if sent.Error != "" {
		t.Fatal(sent.Error)
	}
	_, _, err = takt("", "wait", sent.Job.ID)
	must(t, err)
	log, _, err = takt("", "logs", sent.Job.ID)
	must(t, err)
	check("mcp", strings.Join(sent.Notes, "\n"), log)

	// Nothing of the file is on another machine, nor could a branch
	// without the list send it now.
	must(t, os.Remove(filepath.Join(dir, "takt.yml")))
	if out, said, err := takt("", "run", "--", "true"); err == nil || !strings.Contains(said, "leave files out") {
		t.Errorf("without the list: %v\n%s%s", err, out, said)
	}
	for _, machine := range []string{"", "win-pc"} {
		where := computerDir(f.cfg.Dir, machine)
		if found := holds(t, where, "MARK-"); len(found) > 0 {
			t.Errorf("found in %v", found)
		}
		if found := holds(t, where, "FROM alpine"); len(found) == 0 {
			t.Errorf("no file of the project below %s: the search looks in the wrong place", where)
		}
	}
	if found := holds(t, dir, "MARK-old"); len(found) == 0 {
		t.Error("the search doesn't find the old commit where it is")
	}
}
