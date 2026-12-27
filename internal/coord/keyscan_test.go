package coord

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// newKey is a fresh private key as openssl genpkey writes one.
func newKey(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// A private key in a new file of any repository a job ships stops the job
// before anything is sent, of the others either, and takt doctor says so.
func TestAPrivateKeyInAnyRepositoryStopsTheJob(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'gc.auto=0' 'maintenance.auto=false'")
	base, state := realTempDir(t), t.TempDir()
	app, lib, sub := filepath.Join(base, "webapp"), filepath.Join(base, "lib"), filepath.Join(base, "sub")
	gitRepoAt(t, lib, map[string]string{"a.txt": "a\n"})
	gitRepoAt(t, sub, map[string]string{"a.txt": "a\n"})
	gitRepoAt(t, app, map[string]string{"Dockerfile": "FROM scratch\n"})
	gitIn(t, app, "submodule", "-q", "add", sub, "vendor/sub")
	gitIn(t, app, "commit", "-qm", "two")

	ship := func() error {
		j := model.Job{ID: "j", Command: "true", WorkDir: app, WithDirs: []string{"../lib"}}
		_, err := ShipProject(context.Background(), NewClient(state), nil, &j)
		return err
	}
	key := newKey(t)
	for where, dir := range map[string]string{"snapshot webapp": app, "--with " + lib: lib, "submodule vendor/sub": filepath.Join(app, "vendor", "sub")} {
		file := filepath.Join(dir, "prod.json")
		if err := os.WriteFile(file, []byte("the key:\n"+key), 0o600); err != nil {
			t.Fatal(err)
		}
		errs := map[string]error{"takt run": ship()}
		if dir != lib { // doctor knows the repositories of takt.yml only
			_, errs["takt doctor"] = PreviewExclude(app, nil, nil)
		}
		for who, err := range errs {
			if err == nil || !strings.Contains(err.Error(), where) || !strings.Contains(err.Error(), "a private key is in prod.json") {
				t.Errorf("%s, %s: %v", where, who, err)
			}
		}
		if left, _ := os.ReadDir(filepath.Join(state, "repos")); len(left) > 0 {
			t.Fatalf("%s: something was sent: %v", where, left)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := ship(); err != nil {
		t.Fatalf("without the key: %v", err)
	}
}
