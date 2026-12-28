package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadYAMLJobs(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"ci/Dockerfile": "FROM alpine\n",
		"takt.yml": `
image: ci/Dockerfile
prepare: bin/setup
secrets:
  API_TOKEN:
  MASTER: { from_file: config/master.key }
jobs:
  lint: bin/rubocop
  test:
    run: bin/rails test
    cores: 4
    mem: 6G
    timeout: 25m
    priority: P2
    env: { RAILS_ENV: test, PORT: 3000 }
    secrets: { OPENAI_API_KEY: $(echo sk-test) }
    artifacts: coverage/
  ios:
    run: xcodebuild test
    runs-on: [darwin, xcode]
    gpu-mem: 8000
    timeout: 1500
`,
	})
	cfg, root, err := FindAndLoad(filepath.Join(dir))
	if err != nil {
		t.Fatal(err)
	}
	if root != dir || cfg.Image != "" || cfg.Dockerfile != filepath.Join(dir, "ci/Dockerfile") || cfg.Prepare.Command != "bin/setup" {
		t.Fatalf("root %q image %q dockerfile %q prepare %q", root, cfg.Image, cfg.Dockerfile, cfg.Prepare.Command)
	}
	if got := cfg.JobNames(); !reflect.DeepEqual(got, []string{"ios", "lint", "test"}) {
		t.Fatalf("jobs %v", got)
	}
	test, _ := cfg.Job("test")
	want := Job{Name: "test", Run: "bin/rails test", Cores: 4, MemMB: 6144, TimeoutSec: 1500, Priority: "P2",
		Env: map[string]string{"RAILS_ENV": "test", "PORT": "3000"}, Artifacts: []string{"coverage/"},
		Secrets: map[string]SecretSource{"OPENAI_API_KEY": {Value: "$(echo sk-test)"}}}
	if !reflect.DeepEqual(test, want) {
		t.Fatalf("test job\n got %+v\nwant %+v", test, want)
	}
	if lint, _ := cfg.Job("lint"); lint.Run != "bin/rubocop" {
		t.Fatalf("lint %+v", lint)
	}
	ios, _ := cfg.Job("ios")
	if !reflect.DeepEqual(ios.RunsOn, []string{"darwin", "xcode"}) || ios.GPUMemMB != 8000 || ios.TimeoutSec != 1500 {
		t.Fatalf("ios %+v", ios)
	}
	srcs := cfg.SecretsFor("test")
	if srcs["API_TOKEN"].FromEnv != "API_TOKEN" || srcs["MASTER"].FromFile != "config/master.key" || srcs["OPENAI_API_KEY"].Value == "" {
		t.Fatalf("secrets for test %+v", srcs)
	}
	if _, ok := cfg.SecretsFor("lint")["OPENAI_API_KEY"]; ok {
		t.Fatal("a job's own secrets leaked to another job")
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("warnings %v", cfg.Warnings)
	}
}

func TestLoadYAMLImageForms(t *testing.T) {
	for _, tc := range []struct{ value, image, dockerfile string }{
		{"ruby:3.4", "ruby:3.4", ""},
		{"ghcr.io/example/ci:latest", "ghcr.io/example/ci:latest", ""},
		{".devcontainer", "", ""},
		{"Dockerfile.ci", "", "Dockerfile.ci"},
	} {
		dir := writeFiles(t, map[string]string{
			"takt.yml":                        "image: " + tc.value + "\n",
			"Dockerfile.ci":                   "FROM alpine\n",
			".devcontainer/devcontainer.json": "{}",
		})
		cfg, _, err := FindAndLoad(dir)
		if err != nil {
			t.Fatalf("%s: %v", tc.value, err)
		}
		wantDF := ""
		if tc.dockerfile != "" {
			wantDF = filepath.Join(dir, tc.dockerfile)
		}
		if cfg.Image != tc.image || cfg.Dockerfile != wantDF {
			t.Fatalf("%s: image %q dockerfile %q", tc.value, cfg.Image, cfg.Dockerfile)
		}
	}
}

// Keys Takt doesn't read are named once, never an error: a takt.yml written
// for a newer Takt still runs its jobs on an older one.
func TestLoadYAMLUnknownKeysWarn(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": `
macos: ghcr.io/cirruslabs/macos-sequoia-xcode:latest
jobs:
  test:
    run: go test ./...
    needs: [lint]
`})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || cfg.Warnings[0] != "takt.yml: ignoring macos, jobs.test.needs (not a key Takt reads)" {
		t.Fatalf("warnings %q", cfg.Warnings)
	}
	if j, ok := cfg.Job("test"); !ok || j.Run != "go test ./..." {
		t.Fatalf("job %+v", j)
	}
}

// Only a key that was meant to be exclude stops jobs.
func TestLoadYAMLKeysThatOnlyLookLikeExcludeWarn(t *testing.T) {
	for _, body := range []string{
		"exclusive: true\n", "include: a\n", "execute: a\n", "excuse: a\n",
		"jobs: {t: {run: x, exclusive: true}}\n",
		"secrets: {EXCLUDE_LIST: x}\nmacos: y\n",
		"image: x\n---\nmacos: y\n---\n",
		"x: &b {mem: 1G}\n<<: *b\n",
	} {
		dir := writeFiles(t, map[string]string{"takt.yml": body})
		if _, _, err := FindAndLoad(dir); err != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestLoadYAMLErrorsNameFileLineAndKey(t *testing.T) {
	for body, want := range map[string]string{
		"jobs:\n  test:\n    mem: 6G\n":                        "takt.yml:3: jobs.test: run is required",
		"jobs:\n  test:\n    run: x\n    mem: 6Q\n":            `takt.yml:4: jobs.test.mem: "6Q" is not a size (use 512M or 6G)`,
		"jobs:\n  test:\n    run: x\n    cores: many\n":        `takt.yml:4: jobs.test.cores: "many" is not a whole number`,
		"jobs:\n  test:\n    run: x\n    timeout: soon\n":      `takt.yml:4: jobs.test.timeout: "soon" is not a timeout`,
		"jobs:\n  test:\n    run: x\n    runs-on: on:gpubox\n": "takt.yml:4: jobs.test.runs-on: on:gpubox names a machine",
		"jobs:\n  test:\n    run: x\n    priority: urgent\n":   `takt.yml:4: jobs.test.priority: unknown priority "urgent"`,
		"jobs:\n  'run tests':\n    run: x\n":                  `takt.yml:2: jobs: "run tests" is not a job name`,
		"jobs: [test]\n":                                       "takt.yml:1: jobs: expected job names",
		"image: ci/Dockerfile\n":                               "takt.yml:1: image: ci/Dockerfile does not exist",
		"secrets:\n  A: { from_env: X, from_file: y }\n":       "takt.yml:2: secrets.A: set from_env or from_file, not both",
		"secrets:\n  A: ''\n":                                  "takt.yml:2: secrets.A: is empty",
		"jobs:\n  test:\n    run: x\n   mem: 1G\n":             "takt.yml: line ",
		"- just\n- a list\n":                                   "takt.yml:1: expected keys (image, prepare, secrets, windows, with, data, exclude, local, move, hook, jobs) at the top",
		"jobs:\n  test:\n    run: x\n    env: [A=1]\n":         "takt.yml:4: jobs.test.env: expected NAME: value pairs",
		"jobs:\n  test:\n    run: x\n    here: sometimes\n":    "takt.yml:4: jobs.test.here: expected true or false",
		"exclude:\n":                                             "takt.yml:1: exclude: names no file",
		"exclude: []\n":                                          "takt.yml:1: exclude: names no file",
		"exclude: ['']\n":                                        "takt.yml:1: exclude: has an empty entry",
		"exclude: ['! ']\n":                                      "takt.yml:1: exclude: has an empty entry",
		"exclude: {a: b}\n":                                      "takt.yml:1: exclude: expected a value or a list",
		"exclude: ../webapp/prod.json\n":                         "takt.yml:1: exclude: ../webapp/prod.json: give a path from the repository's top",
		"exclude: ./prod.json\n":                                 "takt.yml:1: exclude: ./prod.json: give a path",
		"exclude: ~/prod.json\n":                                 "takt.yml:1: exclude: ~/prod.json: give a path",
		"exclude: config\\prod.json\n":                           "write folders with /",
		"exclude: a\nimage: x\nexclude: b\n":                     "takt.yml:3: exclude: is given twice",
		"exclude_files: a\n":                                     "takt.yml:1: exclude_files: is not a key",
		"exclude-files: a\n":                                     "takt.yml:1: exclude-files: is not a key",
		"'exclude ': a\n":                                        "takt.yml:1: exclude : is not a key",
		"Exclude: a\n":                                           "takt.yml:1: Exclude: is not a key",
		"ex_clude: a\n":                                          "takt.yml:1: ex_clude: is not a key",
		"execlude: a\n":                                          "takt.yml:1: execlude: is not a key",
		"exlcude: a\n":                                           "takt.yml:1: exlcude: is not a key",
		"exclusions: a\n":                                        "takt.yml:1: exclusions: is not a key",
		"image: x\n---\nexclude: a\n":                            "takt.yml:3: exclude: Takt reads the first document only",
		"image: x\n---\nexclude: [a\n":                           "takt.yml: exclude: Takt reads the first document only",
		"x: &b {exclude: a}\n<<: *b\n":                           "takt.yml:1: exclude: Takt doesn't read what << merges in",
		"x: &b {exclude: a}\n<<: [*b]\n":                         "takt.yml:1: exclude: Takt doesn't read what << merges in",
		"x: &b {exclude: a}\njobs: {t: {run: x, <<: *b}}\n":      "takt.yml:1: exclude: Takt doesn't read what << merges in",
		"excludes: prod.json\n":                                  "takt.yml:1: excludes: is not a key Takt reads, so the files it names would be sent",
		"exlude: prod.json\n":                                    "takt.yml:1: exlude: is not a key",
		"jobs:\n  test:\n    run: x\n    exclude: prod.json\n":   "takt.yml:4: jobs.test.exclude: is not a key",
		"secrets:\n  A: { from_vault: x }\n":                     `takt.yml:2: secrets.A: unknown key "from_vault"`,
		"jobs:\n  test:\n    run: x\n    runs-on: { os: mac }\n": "takt.yml:4: jobs.test.runs-on: expected a value or a list",
	} {
		dir := writeFiles(t, map[string]string{"takt.yml": body})
		_, _, err := FindAndLoad(dir)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q:\n got %v\nwant %q", body, err, want)
		}
	}
}

func TestEmptyTaktYMLIsNoConfig(t *testing.T) {
	for _, body := range []string{"", "# nothing yet\n", stub} {
		dir := writeFiles(t, map[string]string{"takt.yml": body})
		cfg, _, err := FindAndLoad(dir)
		if err != nil || cfg == nil || len(cfg.Jobs) != 0 || len(cfg.Warnings) != 0 {
			t.Fatalf("%q: cfg %+v err %v", body, cfg, err)
		}
	}
}

func TestResolveSecretsExpandsLikeDotenv(t *testing.T) {
	dir := writeFiles(t, map[string]string{"key.txt": "from-a-file\n"})
	t.Setenv("TAKT_TEST_TOKEN", "tok-1")
	got, err := ResolveSecrets(dir, map[string]SecretSource{
		"PLAIN":   {Value: "literal"},
		"VAR":     {Value: "$TAKT_TEST_TOKEN"},
		"BRACED":  {Value: "pre-${TAKT_TEST_TOKEN}-post"},
		"COMMAND": {Value: `$(cat key.txt | tr a-z A-Z)`},
		"QUOTED":  {Value: `$(printf '%s' "a b")`},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"PLAIN": "literal", "VAR": "tok-1", "BRACED": "pre-tok-1-post", "COMMAND": "FROM-A-FILE", "QUOTED": "a b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}

	_, err = ResolveSecrets(dir, map[string]SecretSource{"GONE": {Value: "$TAKT_TEST_UNSET_VAR"}})
	if err == nil || !strings.Contains(err.Error(), `secret "GONE" is empty`) {
		t.Fatalf("unset var: %v", err)
	}
	_, err = ResolveSecrets(dir, map[string]SecretSource{"FAILS": {Value: "$(echo nope >&2; exit 3)"}})
	if err == nil || !strings.Contains(err.Error(), `secret "FAILS": expanding its value failed`) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("failing command: %v", err)
	}
}

func TestApplyNamedJobFlagsWin(t *testing.T) {
	nj := Job{Name: "test", Run: "bin/rails test", RunsOn: []string{"gpu"}, Cores: 4, MemMB: 6144, TimeoutSec: 1500,
		Env: map[string]string{"B": "2", "A": "1"}, Artifacts: []string{"coverage/"}}

	var plain model.Job
	nj.Apply(&plain)
	if plain.Command != "bin/rails test" || plain.Kind != "test" || plain.NamedJob != "test" || plain.Needs.Cores != 4 ||
		plain.Needs.MemMB != 6144 || plain.TimeoutSec != 1500 || !reflect.DeepEqual(plain.Env, []string{"A=1", "B=2"}) ||
		!reflect.DeepEqual(plain.Needs.Features, []string{"gpu"}) {
		t.Fatalf("applied %+v", plain)
	}

	flags := model.Job{Kind: "my name", Env: []string{"A=9"}, TimeoutSec: 60, Needs: model.Needs{Cores: 8, Features: []string{"arm64", "gpu"}}}
	nj.Apply(&flags)
	if flags.Kind != "my name" || flags.Needs.Cores != 8 || flags.Needs.MemMB != 6144 || flags.TimeoutSec != 60 ||
		!reflect.DeepEqual(flags.Env, []string{"A=1", "B=2", "A=9"}) || !reflect.DeepEqual(flags.Needs.Features, []string{"gpu", "arm64"}) {
		t.Fatalf("flags should win: %+v", flags)
	}
}

func TestLoadYAMLWithIsFromTheFilesFolder(t *testing.T) {
	abs := "/abs/tools"
	if runtime.GOOS == "windows" {
		abs = `C:\abs\tools`
	}
	dir := writeFiles(t, map[string]string{"takt.yml": "with: ../lib\njobs:\n  test:\n    run: cargo test\n    with: [../ui, " + abs + "]\n"})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(dir)
	if !reflect.DeepEqual(cfg.With, []string{filepath.Join(parent, "lib")}) {
		t.Fatalf("with %v", cfg.With)
	}
	if !reflect.DeepEqual(cfg.Jobs["test"].With, []string{filepath.Join(parent, "ui"), abs}) {
		t.Fatalf("job with %v", cfg.Jobs["test"].With)
	}
	j := model.Job{WithDirs: []string{"../x"}}
	cfg.Jobs["test"].Apply(&j)
	if !reflect.DeepEqual(j.WithDirs, []string{filepath.Join(parent, "ui"), abs, "../x"}) {
		t.Fatalf("applied %v", j.WithDirs)
	}
	if _, err := LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": "with: ~/lib\n"}), "takt.yml")); err == nil || !strings.Contains(err.Error(), "relative to takt.yml") {
		t.Fatalf("~ path: %v", err)
	}
}

// windows: says what a project's Windows jobs need: a PowerShell setup
// script, kept as written (one step a line), and variables for its jobs.
func TestLoadYAMLWindows(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": `
windows:
  setup: |
    winget install --id RubyInstallerTeam.RubyWithDevKit.3.4 -e --silent
    gem install bundler
  env:
    VCPKG_INSTALLATION_ROOT: C:\vcpkg
  cache: C:\x
`})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := WindowsConfig{
		Setup: "winget install --id RubyInstallerTeam.RubyWithDevKit.3.4 -e --silent\ngem install bundler",
		Env:   map[string]string{"VCPKG_INSTALLATION_ROOT": `C:\vcpkg`},
	}
	if !reflect.DeepEqual(cfg.Windows, want) || !cfg.Windows.Declared() {
		t.Fatalf("windows\n got %+v\nwant %+v", cfg.Windows, want)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "windows.cache") {
		t.Fatalf("warnings %v", cfg.Warnings)
	}

	for body, wantErr := range map[string]string{
		"windows: winget install x\n":         "takt.yml:1: windows: expected setup and env",
		"windows:\n  setup: [a, b]\n":         "takt.yml:2: windows.setup: expected a PowerShell script",
		"windows:\n  env:\n    PATH: C:\\x\n": "windows.env: PATH can't be set here",
		"windows:\n  env:\n    'MY VAR': x\n": `windows.env: "MY VAR" is not a variable name`,
		"windows:\n  env: [A]\n":              "windows.env: expected NAME: value pairs",
	} {
		dir := writeFiles(t, map[string]string{"takt.yml": body})
		if _, _, err := FindAndLoad(dir); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%q:\n got %v\nwant %q", body, err, wantErr)
		}
	}
}

// local: lists commands the agents' hook lets run in the session, one or
// a list, kept as written.
func TestLoadYAMLLocal(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": "local:\n  - go test\n  - bin/rails test test/models/**\n"})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Local, []string{"go test", "bin/rails test test/models/**"}) || len(cfg.Warnings) != 0 {
		t.Fatalf("local %q, warnings %v", cfg.Local, cfg.Warnings)
	}
	cfg, err = LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": "local: cargo check\n"}), "takt.yml"))
	if err != nil || !reflect.DeepEqual(cfg.Local, []string{"cargo check"}) {
		t.Fatalf("one: %q %v", cfg.Local, err)
	}
	if _, err := LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": "local: { a: b }\n"}), "takt.yml")); err == nil {
		t.Fatal("local as a map should fail")
	}
}

// hook: deny makes the agents' hook refuse heavy work again instead of
// moving it into a Takt job.
func TestLoadYAMLHook(t *testing.T) {
	for body, want := range map[string]string{"hook: deny\n": "deny", "hook: rewrite\n": "rewrite", "local: go vet\n": ""} {
		cfg, err := LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": body}), "takt.yml"))
		if err != nil || cfg.Hook != want || len(cfg.Warnings) != 0 {
			t.Errorf("%q: hook %q, warnings %v, err %v", body, cfg.Hook, cfg.Warnings, err)
		}
	}
	if _, err := LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": "hook: block\n"}), "takt.yml")); err == nil {
		t.Error("hook: block should fail")
	}
}

func TestNamedJobIsolation(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": "jobs:\n  check:\n    run: echo ok\n    isolation: sandbox\n"})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	named := cfg.Jobs["check"]
	for given, want := range map[string]string{"": "sandbox", "auto": "auto", "isolated": "isolated"} {
		j := model.Job{Isolation: given}
		named.Apply(&j)
		if j.Isolation != want {
			t.Errorf("given %q: got %q", given, j.Isolation)
		}
	}
}

// A job's move names the commands the agents' hook runs as that job.
func TestLoadYAMLJobMove(t *testing.T) {
	load := func(body string) *Config {
		t.Helper()
		cfg, err := LoadYAML(filepath.Join(writeFiles(t, map[string]string{"takt.yml": body}), "takt.yml"))
		if err != nil {
			t.Fatalf("%s\n%v", body, err)
		}
		return cfg
	}
	cfg := load("jobs:\n  unit: { run: npm test, move: [npm test, ./bin/unit] }\n  e2e: { run: sh e2e.sh, move: npm run e2e }\n  lint: ruff check\n")
	if got := cfg.Jobs["unit"].Move; !reflect.DeepEqual(got, []string{"npm test", "./bin/unit"}) {
		t.Errorf("a list: %q", got)
	}
	if got := cfg.Jobs["e2e"].Move; !reflect.DeepEqual(got, []string{"npm run e2e"}) || cfg.Jobs["lint"].Move != nil || len(cfg.Warnings) != 0 {
		t.Errorf("one: %q, warnings %q", got, cfg.Warnings)
	}
	// ./ls is another program than ls, and ./bin/ls the same as bin/ls.
	cfg = load("jobs:\n  unit: { run: npm test, move: [ls -la, ./ls -la, bin/ls, ./bin/ls, .//ls, /ls] }\n")
	if got := cfg.Jobs["unit"].Move; !reflect.DeepEqual(got, []string{"ls -la", "./ls -la", "bin/ls", ".//ls", "/ls"}) || len(cfg.Warnings) != 0 {
		t.Errorf("with ./: %q, warnings %q", got, cfg.Warnings)
	}
	// What can't be a job's command is left out and named, with its line. It
	// is no error: that would stop every takt run in the project, the line
	// the hook puts in place of an agent's command included.
	for move, want := range map[string]string{
		`"npm run e2e*"`:               "has a wildcard",
		`npm run e2e ?`:                "has a wildcard",
		`""`:                           "has an empty entry",
		`true`:                         "expected the command to move",
		`{ run: npm run e2e }`:         "expected a value or a list",
		`[[npm run e2e]]`:              "expected a list of values",
		`cd web && npm run e2e`:        "typed. What is typed in a folder below goes under move at the top of takt.yml",
		`npm run e2e | tail`:           "is more than one plain command",
		`CI=1 npm run e2e`:             "is more than one plain command",
		`takt run e2e`:                 "the hook never moves a takt command",
		`git push`:                     "the hook never moves a git command",
		`./git push`:                   "the hook never moves a ./git command",
		`npm  test`:                    "is job unit's already",
		`[npm run e2e, npm run "x*y"]`: "has a wildcard",
	} {
		cfg := load("jobs:\n  unit: { run: npm test, move: npm test }\n  e2e:\n    run: sh e2e.sh\n    move: " + move + "\n")
		if len(cfg.Warnings) != 1 || !strings.HasPrefix(cfg.Warnings[0], "takt.yml:5: jobs.e2e.move: ") ||
			!strings.Contains(cfg.Warnings[0], want) || !strings.HasSuffix(cfg.Warnings[0], "; ignoring it") {
			t.Errorf("move: %s\n%q", move, cfg.Warnings)
		}
		if got := cfg.Jobs["e2e"]; got.Run != "sh e2e.sh" || len(got.Move) != strings.Count(move, ",") || len(cfg.Jobs["unit"].Move) != 1 {
			t.Errorf("move: %s\n%+v", move, got)
		}
	}
	// So with move at the top, and a key that is no key.
	cfg = load("move: { e2e: npm run e2e }\njobs:\n  e2e: { run: sh e2e.sh, moves: npm run e2e }\n")
	if want := []string{"takt.yml:1: move: expected a value or a list; ignoring it", "takt.yml: ignoring jobs.e2e.moves (not a key Takt reads)"}; !reflect.DeepEqual(cfg.Warnings, want) || cfg.Move != nil {
		t.Errorf("at the top: %q %q", cfg.Move, cfg.Warnings)
	}
}
