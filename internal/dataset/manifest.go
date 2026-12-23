package dataset

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// A data set's manifest lists its files, sorted by path, a line each:
//
//	takt-data 1
//	<sha256> <size> <path>
//
// Its own SHA-256 is the set's ID, so the same files are the same set
// wherever they are, and any change makes another. File times and the
// executable bit are left out: touching a file sends nothing.
const manifestHeader = "takt-data 1\n"

// emptySHA is the hash of an empty file. Labels are often empty: they are
// made where they are needed, never stored or sent.
const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// File is one file of a data set.
type File struct {
	Path   string // from the data folder, slash-separated
	Size   int64
	SHA256 string
}

// Manifest is a data set: its files, sorted by path.
type Manifest struct{ Files []File }

// NewManifest is the data set of files, in any order.
func NewManifest(files []File) (Manifest, error) {
	m := Manifest{Files: slices.Clone(files)}
	slices.SortFunc(m.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return m, m.check()
}

// check refuses a manifest that isn't in the one form a data set has, or
// whose files couldn't all lie in one folder.
func (m Manifest) check() error {
	if len(m.Files) == 0 {
		return errors.New("a data set without files")
	}
	if len(m.Files) > maxFiles {
		return fmt.Errorf("a data set of %d files: %d are the most", len(m.Files), maxFiles)
	}
	sizes := make(map[string]int64, len(m.Files))
	paths := make(map[string]bool, len(m.Files))
	var total int64
	for i, f := range m.Files {
		switch {
		case !ValidPath(f.Path):
			return fmt.Errorf("%q is no path in a data set", f.Path)
		case i > 0 && m.Files[i-1].Path >= f.Path:
			return fmt.Errorf("%q is out of order in the data set", f.Path)
		case !validSHA(f.SHA256):
			return fmt.Errorf("%q has no SHA-256", f.Path)
		case f.Size < 0 || f.Size > math.MaxInt64-total || (f.Size == 0) != (f.SHA256 == emptySHA):
			return fmt.Errorf("%q has a wrong size", f.Path)
		}
		if size, ok := sizes[f.SHA256]; ok && size != f.Size {
			return fmt.Errorf("%q has a wrong size", f.Path)
		}
		sizes[f.SHA256] = f.Size
		paths[f.Path] = true
		total += f.Size
	}
	for _, f := range m.Files {
		for i := range len(f.Path) {
			if f.Path[i] == '/' && paths[f.Path[:i]] {
				return fmt.Errorf("%q is a file and a folder in the data set", f.Path[:i])
			}
		}
	}
	return nil
}

func validSHA(s string) bool {
	return len(s) == 64 && !strings.ContainsFunc(s, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

// ValidID says whether id has the form of a data set's.
func ValidID(id string) bool { return validSHA(id) }

// Encode is the manifest as text.
func (m Manifest) Encode() []byte {
	var b bytes.Buffer
	b.WriteString(manifestHeader)
	for _, f := range m.Files {
		fmt.Fprintf(&b, "%s %d %s\n", f.SHA256, f.Size, f.Path)
	}
	return b.Bytes()
}

// ID names the data set.
func (m Manifest) ID() string {
	sum := sha256.Sum256(m.Encode())
	return hex.EncodeToString(sum[:])
}

// Bytes is the size of all its files.
func (m Manifest) Bytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// ParseManifest reads a manifest someone sent, to its end, and takes only
// what Encode writes.
func ParseManifest(r io.Reader) (Manifest, error) {
	raw, err := io.ReadAll(io.LimitReader(r, int64(maxManifest)+1))
	if err != nil {
		return Manifest{}, err
	}
	if len(raw) > maxManifest {
		return Manifest{}, fmt.Errorf("a data set's manifest over %d bytes", maxManifest)
	}
	text, ok := strings.CutPrefix(string(raw), manifestHeader)
	if !ok {
		return Manifest{}, errors.New("not a data set's manifest")
	}
	var m Manifest
	for line := range strings.Lines(text) {
		line, whole := strings.CutSuffix(line, "\n")
		sha, rest, _ := strings.Cut(line, " ")
		digits, path, _ := strings.Cut(rest, " ")
		size, err := parseSize(digits)
		if err != nil || !whole {
			return Manifest{}, fmt.Errorf("line %d of the data set's manifest is damaged", len(m.Files)+2)
		}
		m.Files = append(m.Files, File{Path: path, Size: size, SHA256: sha})
		if len(m.Files) > maxFiles {
			break // check says so
		}
	}
	return m, m.check()
}

// parseSize reads a number written the one way FormatInt does.
func parseSize(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err == nil && (n < 0 || strconv.FormatInt(n, 10) != s) {
		err = strconv.ErrSyntax
	}
	return n, err
}
