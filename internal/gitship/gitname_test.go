package gitship

import "testing"

func TestGitPartTakesEveryNameOfGitsFolder(t *testing.T) {
	for p, want := range map[string]string{
		".git":                     ".git",
		".git/config":              ".git",
		"lib/.git/hooks/pre-push":  "lib/.git",
		"lib/.git":                 "lib/.git",
		".GIT/config":              ".GIT",
		"a/.Git./config":           "a/.Git.",
		".git . ./config":          ".git . .",
		".git::$INDEX_ALLOCATION/": ".git::$INDEX_ALLOCATION",
		"git~1/config":             "git~1",
		"GIT~1":                    "GIT~1",
		".g\u200cit/config":        ".g\u200cit",
		"\ufeff.git":               "\ufeff.git",
		`a\.git\config`:            `a\.git`,
		"":                         "",
		".":                        "",
		".gitignore":               "",
		".github/workflows/x.yml":  "",
		"app.git/config":           "",
		"git/config":               "",
		"...git/x":                 "",
		"git~10":                   "",
		"out/.gitkeep":             "",
	} {
		if got := GitPart(p); got != want {
			t.Errorf("%q: %q, want %q", p, got, want)
		}
	}
}
