package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// guide is the page that says how to connect a project, and guideBlock the
// code block in it that has part, without its indent.
const guide = "../../docs/_start/first-job.md"

func guideBlock(t *testing.T, part string) string {
	t.Helper()
	b, err := os.ReadFile(guide)
	if err != nil {
		t.Fatal(err)
	}
	var block []string
	in, indent := false, ""
	for _, line := range strings.Split(string(b), "\n") {
		text := strings.TrimLeft(line, " ")
		if !strings.HasPrefix(text, "```") {
			if in {
				block = append(block, strings.TrimPrefix(line, indent))
			}
			continue
		}
		if in = !in; in {
			block, indent = nil, line[:len(line)-len(text)]
		} else if s := strings.Join(block, "\n") + "\n"; strings.Contains(s, part) {
			return s
		}
	}
	t.Fatalf("no code block with %q in %s", part, guide)
	return ""
}

// guideShells are the shells the guide's commands are for.
func guideShells(t *testing.T) (out []string) {
	for _, sh := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(sh); err != nil {
			t.Logf("no %s here", sh)
			continue
		}
		out = append(out, sh)
	}
	return out
}

// The guide's list for .gitignore was shorter than its search, and the search
// missed the default branch, what a file in the history once had in it, and
// names with an umlaut. Each name on the list has a file here in every place,
// and each word of the search one that the list ignores, or a reason why not.
func TestTheGuideFindsWhatWouldGo(t *testing.T) {
	ignore := guideBlock(t, "# .gitignore")
	search := guideBlock(t, "git ls-files -z")
	names := []string{"schlüssel-küche.p12"}
	if runtime.GOOS != "windows" { // where no name can have a "
		names = append(names, `a "b".pem`)
	}
	samples := map[string][]string{
		".env*": {".env", ".env.production"}, "*.env": {"prod.env"}, "*.env.local": {"prod.env.local"}, ".secret*": {".secret.local"}, ".netrc": {".netrc"},
		"*[Ss]ecret*.json": {"client_secret.json", "client_secret_1-a.apps.example.com.json", "secrets.json"}, "*[Ss]ecret*.y*ml": {"secrets.yml", "appSecrets.yaml"},
		"*[Ss]ecret*.toml": {"secrets.toml"}, "*[Ss]ecret*.properties": {"secrets.properties"}, "*[Ss]ecret*.csv": {"secret.csv"}, "*[Ss]ecret*.txt": {"deploy-secret.txt"},
		"*[Cc]redential*.json": {"credentials.json", "my-Credential-1.json"}, "*[Cc]redential*.y*ml": {"credentials.yml", "credentials.yaml"},
		"*[Cc]redential*.toml": {"credentials.toml"}, "*[Cc]redential*.properties": {"credentials.properties"}, "*[Cc]redential*.csv": {"credentials.csv"}, "*[Cc]redential*.txt": {"credentials.txt"},
		".aws/": {".aws/credentials"}, "*[Ss]ervice*[Aa]ccount*.json": {"service-account.json", "service_account.json", "serviceAccountKey.json"},
		"*[Kk]ey.json": {"key.json", "new-key.json", "sa-private-key.json", "privateKey.json"}, "*[Kk]eyfile*.json": {"keyfile.json", "gcp-Keyfile-1.json"},
		"*-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f].json": {"demo-project-0f9a1b2c3d4e.json"},
		"*adminsdk*.json": {"demo-firebase-adminsdk-x1.json"}, "id_rsa": {"id_rsa"}, "id_ecdsa": {"id_ecdsa"}, "id_ed25519": {"id_ed25519"},
		"*.pem": {"a.pem"}, "*.key": {"a.key"}, "*.p8": {"a.p8"}, "*.p12": {"a.p12"}, "*.pfx": {"a.pfx"}, "*.jks": {"a.jks"}, "*.keystore": {"app.keystore"},
	}
	list := strings.Fields(strings.TrimPrefix(ignore, "# .gitignore"))
	for _, p := range list {
		if len(samples[p]) == 0 && p != "!.env.example" {
			t.Errorf("%s is on the guide's list and has no file in this test", p)
		}
	}
	for p, files := range samples {
		if !slices.Contains(list, p) {
			t.Errorf("%s is missing in the guide's list", p)
		}
		names = append(names, files...)
	}
	// What the search finds and the list leaves to whoever reads its result.
	kept := map[string]string{
		".env.example":               "made to be shared",
		".npmrc":                     "belongs in git without a token",
		"config/prod.json":           "production settings: tracked, so under exclude",
		"src/secrets.ts":             "code, and git would say nothing about a new file it ignores",
		"src/credential_store.go":    "code",
		"secrets/db.conf":            "the folder may hold code",
		"config/credentials.yml.enc": "encrypted, made to be committed",
		"k8s/service-account.yaml":   "names an account, and has no key",
	}
	_, words, _ := strings.Cut(search, "names='")
	words, _, _ = strings.Cut(words, "'")
	for _, word := range regexp.MustCompile(`[a-z0-9_]+`).FindAllString(words, -1) {
		if !slices.ContainsFunc(names, func(n string) bool { return strings.Contains(strings.ToLower(n), word) }) && word != "npmrc" && word != "prod" {
			t.Errorf("the search has %s, and no name for it that the list ignores is in this test", word)
		}
	}

	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all := func(folder string) {
		for i, n := range names {
			write(folder+"/"+n, strings.Repeat("x", i+1)+folder+"\n")
		}
	}
	commit := func(text string) {
		git("add", "-A", "-f")
		git("commit", "-q", "-m", text)
	}
	const key = "-----BEGIN PRIVATE KEY-----\n"
	git("init", "-q", "-b", "takt")
	// In the history alone: by name, by content, and in a merge itself.
	all("old")
	write("settings.txt", key)
	write("src/app.js", "")
	commit("a")
	git("rm", "-r", "-q", "old")
	write("settings.txt", "clean\n")
	commit("b")
	git("branch", "side")
	write("x", "")
	commit("c")
	git("checkout", "-q", "side")
	write("y", "")
	commit("d")
	git("checkout", "-q", "takt")
	git("merge", "-q", "--no-commit", "--no-ff", "side")
	write("merged/a.pem", "")
	commit("e")
	git("rm", "-r", "-q", "merged")
	git("commit", "-q", "-m", "f")
	// In the default branch alone.
	git("checkout", "-q", "-b", "other")
	all("main")
	write("main/notes.txt", key)
	commit("g")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("checkout", "-q", "takt")
	// In the checkout, tracked.
	all("now")
	write("now/.npmrc", "//registry.example.com/:_authToken=abc\n")
	for n := range kept {
		write("kept/"+n, "")
	}
	write("fine/npmrc.txt", "//registry.example.com/:_authToken=${NPM_TOKEN}\n")
	commit("h")
	write("new.txt", key)

	for _, sh := range guideShells(t) {
		cmd := exec.Command(sh, "-c", search)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, _ := cmd.CombinedOutput()
		found := strings.Split(string(out), "\n")
		want := []string{"settings.txt", "merged/a.pem", "main/notes.txt", "now/.npmrc", "new.txt"}
		for _, n := range names {
			want = append(want, "old/"+n, "main/"+n, "now/"+n)
		}
		for n := range kept {
			want = append(want, "kept/"+n)
		}
		for _, w := range want {
			if !slices.Contains(found, w) {
				t.Errorf("%s: not found: %s", sh, w)
			}
		}
		for _, not := range []string{"src/app.js", "fine/npmrc.txt", "x"} {
			if slices.Contains(found, not) {
				t.Errorf("%s: found %s", sh, not)
			}
		}
		if strings.Contains(string(out), "fatal") || strings.Contains(string(out), "PRIVATE") {
			t.Errorf("%s:\n%s", sh, out)
		}
	}

	// With the list in .gitignore, none that turns up later would go, but those
	// with a reason.
	write(".gitignore", ignore)
	all("later")
	var stay []string
	for n := range kept {
		write("later/"+n, "")
		stay = append(stay, "later/"+n)
	}
	slices.Sort(stay)
	got := strings.Split(git("ls-files", "-o", "--exclude-standard", "later"), "\n")
	slices.Sort(got)
	if !slices.Equal(got, stay) {
		t.Errorf("would be sent:\n%s\nwant only:\n%s", strings.Join(got, "\n"), strings.Join(stay, "\n"))
	}
}

// ask, from the guide, prints what the guide says, and what the hook answers
// for a command with quotes and backslashes in it: it took those for "stays here".
func TestTheGuidesAskIsTheHooksAnswer(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.Mkdir(filepath.Join(dir, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, text := range map[string]string{
		filepath.Join(dir, ".devcontainer", "devcontainer.json"): guideBlock(t, `"dockerfile": "Dockerfile"`),
		filepath.Join(dir, ".devcontainer", "Dockerfile"):        guideBlock(t, "FROM "),
		filepath.Join(dir, "takt.yml"):                           guideBlock(t, "move: [npm test"),
		filepath.Join(bin, "takt"):                               "#!/bin/sh\nTAKT_TEST_MAIN_ARGS='[\"hook\",\"pre-tool\"]' exec '" + os.Args[0] + "' '-test.run=^$'\n",
	} {
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := filepath.Base(dir)
	script := guideBlock(t, "ask() {") + `ask 'pytest -m "not slow" 2>&1 | tail -5'
ask 'npx jest -t "a\\.b" && echo "<ok>"'
ask 'grep -c "a\"b" x.txt'
ask 'python3 train.py --epochs 1 < in.txt'
`
	want := guideBlock(t, "npm run lint: stays here") +
		`pytest -m "not slow" 2>&1 | tail -5: takt run --name "` + name + `: pytest not slow" --from-hook command -- pytest -m "not slow" 2>&1 | tail -5
npx jest -t "a\\.b" && echo "<ok>": takt run --name "` + name + `: a\\" --from-hook command -- npx jest -t "a\\.b" && echo "<ok>"
grep -c "a\"b" x.txt: stays here
python3 train.py --epochs 1 < in.txt: refused
`
	// From a file: as an argument, Git Bash gets it without some of its \.
	file := filepath.Join(bin, "ask.sh")
	if err := os.WriteFile(file, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sh := range guideShells(t) {
		cmd := exec.Command(sh, filepath.ToSlash(file))
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TAKT_JOB_ID=", "TAKT_HOOK=", "TAKT_SCRATCH=off")
		out, err := cmd.CombinedOutput()
		if got := string(out); err != nil || got != want {
			t.Errorf("%s: %v\n%s\nwant\n%s", sh, err, got, want)
		}
	}
}
