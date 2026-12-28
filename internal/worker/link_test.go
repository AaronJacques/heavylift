package worker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReceiveBundleAndCollectArtifacts(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	src := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(src, "init", "-q")
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("hi"), 0o644)
	run(src, "add", ".")
	run(src, "-c", "commit.gpgsign=false", "commit", "-qm", "x")
	run(src, "update-ref", "refs/takt/snap/j1", "HEAD")
	bundle, err := exec.Command("git", "-C", src, "bundle", "create", "-", "refs/takt/snap/j1").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := receiveBundle("repo1", bytes.NewReader(bundle)); err != nil {
		t.Fatal(err)
	}
	if err := receiveBundle("../evil", bytes.NewReader(nil)); err == nil {
		t.Fatal("accepted a repo id outside the mirrors")
	}

	work := t.TempDir()
	_ = os.MkdirAll(filepath.Join(work, "out"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "out", "report.txt"), []byte("ok"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "skip.log"), []byte("no"), 0o644)
	var buf bytes.Buffer
	if err := collectArtifacts("", "", work, []string{"out/*.txt"}, &buf); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := tar.NewReader(gz).Next()
	if err != nil || hdr.Name != "out/report.txt" {
		t.Fatalf("got %v %v", hdr, err)
	}
}

// A folder as an artifact (takt.yml's "artifacts: tmp/screenshots/")
// brings back the files in it, each once.
func TestCollectArtifactsOfAFolder(t *testing.T) {
	work := t.TempDir()
	_ = os.MkdirAll(filepath.Join(work, "tmp", "screenshots", "nested"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "tmp", "screenshots", "a.png"), []byte("a"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "tmp", "screenshots", "nested", "b.html"), []byte("b"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "tmp", "other.txt"), []byte("no"), 0o644)
	var buf bytes.Buffer
	if err := collectArtifacts("", "", work, []string{"tmp/screenshots/", "tmp/screenshots/a.png"}, &buf); err != nil {
		t.Fatal(err)
	}
	names, _ := packed(t, &buf)
	if len(names) != 2 || names[0] != "tmp/screenshots/a.png" || names[1] != "tmp/screenshots/nested/b.html" {
		t.Fatalf("got %q", names)
	}
}

// A checkout is a clone, whose .git would replace the submitter's: it is no
// artifact, whatever asks for it, nor is a submodule's or one that the job
// made. An empty folder stands for each, by which the coordinator says so.
func TestNoArtifactIsGitsOwn(t *testing.T) {
	work := t.TempDir()
	writeTree(t, work, map[string]string{
		"a.txt": "a", ".gitignore": "x", ".git/config": "c", ".git/hooks/pre-push": "h",
		"sub/.git": "gitdir: x", "sub/b.txt": "b", "lib/.GIT/config": "c", "lib/c.txt": "c",
	})
	const all = ".gitignore, a.txt, lib/c.txt, sub/b.txt | .git/, lib/.GIT/, sub/.git/"
	for pattern, want := range map[string]string{
		"*":               all,
		"**":              all,
		".":               all,
		"./":              all,
		".git":            " | .git/",
		".git/":           " | .git/",
		".git/config":     " | .git/",
		".git/hooks/*":    " | .git/",
		"*/.g*":           " | sub/.git/",
		"lib/.G*/config":  " | lib/.GIT/",
		"sub":             "sub/b.txt | sub/.git/",
		"a.txt":           "a.txt | ",
		".g*":             ".gitignore | .git/",
		"none":            " | ",
		"../*/.git/con*g": " | ",
	} {
		var buf bytes.Buffer
		if err := collectArtifacts("", "", work, []string{pattern}, &buf); err != nil {
			t.Fatal(err)
		}
		names, _ := packed(t, &buf)
		var files, gits []string
		for _, n := range names {
			if strings.HasSuffix(n, "/") {
				gits = append(gits, n)
			} else {
				files = append(files, n)
			}
		}
		slices.Sort(files)
		slices.Sort(gits)
		if got := strings.Join(files, ", ") + " | " + strings.Join(gits, ", "); got != want {
			t.Errorf("%s: %q, want %q", pattern, got, want)
		}
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, content := range files {
		p = filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// packed is what an artifacts pack holds: its names in order, and each
// one's content.
func packed(t *testing.T, r io.Reader) (names []string, content map[string]string) {
	t.Helper()
	content = map[string]string{}
	br := bufio.NewReader(r)
	if _, err := br.Peek(1); err == io.EOF {
		return nil, content
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		t.Fatal(err)
	}
	for tr := tar.NewReader(gz); ; {
		hdr, err := tr.Next()
		if err == io.EOF {
			return names, content
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
		content[hdr.Name] = string(b)
	}
}

// A job may leave a link in its checkout that leads out of it, on purpose
// or not: what lies there is the worker's, and no artifact.
func TestNoArtifactComesThroughALinkOutOfTheCheckout(t *testing.T) {
	outside, work := t.TempDir(), t.TempDir()
	for p, content := range map[string]string{
		filepath.Join(outside, "key"):              "the worker's",
		filepath.Join(outside, "folder", "key"):    "the worker's",
		filepath.Join(work, "out", "report.txt"):   "report",
		filepath.Join(work, "out", "sub", "b.txt"): "b",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{
		"key":    filepath.Join(outside, "key"),
		"folder": filepath.Join(outside, "folder"),
		"latest": "report.txt",
	} {
		if err := os.Symlink(to, filepath.Join(work, "out", link)); err != nil {
			t.Skipf("no links here: %v", err)
		}
	}
	var buf bytes.Buffer
	if err := collectArtifacts("", "", work, []string{"out/key", "out/folder/key", "out/folder/*", "out/folder", "out/*", "../*/key"}, &buf); err != nil {
		t.Fatal(err)
	}
	_, got := packed(t, &buf)
	want := map[string]string{"out/report.txt": "report", "out/sub/b.txt": "b", "out/latest": "report"}
	if !maps.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
