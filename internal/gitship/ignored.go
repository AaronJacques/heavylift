package gitship

import (
	"os"
	"path/filepath"
	"strings"
)

// FolderFiles is how git takes the files in a folder of a repository.
type FolderFiles struct {
	New     string // the first file it would add, neither tracked nor ignored; "" for none
	Ignored bool   // it ignores some
	Tracked bool   // it tracks some
}

// FilesIn says how git takes the files in folder, slash-separated from the
// top of the checkout at repoRoot. A folder that isn't there has none, nor
// does anything that isn't one.
func FilesIn(repoRoot, folder string) (f FolderFiles, err error) {
	if info, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(folder))); err == nil && !info.IsDir() {
		return f, nil
	}
	list := func(args ...string) []string {
		if err != nil {
			return nil
		}
		var out string
		out, err = outputGitEnv(repoRoot, OwnEnv(), append(append([]string{"ls-files", "-z"}, args...), "--", ":(top,literal)"+folder)...)
		return splitZ(out)
	}
	if added := list("--others", "--exclude-standard"); len(added) > 0 {
		f.New = strings.TrimSuffix(added[0], "/")
	}
	// A folder it ignores whole is one line, not each of its files.
	f.Ignored = len(list("--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory")) > 0
	f.Tracked = len(list("--cached")) > 0
	return f, err
}
