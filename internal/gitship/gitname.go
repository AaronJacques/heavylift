package gitship

import "strings"

// GitPart is the path p up to its first part that is git's own (.git: a
// repository's folder, or the file that a worktree or a submodule has), ""
// when it has none. It takes every name that some system opens .git for, as
// git itself refuses them in a commit: Windows and Macs by default take
// capitals for small letters, Windows leaves out dots and spaces at the end,
// has streams (.git::$INDEX_ALLOCATION) and a short name (GIT~1), and a Mac's
// older disks leave out characters nobody sees. A backslash separates parts
// too: p may be from another system than the one it is written on.
func GitPart(p string) string {
	for start := 0; start < len(p); {
		end := len(p)
		if i := strings.IndexAny(p[start:], `/\`); i >= 0 {
			end = start + i
		}
		if opensGit(p[start:end]) {
			return p[:end]
		}
		start = end + 1
	}
	return ""
}

func opensGit(name string) bool {
	name, _, _ = strings.Cut(name, ":")
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x206a && r <= 0x206f, r == 0xfeff:
			return -1
		}
		return r
	}, name)
	name = strings.TrimRight(name, ". ")
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, "git~1")
}
