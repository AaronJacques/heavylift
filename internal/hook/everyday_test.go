package hook

import (
	"strings"
	"testing"
)

// What agents type every day, and what the hook does with it. A fix for one odd
// line has changed what happens to others twice.
func TestEverydayLines(t *testing.T) {
	const moved, denied, local = "moved", "denied", "local"
	dir := gitRepo(t, "webapp", map[string]string{
		"src/a.test.js": "", "in.txt": "",
		"takt.yml": "jobs:\n  e2e: { run: sh e2e.sh, move: npm run test:e2e }\n  train: { run: python3 train.py --epochs 1, runs-on: cuda, move: python3 train.py --epochs 1 }\n",
	})
	n := 0
	for what, lines := range map[string]string{
		moved: `npm test
npm test 2>&1 | tail -20
npm test > out.log 2>&1
npm test && echo ok
npm test || echo failed
npm test; echo $?
npm run lint && npm test
npm ci && npm test
CI=1 npm test
export CI=1; npm test
npx jest src/a.test.js
npx jest --coverage | grep Statements
npx vitest run | tee vitest.log
npx playwright test --project=chromium
npx playwright test 2>&1 | tail -40
cd src && npx jest
cd src; npx jest; cd ..
(cd src && npm test)
pushd src && npm test && popd
time npm test
timeout 600 npm test
nohup npm test > out.log 2>&1 &
npm test &
npm test < /dev/null
npm test </dev/null >out.log 2>&1 &
pytest
pytest -x tests/test_a.py
python -m pytest -q 2>&1 | tail -5
python3 train.py --epochs 1
python3 train.py --epochs 1 2>&1 | tee train.log
go test ./...
go test ./... 2>&1 | grep -v '^ok'
go vet ./... && go test ./internal/...
cargo test
cargo build --release
cargo fmt --check && cargo clippy
docker compose up -d
git add -A && git commit -q -m x && npm test
grep -q '"test"' package.json && npm test
if [ -f package.json ]; then npm test; fi
if npm test; then echo ok; else echo bad; fi
for f in a b; do npx jest $f; done
for i in 1 2 3; do npm test || break; done
npm run test:e2e
npm run test:e2e 2>&1 | tail -30
export BASE_URL=http://localhost:3000; npm run test:e2e
xcodebuild -scheme App test | xcpretty
set -e; npm test
set -euo pipefail; npm run lint; npm test
mkdir -p tmp && npm test > tmp/out.txt
OUT=$(git rev-parse HEAD); npm test
source .venv/bin/activate && pytest
. ./env.sh; npm test
uv run pytest -q
poetry run pytest | tail -3
rm -rf dist && npm run build && npm test
if [[ -f a && $x == b* ]]; then npm test; fi
[[ $a < $b ]] && npm test
if grep -q foo <<< "$out"; then npm test; fi
exec 3< in.txt; npm test
{ cat < in.txt; npm test; }
npx jest -u
export UPDATE_SNAPSHOTS=1; npx jest
export NO_UPDATE_NOTIFIER=1; npx jest
export HOMEBREW_NO_AUTO_UPDATE=1; npm run test:e2e
env FOO=1 npm test
npm test 3>&1 1>&2 2>&3 | tee err.log
npm test 2> >(tee err.log >&2)`,
		local: `npm run lint
npm run build
npx tsc --noEmit
npx eslint .
python3 train.py
python3 -c 'print(1)'
go build ./...
make
make test
make lint
docker ps
git status --short
git diff | head -50
git commit -m "npm test"
git log --oneline | head -5
gh pr view 1
ls -la
cat package.json | jq .scripts
grep -rn "npm test" . | head
find . -name '*.test.js' | wc -l
for f in src/*.test.js; do echo $f; done
while ! curl -s localhost:3000; do sleep 1; done
while read l; do echo $l; done < in.txt
npx jest --listTests | wc -l
cd src && npm run test:e2e
echo done
command -v npm
OUT=$(npm test)
echo "$(npm test)"
diff <(ls src) <(ls dist)`,
		denied: `bash -c 'npm test'
npm run test:e2e -- --headed
sudo npm run test:e2e`,
		// They read what a job doesn't get.
		denied + " for its input": `cat in.txt | npx jest
npx jest < in.txt
git diff --name-only | xargs npx jest
echo y | npx jest
for f in *.csv; do cat "$f" | python3 train.py --epochs 1; done
python3 train.py --epochs 1 < in.txt`,
	} {
		for _, cmd := range strings.Split(lines, "\n") {
			n++
			got, want := answerTo(t, cmd, dir), strings.Fields(what)[0]
			switch is := map[bool]string{true: denied, false: moved}[strings.HasPrefix(got, "denied: ")]; {
			case got == "" && want != local, got != "" && is != want:
				t.Errorf("%s: want %s, got %q", cmd, want, got)
			case want == moved && (!strings.Contains(got, "takt run ") || strings.Contains(got, " | ") != strings.Contains(cmd, " | ")):
				t.Errorf("%s: became %s", cmd, got)
			case want == denied && strings.Contains(got, "no input from your line") != (what != denied) && !strings.Contains(got, "with input from a pipe"):
				t.Errorf("%s: refused with %s", cmd, got)
			}
		}
	}
	if n < 100 {
		t.Errorf("%d lines", n)
	}
}

// The same where the jobs ask for something of their own. Whatever is refused
// gives lines that the hook lets through, so that an agent never goes round.
func TestEverydayLinesOfJobsThatAskForMore(t *testing.T) {
	const moved, denied, local = "moved", "denied", "local"
	dir := gitRepo(t, "webapp", map[string]string{
		"src/a.test.js": "", "tests/test_a.py": "", "Dockerfile": "FROM alpine\n",
		"takt.yml": `
local: [npm test src/**, pytest tests/unit/**]
jobs:
  unit: { run: python3 -m unittest discover -s tests, runs-on: cuda, artifacts: out/, move: python3 -m unittest discover -s tests }
  js: { run: npm test, timeout: 45m, move: [npm test, npx vitest run, npx playwright test] }
  py: { run: pytest, mem: 8G, move: [pytest, python -m pytest] }
  go: { run: go test ./..., move: go test ./... }
  rust: { run: cargo test, move: cargo test }
`,
	})
	n := 0
	for want, lines := range map[string]string{
		moved: `python3 -m unittest discover -s tests
python3 -m unittest discover -s tests 2>&1 | tail -20
python3 -m unittest tests.test_a
python3 -m unittest tests/test_a.py -v
npm test
npm test 2>&1 | tail -20
CI=1 npm test
time npm test
timeout 600 npm test
nohup npm test > out.log 2>&1 &
npm test -- -u
cd src && npm test -- a.test.js
npx vitest
npx vitest --watch
npx vitest run
npx jest src/a.test.js
npx playwright test
npx playwright test -u
pytest
pytest 2>&1 | tail -5
python -m pytest
python3 -m pytest tests/test_a.py
go test ./...
go test ./... -v
go test ./... -run TestA
go test ./internal/a
cargo test
cargo test adds
cargo test -- --nocapture`,
		denied: `python3 -m unittest discover -s tests -v
python3 -m unittest discover -s tests -v 2>&1 | tail -20
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s tests -v; echo "exit=$?"
python3 -m unittest discover -s tests -k add
python3 -m unittest discover -s tests -f
npm test -- --reporter=dot
npm test -- --reporter dot | tail -5
npm test -- a.test.js
npm test -- -t "adds two"
npm test -- --watch
npm test -- --coverage
timeout 600 npm test -- a.test.js
time npm test -- a.test.js
nohup npm test -- --bail > out.log 2>&1 &
npm run lint && npm test -- --bail
bash -c 'npm test -- a.test.js'
cat list | npm test
env CI=1 npm test
sudo npm test
npx vitest run src/a.test.js
npx vitest run --reporter=verbose
npx vitest run -t adds
npx playwright test login.spec.js
npx playwright test --project=chromium
npx playwright test --headed
npx playwright test --ui
pytest -v
pytest -x
pytest -k add
pytest -q 2>&1 | tail -5
pytest tests/test_a.py
pytest tests/test_a.py::test_add -vv
pytest -n auto
pytest --lf
python -m pytest -x tests/test_a.py
uv run pytest
uv run pytest -k add
poetry run pytest -x`,
		local: `npm test src/a.test.js
npm test -- --help
pytest tests/unit/test_b.py -v
pytest --collect-only
pytest --version
npm run lint
git commit -m "npm test -- a"`,
	} {
		for _, cmd := range strings.Split(lines, "\n") {
			n++
			got, is := answerTo(t, cmd, dir), moved
			if reason, ok := strings.CutPrefix(got, "denied: "); ok {
				is = denied
				var give []string
				for _, l := range strings.Split(reason, "\n") {
					if l, ok := strings.CutPrefix(l, "  takt run "); ok {
						give = append(give, "takt run "+l)
					}
				}
				if len(give) != 2 {
					t.Errorf("%s: %d lines to run in %s", cmd, len(give), reason)
				}
				for _, l := range give {
					if again := answerTo(t, l, dir); again != "" {
						t.Errorf("%s: the line it gives, %s, becomes %s", cmd, l, again)
					}
				}
			} else if got == "" {
				is = local
			}
			if is != want {
				t.Errorf("%s: want %s, got %q", cmd, want, got)
			}
		}
	}
	if n < 60 {
		t.Errorf("%d lines", n)
	}
}
