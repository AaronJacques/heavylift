package hook

import (
	"slices"
	"strings"
	"testing"
)

// The rows of the review: a command that reads none of what an earlier one in
// its group does was refused, with a line for input it never had.
func TestOnlyACommandThatGetsTheInputIsRefused(t *testing.T) {
	dir := gitRepo(t, "webapp", map[string]string{"takt.yml": "jobs:\n  imp: { run: python3 imp.py, move: python3 imp.py }\n"})
	const jest, npm = `takt run --name "webapp: jest" --from-hook command -- npx jest`, `takt run --name "webapp: npm test" --from-hook command -- npm test`
	moved := map[string]string{
		// The input is another command's.
		`if grep -q foo <<< "$out"; then npx jest; fi`:            jest,
		`if grep -q foo < in.txt; then npx jest; fi`:              jest,
		`if ! grep -q foo < in.txt; then echo; else npx jest; fi`: jest,
		"{ cat <<EOF\nx\nEOF\nnpm test; }":                        npm,
		"{ cat < in.txt; npm test; }":                             npm,
		"(cat < in.txt; npm test)":                                npm,
		"while grep -q x < in.txt; do npm test; done":             npm,
		"until grep -q x <<< y; do npm test; done":                npm,
		"for f in a b; do wc -l < $f; npm test; done":             npm,
		"if cat in.txt | grep -q x; then npm test; fi":            npm,
		"cat in.txt | grep -q x && npm test":                      npm,
		"cat in.txt | while read f; do echo $f; done; npm test":   npm,
		"cat in.txt | { cat; }; npm test":                         npm,
		"cat in.txt | (cat); npm test":                            npm,
		"(exec < in.txt; cat); npm test":                          npm,
		"(cat) < in.txt; npm test":                                npm,
		"diff <(ls a) <(ls b) || npm test":                        npm,
		// No redirection at all.
		`if [[ $a < $b ]]; then npm test; fi`:                      npm,
		`if [[ $a > $b && ( $a < $c || $d ) ]]; then npm test; fi`: npm,
		`[[ $x =~ ^(a|b)$ ]] && npm test`:                          npm,
		"if (( a < 3 )); then npm test; fi":                        npm,
		"for ((i=0; i<3; i++)); do npm test; done":                 npm,
		// Another descriptor than the one it reads.
		"exec 3< in.txt; npm test":    npm,
		"exec {fd}< in.txt; npm test": npm,
		"npm test 3< in.txt":          npm,
		"npm test 10< in.txt":         npm,
		"{ npm test; } 3< in.txt":     npm,
		"{ npm test; } 9> lock":       npm,
		// /dev/null is no input, and the innermost wins.
		"cat in.txt | { npm test < /dev/null; }":  npm,
		"cat in.txt | { npm test; } < /dev/null":  npm,
		"cat in.txt | (npm test) < /dev/null":     npm,
		"{ { npm test; } < /dev/null; } < in.txt": npm,
		"exec < /dev/null; npm test":              npm,
		"npm test <&-":                            npm,
		"npm test <&0":                            npm,
	}
	for cmd, line := range moved {
		got := answerTo(t, cmd, dir)
		if want := strings.Replace(cmd, strings.TrimPrefix(line, line[:strings.Index(line, " -- ")+4]), line, 1); got != want {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, want)
		}
	}
	// These get it.
	for cmd, line := range map[string]string{
		"cat in.txt | npx jest":                                   "sh -c 'cat in.txt | npx jest'",
		"npx jest < in.txt":                                       "sh -c 'npx jest < in.txt'",
		"npx jest 0< in.txt":                                      "sh -c 'npx jest < in.txt'",
		"cat in.txt | if npx jest; then echo; fi":                 "sh -c 'cat in.txt | npx jest'",
		"cat in.txt | if true; then npx jest; fi":                 "sh -c 'npx jest < INPUT'",
		"cat in.txt | { cat < b; npx jest; }":                     "sh -c 'npx jest < INPUT'",
		"cat in.txt | (cd /; npx jest)":                           "sh -c 'npx jest < INPUT'",
		"if true; then npx jest; fi < in.txt":                     "sh -c 'npx jest < INPUT'",
		"cat a | { npx jest; } < in.txt":                          "sh -c 'npx jest < INPUT'",
		"{ { npx jest; } < in.txt; } < /dev/null":                 "sh -c 'npx jest < INPUT'",
		"while true; do npx jest; done < in.txt":                  "sh -c 'npx jest < INPUT'",
		"exec < in.txt; if true; then npx jest; fi":               "sh -c 'npx jest < INPUT'",
		"cat in.txt | { while read f; do echo; done; npx jest; }": "sh -c 'npx jest < INPUT'",
		"npx jest <&3":                                            "sh -c 'npx jest < INPUT'",
	} {
		if got := answerTo(t, cmd, dir); !strings.HasPrefix(got, "denied: ") || !strings.Contains(got, "-- "+line+"\n") {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, line)
		}
	}
}

// A refusal's line runs in a job, not where the typed one did. Where it repeated
// a loop's variable or a file that isn't there, the command read nothing and
// ended well.
func TestALineToRunInsteadSaysWhatTheJobLacks(t *testing.T) {
	dir := gitRepo(t, "webapp", map[string]string{
		"takt.yml": "move: bin/import\n", ".gitignore": "data/\n*.log\n", "in.csv": "", "data/in.csv": "", "a.log": "",
	})
	type want struct {
		run   string
		lacks string // what the reason names, "" for nothing
	}
	for cmd, w := range map[string]want{
		// The review's row, and its kin.
		`for f in *.csv; do echo "$f"; cat "$f" | bin/import; done`:      {"sh -c 'bin/import < INPUT'", ""},
		`for f in *.csv; do bin/import < "$f"; done`:                     {"sh -c 'bin/import < INPUT'", ""},
		`for f in *.csv; do bin/import <<< "$f"; done`:                   {"sh -c 'bin/import < INPUT'", ""},
		`ls | while read -r f; do cat "$f" | bin/import; done`:           {"sh -c 'bin/import < INPUT'", ""},
		`for f in *.csv; do cat "$f" | bin/import --name "$f"; done`:     {`sh -uc 'bin/import --name "$f" < INPUT'`, "$f"},
		`while IFS= read -r a b; do echo x | bin/import ${b%.csv}; done`: {`sh -uc 'echo x | bin/import ${b%.csv}'`, "$b"},
		`f=in.csv; cat "$f" | bin/import`:                                {"sh -c 'bin/import < INPUT'", ""},
		`f=in.csv; cat in.csv | bin/import $f`:                           {"sh -uc 'cat in.csv | bin/import $f'", "$f"},
		`export f=in.csv; cat "$f" | bin/import`:                         {`sh -uc 'cat "$f" | bin/import'`, ""},
		`f=in.csv; export f; cat "$f" | bin/import`:                      {`sh -uc 'cat "$f" | bin/import'`, ""},
		`export f=a; for f in *.csv; do cat "$f" | bin/import; done`:     {"sh -c 'bin/import < INPUT'", ""},
		`cat "$HOME/in.csv" | bin/import`:                                {"sh -c 'bin/import < INPUT'", ""},
		`cat "$PWD/in.csv" | bin/import`:                                 {`sh -c 'cat "$PWD/in.csv" | bin/import'`, ""},
		`cat in.csv | bin/import --user "$USER" $(date)`:                 {`sh -uc 'cat in.csv | bin/import --user "$USER" $(date)'`, "$USER, $(...)"},
		`cat in.csv | bin/import '$f'`:                                   {`sh -c 'cat in.csv | bin/import '\''$f'\'''`, ""},
		// Not in the job's checkout.
		`cat data/in.csv | bin/import`:       {"sh -c 'bin/import < INPUT'", ""},
		`cat *.log | bin/import`:             {"sh -c 'bin/import < INPUT'", ""},
		`bin/import < data/in.csv`:           {"sh -c 'bin/import < INPUT'", ""},
		`cat ~/in.csv | bin/import`:          {"sh -c 'bin/import < INPUT'", ""},
		`cat /var/tmp/in.csv | bin/import`:   {"sh -c 'bin/import < INPUT'", ""},
		`bin/import < ../in.csv`:             {"sh -c 'bin/import < INPUT'", ""},
		`cat "$(ls | head -1)" | bin/import`: {"sh -c 'bin/import < INPUT'", ""},
		"cat `ls` | bin/import":              {"sh -c 'bin/import < INPUT'", ""},
		// Another answer there.
		`git log --format=%H | bin/import`:             {"sh -c 'bin/import < INPUT'", ""},
		`ls -t | bin/import`:                           {"sh -c 'bin/import < INPUT'", ""},
		`curl -s http://localhost:3000/x | bin/import`: {"sh -c 'bin/import < INPUT'", ""},
		`cat in.csv | tee copy.csv | bin/import`:       {"sh -c 'bin/import < INPUT'", ""},
		`bin/import < <(git diff)`:                     {"sh -c 'bin/import < INPUT'", ""},
		`bin/import <(git diff) --x`:                   {"sh -c 'bin/import INPUT --x'", ""},
		`for f in *; do bin/import <(cat $f); done`:    {"sh -c 'bin/import INPUT'", ""},
		// The same there.
		`cat in.csv | bin/import`:                      {"sh -c 'cat in.csv | bin/import'", ""},
		`grep -v '^#' in.csv | sort -u | bin/import -`: {`sh -c 'grep -v '\''^#'\'' in.csv | sort -u | bin/import -'`, ""},
		`echo y | bin/import`:                          {"sh -c 'echo y | bin/import'", ""},
		`bin/import < in.csv`:                          {"sh -c 'bin/import < in.csv'", ""},
		`bin/import < <(sort in.csv)`:                  {"bash -c 'bin/import < <(sort in.csv)'", ""},
		`bin/import <(sort in.csv) --x`:                {"bash -c 'bin/import <(sort in.csv) --x'", ""},
	} {
		got := answerTo(t, cmd, dir)
		if !strings.HasPrefix(got, "denied: ") || !strings.Contains(got, "-- "+w.run+"\n") {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, w.run)
			continue
		}
		if _, after, _ := strings.Cut(got, "Don't run a line with "); w.lacks != "" && !strings.HasPrefix(after, w.lacks+" in it as it is") || w.lacks == "" && after != "" {
			t.Errorf("%s: names %q, want %q", cmd, after, w.lacks)
		}
		if strings.Contains(w.run, "INPUT") != strings.Contains(got, "INPUT stands for a file with that input") {
			t.Errorf("%s: INPUT isn't explained: %s", cmd, got)
		}
	}
	// So does a line without input that the hook only suggests.
	for cmd, w := range map[string]want{
		`bash -c 'for f in a b; do npx jest $f; done'`: {`takt run --name "webapp: jest $f" -- npx jest $f`, "$f"},
		`bash -c 'X=$HOME npx jest'`:                   {`takt run --name "webapp: jest" --env "X=$HOME" -- npx jest`, ""},
		`bash -c 'X="$A b" Y=c npx jest'`:              {`takt run --name "webapp: jest" --env X="$A b" --env Y=c -- npx jest`, ""},
		`ssh box 'A=1; npx jest $A'`:                   {`takt run --name "webapp: jest $A" -- npx jest $A`, "$A"},
		`bash -c 'npx jest $A'`:                        {`takt run --name "webapp: jest $A" -- npx jest $A`, ""},
	} {
		got := answerTo(t, cmd, dir)
		run := strings.ReplaceAll(w.run, `"webapp: jest $`, `"webapp: jest \$`)
		_, after, _ := strings.Cut(got, "Don't run a line with ")
		if !strings.Contains(got, "\n  "+run+"\n") && !strings.Contains(got, w.run[strings.Index(w.run, " -- "):]+"\n") || w.lacks != "" && !strings.HasPrefix(after, w.lacks+" in it as it is") || w.lacks == "" && after != "" {
			t.Errorf("%s\n got %s\nwant %s, %q", cmd, got, w.run, w.lacks)
		}
	}
}

func TestReferences(t *testing.T) {
	for src, want := range map[string][]string{
		`a $b "${c%.x}" '$d' \$e "\$f" $1 $@ ${#g[@]} $'$h' "'$i'"`: {"b", "c", "1", "@", "g", "i"},
		"$(ls $x) `y` $((1+z)) $b$b":                                {"(...)", "b"},
		`s/a$/b/ $ "$" ${`:                                          nil,
		`'unclosed $a`:                                              nil,
	} {
		if got := references(src); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
}
