package dataset

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
)

// Data folders are ignored by git, and so are the keys and passwords
// people keep beside them. Whatever looks like one stops the whole folder
// before anything is sent: Scan goes by names, and Hash, which reads every
// file anyway, by what is in the JSON ones.

// secretDirs hold keys whatever their files are called.
var secretDirs = []string{".aws", ".ssh", ".gnupg", ".git"}

func isSecretDir(name string) bool { return slices.Contains(secretDirs, strings.ToLower(name)) }

// secretNames are files that hold keys or passwords, in small letters.
var secretNames = []string{".envrc", "*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx", "id_rsa*", "id_ed25519*", "id_ecdsa*",
	".netrc", ".npmrc", ".pypirc", "credentials*.json", "*service-account*.json", "*service_account*.json", "*serviceaccount*.json",
	"*firebase-adminsdk*.json", "google-services*.json", "googleservice-info*.plist", ".git"}

// isSecretName says whether a file called name holds keys or passwords.
// maybe: only what is in it can tell (holdsPrivateKey).
func isSecretName(name string) (secret, maybe bool) {
	name = strings.ToLower(name)
	ext := path.Ext(name)
	if name == ".env" || strings.HasPrefix(name, ".env.") {
		return !slices.Contains([]string{".example", ".sample", ".template"}, ext), false
	}
	if ext == ".pem" || ext == ".key" {
		return false, true
	}
	return ext != ".pub" && slices.ContainsFunc(secretNames, func(pattern string) bool {
		ok, _ := path.Match(pattern, name)
		return ok
	}), false
}

// holdsPrivateKey says whether a PEM file starts with a private key: a
// certificate is public.
func holdsPrivateKey(root *os.Root, name string) (bool, error) {
	f, err := root.OpenFile(name, openFlags, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 4096)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	return bytes.Contains(head[:n], privateKey), nil
}

var privateKey = []byte("PRIVATE KEY")

// mayHoldKey says whether a file called name, whose name tells nothing, is
// of the kind keys come in: Google's go by any name, in JSON.
func mayHoldKey(name string) bool { return strings.EqualFold(path.Ext(name), ".json") }

// keyFinder looks for a private key in what is written to it.
type keyFinder struct {
	found bool
	tail  []byte // the end of what came, which may be the start of one
}

func (k *keyFinder) Write(p []byte) (int, error) {
	if !k.found {
		seam := append(k.tail, p[:min(len(p), len(privateKey)-1)]...)
		k.found = bytes.Contains(seam, privateKey) || bytes.Contains(p, privateKey)
		if len(p) >= len(privateKey) {
			seam = append(seam[:0], p[len(p)-len(privateKey)+1:]...)
		}
		k.tail = seam[max(0, len(seam)-len(privateKey)+1):]
	}
	return len(p), nil
}

// secretsError names what was found, never what is in it.
func secretsError(folder string, found []string) error {
	return fmt.Errorf("%s holds files that look like keys or passwords: %s (%d in all). Takt never sends these as data: move them out of the folder, or declare them under secrets:",
		folder, strings.Join(found[:min(len(found), 5)], ", "), len(found))
}
