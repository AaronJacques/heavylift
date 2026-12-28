package worker

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"takt.now/takt/internal/testlink"
)

// tarOf is a tar of files, name and content in turn, in their order.
func tarOf(t *testing.T, files ...string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := 0; i < len(files); i += 2 {
		if err := tw.WriteHeader(&tar.Header{Name: files[i], Typeflag: tar.TypeReg, Size: int64(len(files[i+1])), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(files[i+1]))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// A link in the checkout is a file in a Windows guest, and a job there can make
// a folder of it. What came out of the guest went where the link leads on the
// host: beside the checkout, or into its .git.
func TestExtractTarFollowsNoLink(t *testing.T) {
	above := t.TempDir()
	dir := filepath.Join(above, "checkout")
	kept := map[string]string{"checkout/.git/config": "host", "checkout/real.txt": "host", "authorized_keys": "host", "dir/x": "host"}
	writeTree(t, above, kept)
	for name, to := range map[string]string{"out": "..", "whole": above, "deep/out": "../..", "git": ".git", "cfg": ".git/config", "note": "real.txt", "new": "../new", "gits": "../dir"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := testlink.Make(filepath.FromSlash(to), p); err != nil {
			if runtime.GOOS != "windows" {
				t.Fatal(err)
			}
			t.Log(err) // one to a file: what comes is new then
		}
	}
	files := []string{
		"out/authorized_keys", "guest", "out/dir/x", "guest", "whole/authorized_keys", "guest", "deep/out/authorized_keys", "guest",
		"git/config", "guest", "cfg", "guest", "note", "real.txt", "new", "guest", "real.txt/now/a/folder", "guest",
	}
	delete(kept, "checkout/real.txt") // a folder in the guest
	n, err := extractTar(tarOf(t, append(files, "gits/.git/config", "guest")...), dir)
	if err != nil || n != len(files)/2 {
		t.Errorf("%d files: %v", n, err)
	}
	for p, want := range kept {
		if b, err := os.ReadFile(filepath.Join(above, filepath.FromSlash(p))); string(b) != want {
			t.Errorf("%s is %q now (%v)", p, b, err)
		}
	}
	for _, p := range []string{"new", "dir/.git"} {
		if _, err := os.Lstat(filepath.Join(above, filepath.FromSlash(p))); err == nil {
			t.Errorf("%s was made outside the checkout", p)
		}
	}
	for i := 0; i < len(files); i += 2 {
		p := filepath.Join(dir, filepath.FromSlash(files[i]))
		b, err := os.ReadFile(p)
		if st, serr := os.Lstat(p); string(b) != files[i+1] || serr != nil || !st.Mode().IsRegular() {
			t.Errorf("%s is %q (%v, %v)", files[i], b, err, serr)
		}
	}
	if st, err := os.Lstat(filepath.Join(dir, "gits", ".git")); err != nil || !st.IsDir() {
		t.Errorf("nothing says that gits/.git was left out: %v", err)
	}
}

// Something else on the host puts a link in the place of a folder or a file
// between the look at it and the write: what comes goes nowhere then, or into
// the checkout.
func TestExtractTarNeverLosesARaceToALink(t *testing.T) {
	above := t.TempDir()
	dir := filepath.Join(above, "checkout")
	writeTree(t, above, map[string]string{"checkout/.git/config": "host", "outside/x": "host"})
	if err := os.Symlink("outside", filepath.Join(above, "probe")); err != nil {
		t.Skip(err)
	}
	out, stop, done := filepath.Join(dir, "out"), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.RemoveAll(out)
			_ = os.Symlink([]string{filepath.Join("..", "outside"), ".git"}[i%2], out)
			for range 4 {
				_ = os.Symlink(filepath.Join(".git", "config"), filepath.Join(dir, "cfg"))
			}
		}
	}()
	in := tarOf(t, "out/config", "guest", "out/x", "guest").Bytes()
	file := tarOf(t, "cfg", "guest").Bytes()
	for range 3000 {
		_, _ = extractTar(bytes.NewReader(in), dir) // refused, or written
		_, _ = extractTar(bytes.NewReader(file), dir)
	}
	close(stop)
	<-done
	for p, want := range map[string]string{"checkout/.git/config": "host", "outside/x": "host"} {
		if b, err := os.ReadFile(filepath.Join(above, filepath.FromSlash(p))); string(b) != want {
			t.Errorf("%s is %q now (%v)", p, b, err)
		}
	}
	_ = filepath.WalkDir(above, func(p string, d fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(above, p); rel == filepath.Join("outside", "config") || rel == filepath.Join("checkout", ".git", "x") {
			t.Errorf("%s was made", rel)
		}
		return nil
	})
}
