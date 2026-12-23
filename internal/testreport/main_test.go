package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// What go test -json says of a package with every kind of end.
const events = `{"Action":"start","Package":"p"}
{"Action":"run","Package":"p","Test":"TestGood"}
{"Action":"output","Package":"p","Test":"TestGood","Output":"=== RUN   TestGood\n"}
{"Action":"output","Package":"p","Test":"TestGood","Output":"    a_test.go:1: all is well\n"}
{"Action":"pass","Package":"p","Test":"TestGood"}
{"Action":"output","Package":"p","Test":"TestLinux","Output":"    a_test.go:4: looking\n"}
{"Action":"output","Package":"p","Test":"TestLinux","Output":"    a_test.go:5: Linux only\n"}
{"Action":"output","Package":"p","Test":"TestLinux","Output":"--- SKIP: TestLinux (0.00s)\n"}
{"Action":"skip","Package":"p","Test":"TestLinux"}
{"Action":"output","Package":"p","Test":"TestTwo/sub","Output":"        b_test.go:7: Linux only\n"}
{"Action":"output","Package":"p","Test":"TestTwo/sub","Output":"    --- SKIP: TestTwo/sub (0.00s)\n"}
{"Action":"skip","Package":"p","Test":"TestTwo/sub"}
{"Action":"output","Package":"p","Test":"TestQuiet","Output":"--- SKIP: TestQuiet (0.00s)\n"}
{"Action":"skip","Package":"p","Test":"TestQuiet"}
{"Action":"output","Package":"p","Test":"TestBad","Output":"    a_test.go:9: broken\n"}
{"Action":"output","Package":"p","Test":"TestBad","Output":"--- FAIL: TestBad (0.00s)\n"}
{"Action":"fail","Package":"p","Test":"TestBad"}
{"Action":"output","Package":"p","Test":"TestCut","Output":"panic: cut short\n"}
{"Action":"output","Package":"p","Output":"FAIL\tp\t0.1s\n"}
{"Action":"fail","Package":"p"}
{"ImportPath":"q","Action":"build-output","Output":"q.go:1:1: no such thing\n"}
go: words of its own
{"Action":"output","Package":"r","Output":"PASS\n"}
{"Action":"output","Package":"r","Output":"ok  \tr\t0.2s\n"}
{"Action":"pass","Package":"r"}
{"Action":"skip","Package":"s"}
`

func TestReport(t *testing.T) {
	const want = `    a_test.go:9: broken
--- FAIL: TestBad (0.00s)
FAIL	p	0.1s
panic: cut short
q.go:1:1: no such thing
go: words of its own
ok  	r	0.2s
3 skipped here, so nothing checked what they test:
    2  Linux only
    1  no reason given
`
	var out strings.Builder
	if err := report(strings.NewReader(events), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

// script/check itself, in a small module: with a go that is a shim, which
// knows its Go only in the person's own home, it runs the tests, says which
// were skipped, and fails for a failed test only.
func TestCheckSaysWhatWasSkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("script/check is for a POSIX shell")
	}
	for _, tool := range []string{"bash", "gofmt"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go")
	}
	dir, home := t.TempDir(), t.TempDir()
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"script/check", "internal/testreport/main.go"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		write(name, string(raw), 0o755)
	}
	write("go.mod", "module takt.now/takt\n\ngo 1.24\n", 0o644)
	write("extensions/x.go", "package extensions\n", 0o644)
	write("cmd/x/x.go", "package main\n\nfunc main() {}\n", 0o644)
	const simulated = "//go:build taktsim\n\npackage p\n\nimport \"testing\"\n\nfunc TestSim(t *testing.T) { t.Skip(\"no simulation\") }\n"
	for _, name := range []string{"power", "paths"} {
		write("internal/"+name+"/p.go", "package p\n", 0o644)
		write("internal/"+name+"/sim_test.go", simulated, 0o644)
	}
	host := func(body string) {
		write("internal/p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestHost(t *testing.T) { "+body+" }\n", 0o644)
	}
	// The builds for every OS aren't what this looks at.
	write("shims/go", `#!/bin/sh
[ "$HOME" = "`+home+`" ] || { echo "shim: no Go in $HOME" >&2; exit 126; }
case $1 in build | vet) exit 0 ;; esac
exec "`+realGo+`" "$@"
`, 0o755)

	env, err := exec.Command(realGo, "env", "GOCACHE", "GOMODCACHE", "GOPATH").Output()
	if err != nil {
		t.Fatal(err)
	}
	caches := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(env), "\r", "")), "\n")
	check := func() (string, int) {
		t.Helper()
		cmd := exec.Command("bash", filepath.Join(dir, "script", "check"))
		cmd.Env = append(os.Environ(), "HOME="+home, "GOFLAGS=", "PATH="+filepath.Join(dir, "shims")+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GOCACHE="+caches[0], "GOMODCACHE="+caches[1], "GOPATH="+caches[2])
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}

	host(`t.Skip("another computer's")`)
	out, code := check()
	if code != 0 {
		t.Fatalf("exit %d for skipped tests:\n%s", code, out)
	}
	if want := "3 skipped here, so nothing checked what they test:\n    2  no simulation\n    1  another computer's\n"; !strings.HasSuffix(out, want) {
		t.Errorf("it ended with:\n%s\nwant:\n%s", out, want)
	}
	host(`t.Fatal("broken")`)
	if out, code := check(); code != 1 || !strings.Contains(out, "p_test.go:5: broken") {
		t.Errorf("exit %d for a failed test:\n%s", code, out)
	}
}
