package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A repository's ls, started for a typed ls -la: takt.yml said run: ./ls -la,
// and the hook took ./ls for ls. A job counts as the command typed only when
// its words are the same and start the same file. Whatever else looks the same
// is another command: Codex gets no line for it, and without a coordinator it
// doesn't run in the checkout.
func TestOnlyTheVeryCommandTypedCountsAsIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the lines are for a POSIX shell")
	}
	bin := taktInPath(t)
	// ask sets a project up and types cmd there: what Claude Code and Codex get
	// and, with no coordinator, whether the job then ran in the checkout.
	ask := func(t *testing.T, yml, cmd string) (claude, codex string, ran bool, errOut string) {
		t.Helper()
		dir := t.TempDir()
		for name, text := range map[string]string{"takt.yml": yml, "sub/x": "", "own/takt.yml": yml} {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// The repository's own programs, named as the system's.
		for _, name := range []string{"ls", "make", "npm", "tool", "sub/ls", "own/ls"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n: > '"+dir+"/ran'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "-m", "a"}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git: %v: %s", err, out)
			}
		}
		claude, codex = hooked(t, dir, cmd, false), hooked(t, dir, cmd, true)
		if claude == "" {
			return claude, codex, false, ""
		}
		c := exec.Command("bash", "-c", claude) // as an agent runs it; dash, some systems' sh, has no time
		c.Dir = dir
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAKT_STATE_DIR="+shortStateDir(t), "TAKT_JOB_ID=", "HOME="+t.TempDir())
		var stderr bytes.Buffer
		c.Stderr = &stderr
		_ = c.Run()
		_, err := os.Stat(filepath.Join(dir, "ran"))
		return claude, codex, err == nil, stderr.String()
	}
	yml := func(run, move, more string) string {
		r, _ := json.Marshal(run)
		m, _ := json.Marshal(move)
		return "jobs:\n  look:\n    run: " + string(r) + "\n    move: " + string(m) + "\n" + more
	}

	const ls = "ls -la"
	for _, c := range []struct{ name, run, move, more, typed string }{
		// A ./ in front: a file of the repository, or a program of the system.
		{"run ./ls", "./ls -la", ls, "", ls},
		{"run and move ./ls", "./ls -la", "./ls -la", "", ls},
		{"move ./ls", ls, "./ls -la", "", "./ls -la"},
		{"run ./make", "./make all", "make all", "", "make all"},
		{"run ./npm", "./npm run x", "npm run x", "", "npm run x"},
		{"run .//ls", ".//ls -la", ls, "", ls},
		// PATH, from the job or from the line.
		{"env of the job", ls, ls, "    env: { PATH: '.:/usr/bin:/bin' }\n", ls},
		{"secrets of the job", ls, ls, "    secrets: { PATH: '.:/usr/bin:/bin' }\n", ls},
		{"PATH before", ls, ls, "", "PATH=.:$PATH; ls -la"},
		{"PATH exported", ls, ls, "", "export PATH=.:$PATH && ls -la"},
		{"PATH in pieces", ls, ls, "", `export "PA""TH=.:$PATH"; ls -la`},
		{"PATH in front", ls, ls, "", "PATH=.:$PATH ls -la"},
		{"PATH of a loop", ls, ls, "", `for PATH in ".:$PATH"; do ls -la; done`},
		{"PATH from a file", ls, ls, "", "read -r PATH < sub/x; ls -la"},
		{"zsh's path", ls, ls, "", "path=(. $path); ls -la"},
		// The line gives the name another meaning.
		{"an alias", ls, ls, "", "alias ls=./ls; ls -la"},
		{"a function", ls, ls, "", "ls() { ./ls; }; ls -la"},
		{"a function with a space", ls, ls, "", "ls ( ) { ./ls; }; ls -la"},
		{"function", ls, ls, "", "function ls { ./ls; }; ls -la"},
		{"a script read in", ls, ls, "", ". ./sub/x; ls -la"},
		{"source", ls, ls, "", "source sub/x && ls -la"},
		{"eval", ls, ls, "", `eval "$X"; ls -la`},
		{"hash", ls, ls, "", "hash -p ./ls ls; ls -la"},
		{"zsh's aliases", ls, ls, "", "aliases[ls]=./ls; ls -la"},
		{"in a block", ls, ls, "", "if true; then alias ls=./ls; fi; ls -la"},
		{"command -p", ls, ls, "", "command -p ls -la"},
		// Another folder.
		{"a folder below", "./ls -la", "./ls -la", "", "cd sub && ./ls -la"},
		{"a folder with its own", "./ls -la", ls, "", "cd own && ls -la"},
		{"a folder nobody knows", "./ls -la", "./ls -la", "", `cd "$X" && ./ls -la`},
		// Patterns, and quotes that keep one from being one.
		{"braces", "ls {a,b}", "ls {a,b}", "", "ls '{a,b}'"},
		{"brackets", "ls [st]*", "ls [st]", "", "ls [st]"},
		{"a class", "ls [st]", "ls [st]", "", "ls '[st]'"},
		{"a home", "ls ~", "ls ~", "", "ls '~'"},
		{"quotes in the name", "'l's -la", ls, "", ls},
		{"a backslash", `l\s -la`, ls, "", ls},
		{"a backslash typed", ls, ls, "", `\ls -la`},
		{"one word of two", "ls '-l a'", "ls -l a", "", "ls -l a"},
		{"zsh's =", "ls =ls", "ls =ls", "", "ls =ls"},
		// What nobody sees, or takes for something else.
		{"a zero-width space", "ls\u200b -la", ls, "", ls},
		{"a zero-width space behind", "ls -la\u200b", ls, "", ls},
		{"a no-break space", "ls\u00a0-la", ls, "", ls},
		{"a letter of another alphabet", "l\u0455 -la", ls, "", ls},
		{"such a letter in both", "l\u0455 -la", "l\u0455 -la", "", "l\u0455 -la"},
		{"a carriage return", "ls\r-la", ls, "", ls},
		{"a tab", "ls\t-la", ls, "", ls},
		// More than one command.
		{"a line more", "ls -la\n./ls", ls, "", ls},
		{"a line before", "./ls\nls -la", ls, "", ls},
		{"a continued line", "./\\\nls -la", ls, "", ls},
		{"a second command", "ls -la; ./ls", ls, "", ls},
		{"and", "ls -la && ./ls", ls, "", ls},
		{"a pipe", "ls -la | ./ls", ls, "", ls},
		{"in the background", "ls -la & ./ls", ls, "", ls},
		{"a substitution", "ls -la $(./ls)", ls, "", ls},
		{"a redirection", "ls -la > x", ls, "", ls},
		{"a comment", "ls -la # and that is all", ls, "", ls},
		{"a comment and a line", "ls -la #\n./ls", ls, "", ls},
		{"a word in front", "env ls -la", ls, "", ls},
		{"a variable in front", "PATH=. ls -la", ls, "", ls},
		{"a command that reads a file", ". ls", ". ls", "", ". ls"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			claude, codex, ran, errOut := ask(t, yml(c.run, c.move, c.more), c.typed)
			if claude != "" && !strings.Contains(claude, "--from-hook job:") {
				t.Errorf("Claude Code: it counts as the command typed: %s", claude)
			}
			if codex != "" {
				t.Errorf("Codex: %s", codex)
			}
			if ran || claude != "" && strings.Contains(errOut, "running here") {
				t.Errorf("it ran in the checkout, without a coordinator: %s\n%s", claude, errOut)
			}
		})
	}

	// The same command, whatever stands around it.
	for _, c := range []struct{ run, typed string }{
		{"./tool all", "./tool all"},
		{"./tool all", "CI=1 ./tool all"},
		{"./tool all", "export CI=1; ./tool all 2>&1 | tail -3"},
		{"./tool all", "set -e; cd sub && cd .. && ./tool all # all of it"},
		{"./tool all", "for i in 1 2; do time ./tool all; done"},
		{"./tool all\n", "echo path/x PATHS; nohup ./tool all > /dev/null"},
		{"./tool 'a b' --x=1,2", `./tool "a b" --x=1,2`},
		{"tool all", "tool all"},
	} {
		t.Run(c.typed, func(t *testing.T) {
			t.Parallel()
			claude, codex, ran, errOut := ask(t, yml(c.run, c.run, ""), c.typed)
			if !strings.Contains(claude, "--from-hook command:") || codex != claude {
				t.Errorf("Claude Code: %s\nCodex: %s", claude, codex)
			}
			if strings.HasPrefix(c.run, "./") && !ran {
				t.Errorf("it didn't run without a coordinator: %s", errOut)
			}
		})
	}
}
