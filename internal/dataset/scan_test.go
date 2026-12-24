package dataset

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// write makes files under dir, by slash-separated path.
func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("this account can't make links: %v", err)
		}
		t.Fatal(err)
	}
}

func paths(l *Listing) []string {
	var out []string
	for _, e := range l.entries {
		out = append(out, e.path)
	}
	return out
}

// refused wants an error that says every one of parts.
func refused(t *testing.T, what string, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: went through", what)
		return
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("%s: %q doesn't say %q", what, err, p)
		}
	}
}

func TestScanListsAFolder(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"data/images/b/2.jpg": "two", "data/images/a.jpg": "one", "data/images/a-b.jpg": "x",
		"data/images/.DS_Store": "x", "data/images/._a.jpg": "x", "data/images/b/Thumbs.db": "x", "data/images/b/desktop.ini": "x", "code.go": "x"})
	if err := os.MkdirAll(filepath.Join(root, "data/images/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := Scan(root, "data/images")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(l); !slices.Equal(got, []string{"a-b.jpg", "a.jpg", "b/2.jpg"}) {
		t.Fatalf("listed %q", got)
	}
	if l.Files() != 3 || l.Bytes() != 7 || len(l.Notes) != 0 {
		t.Errorf("%d files, %d bytes, notes %q", l.Files(), l.Bytes(), l.Notes)
	}
}

// A link could point at anything on the machine, and a pipe never ends:
// neither is followed or read, wherever it is.
func TestScanRefusesLinksAndSpecialFiles(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	write(t, outside, map[string]string{"in/.env": "TOKEN=outside", "a.jpg": "outside"})
	write(t, root, map[string]string{"real/a.jpg": "x", "inner/a.jpg": "x", "folder/sub/a.jpg": "x", "file": "x"})
	symlink(t, outside, filepath.Join(root, "link"))
	symlink(t, filepath.Join(outside, "a.jpg"), filepath.Join(root, "inner", "b.jpg"))
	symlink(t, outside, filepath.Join(root, "folder", "sub", "dir"))

	for folder, name := range map[string]string{"link": "link", "link/in": "link", "inner": "inner/b.jpg", "folder": "folder/sub/dir"} {
		l, err := Scan(root, folder)
		refused(t, folder, err, name+" is a symbolic link")
		if l != nil || err != nil && strings.Contains(err.Error(), ".env") {
			t.Errorf("%s: looked behind the link: %v", folder, err)
		}
	}
	if path := filepath.Join(root, "real", "pipe"); makePipe(t, path) {
		_, err := Scan(root, "real")
		refused(t, "a pipe", err, "real/pipe is not a file or a folder")
	}
	_, err := Scan(root, "file")
	refused(t, "a file", err, "file is a file, not a folder")
	_, err = Scan(root, "gone/images")
	refused(t, "no folder", err, "gone/images doesn't exist")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing folder is not fs.ErrNotExist: %v", err)
	}
	for _, folder := range []string{"", ".", "..", "../x", "/etc", "real/../real", `real\a`, ".git", "x/.git/y"} {
		_, err := Scan(root, folder)
		refused(t, fmt.Sprintf("folder %q", folder), err, "not a folder inside the project")
	}
}

func TestScanRefusesEmptyAndTooMany(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"empty/.DS_Store": "x", "many/1": "x", "many/2": "x", "many/3": "x"})
	_, err := Scan(root, "empty")
	refused(t, "an empty folder", err, "empty holds no files")

	defer func(files, bytes int) { maxFiles, maxManifest = files, bytes }(maxFiles, maxManifest)
	maxFiles = 3
	if _, err := Scan(root, "many"); err != nil {
		t.Errorf("as many as allowed: %v", err)
	}
	maxFiles = 2
	_, err = Scan(root, "many")
	refused(t, "too many files", err, "more than 2 files")
	maxFiles, maxManifest = 3, 100
	_, err = Scan(root, "many")
	refused(t, "too long a list", err, "100 bytes")
}

func TestScanRefusesNamesThatCannotTravel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such names")
	}
	for _, name := range []string{"a\nb.jpg", "a\x7fb.jpg", `a\b.jpg`} {
		root := t.TempDir()
		write(t, root, map[string]string{"d/" + name: "x"})
		_, err := Scan(root, "d")
		refused(t, name, err, fmt.Sprintf("%q", "d/"+name))
	}
	for name, ok := range map[string]bool{"a.jpg": true, "ü.jpg": true, "a:b.jpg": true, "\xff.jpg": false, "a\tb": false, `a\b`: false} {
		if (nameProblem(name) == "") != ok {
			t.Errorf("%q: %q", name, nameProblem(name))
		}
	}
}

func TestScanNotesDecomposedNames(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"d/u\u0308.jpg": "x", "d/o\u0308.jpg": "x", "d/a.jpg": "x"})
	l, err := Scan(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Notes) != 1 || !strings.Contains(l.Notes[0], "2 names") {
		t.Errorf("notes %q", l.Notes)
	}
}

func TestScanNamesSecretsNeverContents(t *testing.T) {
	const secret = "hunter2-the-secret"
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + secret
	bad := map[string]string{".env": secret, "x/.env.local": secret, ".ENV": secret, ".envrc": secret,
		"a.p12": secret, "a.PFX": secret, "a.jks": secret, "a.keystore": secret, "a.kdbx": secret,
		"id_rsa": secret, "id_rsa_work": secret, "id_ed25519": secret, "id_ecdsa.bak": secret,
		".netrc": secret, ".npmrc": secret, ".pypirc": secret,
		"credentials.json": secret, "credentials-old.json": secret, "my-service-account-1.json": secret, "my_service_account.json": secret,
		"serviceAccountKey.json": secret, "my-ServiceAccount.JSON": secret, "webapp-firebase-adminsdk-x1y2z-0123456789.json": secret,
		"google-services.json": secret, "google-services-dev.json": secret, "GoogleService-Info.plist": secret, "GoogleService-Info-Dev.plist": secret,
		".aws/config": secret, "x/.ssh/known_hosts": secret, ".gnupg/x": secret, ".git/config": secret, "sub/.git": secret,
		"server.pem": key, "server.key": key,
		"AuthKey_ABC123.p8": secret, "work.ppk": secret, "prod.env": secret, ".git-credentials": secret,
		// A certificate, and those that vouch for it, come first.
		"chain.pem":            strings.Repeat("-----BEGIN CERTIFICATE-----\n"+strings.Repeat("x", 2000)+"\n-----END CERTIFICATE-----\n", 40) + key,
		"credentials.json.bak": secret, "serviceAccountKey.json.orig": secret, "service-account.json.old": secret, "a.p12~": secret,
		"prod.env.save": secret, "id_rsa.bak.old": secret, "server.key.bak": key}
	for name, content := range bad {
		t.Run(strings.ReplaceAll(name, "/", "_"), func(t *testing.T) {
			root := t.TempDir()
			write(t, root, map[string]string{"data/images/" + name: content, "data/images/a.jpg": "x"})
			_, err := Scan(root, "data/images")
			named := "data/images/" + name
			if dir, _, ok := strings.Cut(name, "/"); ok && strings.HasPrefix(dir, ".") {
				named = "data/images/" + dir + "/"
			} else if name == "x/.ssh/known_hosts" {
				named = "data/images/x/.ssh/"
			}
			refused(t, name, err, "data/images holds files that look like keys or passwords: "+named+" (1 in all)", "move them out of the folder", "secrets:")
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("the message holds the content: %v", err)
			}
		})
	}

	root := t.TempDir()
	write(t, root, map[string]string{"d/.env.example": "x", "d/.env.sample": "x", "d/.env.template": "x", "d/id_rsa.pub": "x",
		"d/ca.pem": "-----BEGIN CERTIFICATE-----\n", "d/piano.key": "notes", "d/environment": "x", "d/credentials.txt": "x",
		"d/services.json": "{}", "d/Info.plist": "x",
		"d/example.env": "x", "d/prod.env.template": "x", "d/prod.sample.env": "x", "d/id_rsa.pub.bak": "x", "d/notes.txt.old": "x", "d/ca.pem.bak": "x"})
	if l, err := Scan(root, "d"); err != nil || l.Files() != 16 {
		t.Errorf("what holds no secret was refused: %v", err)
	}

	many := map[string]string{}
	for i := range 7 {
		many[fmt.Sprintf("d/%d/.env", i)] = secret
	}
	root = t.TempDir()
	write(t, root, many)
	_, err := Scan(root, "d")
	refused(t, "seven", err, "d/4/.env (7 in all): names like these are those of such files.")
	if err != nil && strings.Contains(err.Error(), "d/5/.env") {
		t.Errorf("it names more than five: %v", err)
	}
	write(t, root, map[string]string{"d/0/server.key": key})
	_, err = Scan(root, "d")
	refused(t, "a key among them", err, "(8 in all): a private key is in d/0/server.key; the names of the others are")
}

// Some disks find Data/Images as data/images, but git doesn't, and neither
// does the job's container.
func TestScanRefusesOtherCapitals(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"data/images/a.jpg": "one"})
	if _, err := os.Stat(filepath.Join(root, "Data")); err != nil {
		t.Skip("this disk tells capitals apart")
	}
	for folder, want := range map[string]string{
		"Data/images": "Data is called data on this disk",
		"data/Images": "data/Images is called data/images on this disk",
	} {
		_, err := Scan(root, folder)
		refused(t, folder, err, want)
	}
	if _, err := Scan(root, "data/images"); err != nil {
		t.Error(err)
	}
}

// What goes while a folder is listed is no longer in it.
func TestScanLeavesOutWhatGoesMeanwhile(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"d/a.jpg": "one", "d/gone/c.jpg": "three", "d/gone.pem": "x"})
	t.Cleanup(func() { midScan = nil })
	midScan = func(string) {
		midScan = nil
		if err := errors.Join(os.RemoveAll(filepath.Join(root, "d", "gone")), os.Remove(filepath.Join(root, "d", "gone.pem"))); err != nil {
			t.Error(err)
		}
	}
	l, err := Scan(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(l); !slices.Equal(got, []string{"a.jpg"}) {
		t.Errorf("listed %q", got)
	}
	if _, err := l.Hash(context.Background(), Options{}); err != nil {
		t.Errorf("what is left: %v", err)
	}
}
