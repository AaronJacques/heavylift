//go:build !windows

package simfleet

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// goTool runs go for the shipped takt: with no tag, whatever GOFLAGS says.
func goTool(t *testing.T, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Env = append(append(os.Environ(), "GOFLAGS=", "CGO_ENABLED=0"), env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// A simulated coordinator obeys its environment about where wake packets go.
// The one people install has none of that: no code, no tag, no variable.
func TestShippedBuildHasNoSimulation(t *testing.T) {
	const pkg = "takt.now/takt/cmd/takt"
	for _, target := range []string{"linux/amd64", "darwin/arm64", "windows/amd64"} {
		goos, goarch, _ := strings.Cut(target, "/")
		deps := goTool(t, []string{"GOOS=" + goos, "GOARCH=" + goarch}, "list", "-deps", "-f", "{{.ImportPath}} {{.GoFiles}}", pkg)
		if !strings.Contains(deps, "takt.now/takt/internal/power [") {
			t.Fatalf("%s: go list named no internal/power:\n%s", target, deps)
		}
		if strings.Contains(deps, "internal/simfleet") || strings.Contains(deps, "_sim.go") {
			t.Errorf("%s: the shipped takt has simulation code", target)
		}
	}

	dir := t.TempDir()
	shipped, simulated := filepath.Join(dir, "takt"), filepath.Join(dir, "takt-tagged")
	goTool(t, nil, "build", "-o", shipped, pkg)
	goTool(t, nil, "build", "-tags", "taktsim", "-o", simulated, pkg)
	for _, c := range []struct {
		bin  string
		want bool // the simulated one shows that these checks see it
	}{{shipped, false}, {simulated, true}} {
		if got := strings.Contains(goTool(t, nil, "version", "-m", c.bin), "taktsim"); got != c.want {
			t.Errorf("%s: built with the taktsim tag: %v", filepath.Base(c.bin), got)
		}
		raw, err := os.ReadFile(c.bin)
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Contains(raw, []byte("TAKT_SIM")); got != c.want {
			t.Errorf("%s: reads a TAKT_SIM variable: %v", filepath.Base(c.bin), got)
		}
	}

	for _, script := range []string{"release-build", "release-archive", "deploy-local"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "script", script))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("taktsim")) || bytes.Contains(raw, []byte("simfleet")) {
			t.Errorf("script/%s builds the simulation", script)
		}
	}
}

// A fleet's programs are built while its tests run, so Go's test cache
// doesn't see them change: script/check has to run every test each time. A
// run it narrows with -run has to find tests, as go test is content without.
func TestCheckRunsEveryTestEachTime(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "script", "check"))
	if err != nil {
		t.Fatal(err)
	}
	runs, narrowed := 0, 0
	for l := range strings.Lines(string(raw)) {
		if strings.Contains(l, "go test ") && !strings.HasPrefix(l, "#") {
			runs++
			if !strings.Contains(l, "go test -count=1 ") {
				t.Errorf("script/check may show an old result: %s", l)
			}
			_, args, _ := strings.Cut(l, "go test ")
			tags, pattern, pkgs := "", "", []string(nil)
			for f := strings.Fields(args); len(f) > 0; f = f[1:] {
				switch {
				case f[0] == "-tags":
					f = f[1:]
					tags = f[0]
				case f[0] == "-run":
					f = f[1:]
					pattern = strings.Trim(f[0], "'")
				case strings.HasPrefix(f[0], "./"):
					pkgs = append(pkgs, "../../"+f[0])
				}
			}
			if pattern == "" {
				continue
			}
			narrowed++
			for _, pkg := range pkgs {
				if found := goTool(t, nil, "test", "-tags", tags, "-list", pattern, pkg); !strings.HasPrefix(found, "Test") {
					t.Errorf("script/check runs no test of %s: none matches %s", pkg, pattern)
				}
			}
		}
	}
	if runs == 0 {
		t.Error("script/check runs no tests")
	}
	if narrowed == 0 {
		t.Error("script/check no longer runs the tests that need the taktsim tag")
	}
}
