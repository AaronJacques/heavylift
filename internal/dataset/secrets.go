package dataset

import (
	"bytes"
	"crypto/sha256"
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
// file anyway, by what is in those of text.

// secretDirs hold keys whatever their files are called.
var secretDirs = []string{".aws", ".ssh", ".gnupg", ".git"}

func isSecretDir(name string) bool { return slices.Contains(secretDirs, strings.ToLower(name)) }

// secretNames are files that hold keys or passwords, in small letters.
var secretNames = []string{".envrc", "*.p12", "*.pfx", "*.p8", "*.ppk", "*.jks", "*.keystore", "*.kdbx", "id_rsa*", "id_ed25519*", "id_ecdsa*",
	".netrc", ".npmrc", ".pypirc", ".git-credentials", "credentials*.json", "*service-account*.json", "*service_account*.json", "*serviceaccount*.json",
	"*firebase-adminsdk*.json", "google-services*.json", "googleservice-info*.plist", ".git"}

// backups end the names of copies that editors and people keep of a file.
var backups = []string{".bak", ".orig", ".old", ".save", "~"}

// original is the name of the file that one called name is, or is a copy of,
// in small letters.
func original(name string) string {
	name = strings.ToLower(name)
	for i := 0; i < len(backups); i++ {
		if rest, ok := strings.CutSuffix(name, backups[i]); ok {
			name, i = rest, -1 // a copy of a copy
		}
	}
	return name
}

// isSecretName says whether a file called name holds keys or passwords.
// maybe: only what is in it can tell (holdsPrivateKey).
func isSecretName(name string) (secret, maybe bool) {
	name = original(name)
	ext := path.Ext(name)
	if stem, ok := strings.CutSuffix(name, ".env"); ok || strings.HasPrefix(name, ".env.") {
		return !slices.ContainsFunc([]string{"example", "sample", "template"}, func(kind string) bool {
			return ext == "."+kind || ok && strings.HasSuffix(stem, kind)
		}), false
	}
	if ext == ".pem" || ext == ".key" {
		return false, true
	}
	return ext != ".pub" && slices.ContainsFunc(secretNames, func(pattern string) bool {
		ok, _ := path.Match(pattern, name)
		return ok
	}), false
}

// holdsPrivateKey says whether a PEM file holds a private key: a certificate
// is public, but the key may come after it.
func holdsPrivateKey(root *os.Root, name string) (bool, error) {
	f, err := root.OpenFile(name, openFlags, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	k := new(keyFinder)
	_, err = io.Copy(k, io.LimitReader(f, MaxSearched))
	return k.found, err
}

var privateKey = []byte("PRIVATE KEY")

// MaxSearched is the largest file searched for a key whatever its name: a
// notebook with its pictures is smaller.
const MaxSearched = 8 << 20

// isText says whether a file that starts with head holds text, as git tells.
func isText(head []byte) bool { return bytes.IndexByte(head[:min(len(head), 8000)], 0) < 0 }

// searchFor is what looks for a key in a file called name of size bytes that
// starts with head: nil for images and whatever else isn't text. Google's
// keys go by any name, in JSON, which holds little else that says so. In
// other text, which may well speak of keys, only a key itself counts.
func searchFor(name string, size int64, head []byte) *keyFinder {
	switch {
	case mayHoldKey(name):
		return new(keyFinder)
	case size > MaxSearched || !isText(head):
		return nil
	}
	return &keyFinder{whole: true}
}

// mayHoldKey says whether a file called name, whose name tells nothing, is
// of the kind keys come in.
func mayHoldKey(name string) bool { return path.Ext(original(name)) == ".json" }

// keyFinder looks for a private key in what is written to it.
type keyFinder struct {
	whole bool // the key itself, not only words that say there is one
	found bool
	tail  []byte // the end of what came, which may be the start of one
}

func (k *keyFinder) Write(p []byte) (int, error) {
	reach, in := len(privateKey)-1, func(b []byte) bool { return bytes.Contains(b, privateKey) }
	if k.whole {
		reach, in = 2*keyStart, holdsKey
	}
	if !k.found {
		seam := append(k.tail, p[:min(len(p), reach)]...)
		k.found = in(seam) || in(p)
		if len(p) >= reach {
			seam = append(seam[:0], p[len(p)-reach:]...)
		}
		k.tail = seam[max(0, len(seam)-reach):]
	}
	return len(p), nil
}

const (
	// keyStart: this soon after the line that announces a key, there is some
	// of it, also when a header or the quotes of a program come between.
	keyStart = 512
	// keyRun: so many of a key's letters come in a row, which neither words
	// nor "MIIE..." in a manual have.
	keyRun = 40
)

// holdsKey says whether b holds a private key as text, as ssh, OpenSSL and
// PGP write it: the line that announces one, and then the key.
func holdsKey(b []byte) bool {
	key, _ := nextKey(b)
	return key != nil
}

// nextKey is the first private key in b, from after the line that announces
// it to the one that ends it, and what follows that first line. It is nil when
// there is none.
func nextKey(b []byte) (key, after []byte) {
	for {
		at := bytes.Index(b, privateKey)
		if at < 0 {
			return nil, nil
		}
		before := b[max(0, at-32):at]
		b = b[at+len(privateKey):]
		rest, ok := bytes.CutPrefix(bytes.TrimPrefix(b, []byte(" BLOCK")), []byte("-----"))
		if !ok || !bytes.Contains(before, []byte("-----BEGIN ")) {
			continue
		}
		start, _, _ := bytes.Cut(rest[:min(len(rest), keyStart)], []byte("-----"))
		if len(keyRuns(start)) > 0 {
			key, _, _ = bytes.Cut(rest, []byte("-----"))
			return key, b
		}
	}
}

// keyRuns are the parts of b that only a key has: keyRun of its letters in a
// row, or more.
func keyRuns(b []byte) (runs [][]byte) {
	for len(b) > 0 {
		n := bytes.IndexFunc(b, func(c rune) bool {
			return !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '+' || c == '/')
		})
		if n < 0 {
			n = len(b)
		}
		for i := keyRun; i <= n; i++ {
			if !monotonous(b[i-keyRun : i]) {
				runs = append(runs, b[:n])
				break
			}
		}
		b = b[min(n+1, len(b)):]
	}
	return runs
}

// KeySum tells one private key from another. It says nothing of what is in it.
type KeySum [sha256.Size]byte

// PrivateKeys are the private keys in a file that holds b, each the same
// however it is written: as PEM, with other line ends or in the quotes of a
// JSON file. There are none in what isn't text, nor in more than MaxSearched
// bytes: nobody looks there.
func PrivateKeys(b []byte) []KeySum {
	if len(b) > MaxSearched || !isText(b) {
		return nil
	}
	var sums []KeySum
	for {
		var key []byte
		if key, b = nextKey(b); key == nil {
			return sums
		}
		h := sha256.New()
		for _, run := range keyRuns([]byte(lineEnds.Replace(string(key)))) {
			h.Write(run)
		}
		sums = append(sums, KeySum(h.Sum(nil)))
	}
}

// lineEnds makes a line's end of what stands for one in quotes, whose letter
// would count as the key's.
var lineEnds = strings.NewReplacer(`\r`, "\n", `\n`, "\n")

// monotonous says that b, which could be a key, has too few letters for one:
// XXXX... stands for a key in manuals.
func monotonous(b []byte) bool {
	var seen [256]bool
	n := 0
	for _, c := range b {
		if !seen[c] {
			seen[c] = true
			n++
		}
	}
	return n < 10
}

// finding is something that looks like a key or password.
type finding struct {
	path   string
	inside bool // a key is in it; otherwise its name says so
}

// secretsError names what was found and why, never what is in it.
func secretsError(folder string, found []finding) error {
	shown := found[:min(len(found), 5)]
	var all, keys []string
	for _, f := range shown {
		all = append(all, f.path)
		if f.inside {
			keys = append(keys, f.path)
		}
	}
	why := "a private key is in " + strings.Join(keys, ", ")
	switch {
	case len(keys) == 0:
		why = "names like these are those of such files"
	case len(keys) < len(shown):
		why += "; the names of the others are those of such files"
	}
	return fmt.Errorf("%s holds files that look like keys or passwords: %s (%d in all): %s. Takt never sends these as data: move them out of the folder, or declare them under secrets:",
		folder, strings.Join(all, ", "), len(found), why)
}
