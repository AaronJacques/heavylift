package dataset

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidPath says whether p can be a data folder, or a file in one: below
// the folder it is relative to, slash-separated and clean, in UTF-8 without
// control characters, and never git's own. It takes names only Linux has
// (a colon), which reach a container; CheckWindowsNames refuses those for
// Windows.
func ValidPath(p string) bool {
	if !fs.ValidPath(p) || p == "." {
		return false
	}
	for name := range strings.SplitSeq(p, "/") {
		if nameProblem(name) != "" || strings.EqualFold(strings.TrimRight(name, ". "), ".git") {
			return false
		}
	}
	return true
}

// nameProblem says why a file named name can't travel, or "".
func nameProblem(name string) string {
	switch {
	case !utf8.ValidString(name):
		return "is not UTF-8"
	case strings.ContainsFunc(name, unicode.IsControl):
		return "holds a control character"
	case strings.Contains(name, `\`):
		return "holds a backslash"
	}
	return ""
}

// CheckWindowsNames refuses a set whose files can't all exist on Windows:
// a job there would get another folder than the one declared. folder is the
// data folder's path, for the message.
func (m Manifest) CheckWindowsNames(folder string) error {
	refuse := func(p, why string) error {
		return fmt.Errorf("%s can't exist on Windows: %s. Rename it, or run the job in a container", place(folder, p), why)
	}
	names := map[string]string{} // each file and folder in capitals, as Windows compares them
	for _, f := range m.Files {
		for i := 0; i <= len(f.Path); i++ {
			if i < len(f.Path) && f.Path[i] != '/' {
				continue
			}
			p := f.Path[:i]
			capitals := strings.ToUpper(p)
			if other, ok := names[capitals]; ok {
				if other != p {
					return refuse(f.Path, "it differs from "+place(folder, other)+" only in capitals")
				}
				continue
			}
			names[capitals] = p
			if why := windowsNameProblem(p[strings.LastIndexByte(p, '/')+1:]); why != "" {
				return refuse(f.Path, why)
			}
		}
	}
	return nil
}

var windowsDevices = []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"}

func windowsNameProblem(name string) string {
	if i := strings.IndexAny(name, `<>:"|?*`); i >= 0 {
		return fmt.Sprintf("a name there can't hold %c", name[i])
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return "a name there can't end in a dot or a space"
	}
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	port := []rune(base)
	if slices.Contains(windowsDevices, base) ||
		len(port) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && strings.ContainsRune("123456789¹²³", port[3]) {
		return base + " is a device there"
	}
	return ""
}

// decomposed says whether name writes an accent as a character of its own
// after the letter, as macOS programs may: a Linux program looking for the
// usual form doesn't find it.
func decomposed(name string) bool {
	return strings.ContainsFunc(name, func(r rune) bool { return r >= 0x300 && r <= 0x36f })
}

// place is where the file at p is, for a message: below the data folder,
// when it has a name.
func place(folder, p string) string {
	if folder == "" {
		return p
	}
	return folder + "/" + p
}
