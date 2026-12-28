---
layout: default
title: Your first job
nav_order: 3
description: Run a build or a test suite through Takt, see where it ran and what it used, name it in takt.yml, and connect a whole project step by step.
---

# Your first job

Run this from a Git project with a `.devcontainer/` or a `Dockerfile`. See [No image yet?](#no-image-yet) for projects without one.

```sh
takt run --name "webapp: tests" -- bin/rails test
```

Takt snapshots your checkout, uncommitted changes included, and runs the command in the project's image on whichever machine has the most room. `takt run` streams the log, then prints what the job used and exits with its code:

```text
takt: 20261201-142210-8c1f3a2e done (exit 0; used 3.1G of 8G asked, 4.7 of 6 cores, 1m36s, [ship 0.4s, checkout 0.9s, run 1m35s] on build-box)
```

## Watch the job run

Open the [job dashboard]({{ '/dashboard/' | relative_url }}) at `http://127.0.0.1:7742` on the coordinator or choose **Fleet** in the [Herdr sidebar]({{ '/herdr-panels/' | relative_url }}). Select the job to see who requested it and what it uses. If it’s queued, expand it to see why it’s waiting.

When it finishes, look in **Event log** for the result. In a terminal, `takt status` shows running and queued jobs.

## Say what it needs

Never name a machine. Say what the job needs, and Takt finds one:

```sh
takt run --name "ios: tests" --feature xcode -- xcodebuild test
takt run --name "cli: windows" --feature windows -- cargo test
takt run --name "video: render" --feature nvenc --gpu-mem 8000 -- script/render
```

Leave out `--mem` and `--cores` for a job you run often: Takt sizes it from its past runs. `--priority P0` to `P3` sets its class; `P1` is the default.

## Name it

Put the jobs a project runs again and again in a [`takt.yml`](/takt-yml/), then run them by name:

```yaml
jobs:
  test: { run: bin/rails test, mem: 6G }
  ios:  { run: xcodebuild test, runs-on: [darwin, xcode] }
```

```sh
takt run test
```

`takt init` writes a commented `takt.yml` for the project. To have a project's heavy commands go to Takt by themselves, [connect it](#connect-a-project).

## Connect a project

This is the whole way from a project Takt has never seen to one whose tests, builds and trainings run on another machine by themselves. Follow it in order, as a person or as an agent. It works without a second machine up to [the first run](#run-each-job-once).

You end up with these files to commit, on a branch of their own:

| File | Says |
| :--- | :--- |
| `.devcontainer/` | The image the project's Linux jobs run in |
| `takt.yml` | The jobs, what they need, and what must never leave this machine |
| `.claude/settings.json` | The hook that turns typed commands into jobs |
| `AGENTS.md`, `.claude/skills/takt/SKILL.md` | The job names, and how to use Takt, for people and agents |
| `.gitignore` | Which new files are never sent |

```sh
git switch -c takt
```

A working branch you already have is fine.

### Find the heavy commands

Read the CI workflow first: it names the commands that count, the versions and the services. Then the package scripts, the `Makefile`, `AGENTS.md`, the README and the Git hooks (`.husky/`, `.git/hooks/`, `lefthook.yml`). Sort what you find:

| Kind | Goes |
| :--- | :--- |
| Takes over a minute, or starts a browser, an emulator, a database, a container, a GPU or parallel workers | A job |
| Lint, format, type checks of a few seconds | Stays here |
| One unit test file, or a whole suite that takes seconds and starts nothing else | Stays here: list it under `local` |
| Deploys, releases, migrations, scripts that write to production, anything that needs real credentials | Never a job |
| A server that runs until someone stops it | Not a job of this guide: start it when it is needed, as the [skill](/agents/#send-jobs-to-takt) says |

### Choose where it runs {#no-image-yet}

**An image** is the usual choice: Linux commands then run on any of your machines. Without one, portable jobs need a Linux worker with an offline MXC sandbox (`takt capabilities` lists them), and `takt run` stops when there is none.

- Take the `.devcontainer/` the project has. A `Dockerfile` at the top is found too, but often it is the production image, without test tools: leave that alone, and write a `.devcontainer/`.
- Take the versions from CI. Put in the toolchain, system libraries, `git`, and the browsers and command-line tools the tests start.
- A database or another service the tests need goes in the devcontainer's compose file, and starts beside the job.
- Build for amd64 and arm64: a base image that has both, and no architecture in a download address (`uname -m` tells it). If that can't be done, give the job `runs-on: amd64`.
- Copy neither code nor credentials into it. The checkout is there when the job runs, and `prepare` installs the project's packages from the lockfile. It runs again in every job, so its time counts for each one: what rarely changes belongs in the image.

```json
{ "build": { "dockerfile": "Dockerfile" } }
```

```dockerfile
# .devcontainer/Dockerfile, beside the devcontainer.json above
FROM node:22-bookworm
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright
RUN npx -y playwright@1.56.1 install --with-deps chromium \
 && chmod -R a+rX /opt/ms-playwright
```

The image is built as root, and the job runs as another user with a home and a cache of its own. What the build puts in root's home, as many installers do, isn't there for the job: give such a tool a folder everybody can read, as here. Take the version of Playwright from the project's lockfile, since each one looks for its own browser.

**Native**, without an image, is for what containers can't do: a Windows or macOS program, or its graphics driver. Such a job uses the tools installed on that machine, as an account there and without the image's walls, so only trusted code belongs in it. `isolation: native` with `runs-on: windows` or `darwin` asks for it, and the machine's owner has to have the tools there. `prepare` doesn't run in Windows jobs: call a script that does it. On Windows, text files may arrive [with CRLF line endings](/windows-and-macos/#windows). The sandboxed ways are in [Run Windows and macOS jobs](/windows-and-macos/).

More on images: [Project images](/images/).

### Keep secrets and production here

Do this before the first `takt run`. What was sent once can't be called back.

A job gets every file git tracks **with the whole history** of your branch and of the default branch (`origin/main`), and every new file that `.gitignore` doesn't name, committed or not. Containers can reach the network, so a credential in one of them works there.

1. Ignore what may turn up in a checkout. Only names that are missing:

   ```sh
   # .gitignore
   .env*
   !.env.example
   *.env
   *.env.local
   .secret*
   *[Ss]ecret*.json
   *[Ss]ecret*.y*ml
   *[Ss]ecret*.toml
   *[Ss]ecret*.properties
   *[Ss]ecret*.csv
   *[Ss]ecret*.txt
   *[Cc]redential*.json
   *[Cc]redential*.y*ml
   *[Cc]redential*.toml
   *[Cc]redential*.properties
   *[Cc]redential*.csv
   *[Cc]redential*.txt
   *[Ss]ervice*[Aa]ccount*.json
   *adminsdk*.json
   *[Kk]ey.json
   *[Kk]eyfile*.json
   *-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f].json
   .aws/
   .netrc
   id_rsa
   id_ecdsa
   id_ed25519
   *.pem
   *.key
   *.p8
   *.p12
   *.pfx
   *.jks
   *.keystore
   ```

   `.gitignore` does nothing for a file git already tracks. If one of these names is a harmless file, take it out of the list again with `!`: git says nothing about a new file that it ignores. The pattern with the twelve characters is for downloaded Google keys, `<project>-<key id>.json`, and hides `<uuid>.json` as well. The list leaves out what the search below finds too, but what may belong in git: code such as `secrets.ts`, everything in a folder named `secrets`, and production settings. Add such a folder yourself if it holds values. An `.npmrc` belongs in git only without a token: `${NPM_TOKEN}` in its place is fine. Otherwise it goes under `exclude`, or in this list. A key can have any name, so no list of names is complete: keep keys outside the checkout. Takt sends nothing when it finds a private key in a new or edited file, but [it doesn't find every kind](/takt-yml/#private-keys-in-new-files).

2. Look at what would go. The first command lists files by name, the second those that your branch and the default branch have or ever had, the third files with a key inside, the fourth files that have or had one in that history. They print names only: never print the content. Read the whole first list once without the filter. The history of a big project takes a while:

   ```sh
   names='(^|/)\.env|\.env(\.local)?$|secret|credential|service.*account|adminsdk|prod|key\.json$|keyfile.*\.json$|-[0-9a-f]{12}\.json$|(^|/)(\.netrc|\.npmrc|id_(rsa|ecdsa|ed25519))$|\.(pem|key|p8|p12|pfx|jks|keystore)$'
   keys='PRIVATE KEY-----|AKIA[0-9A-Z]{16}|"private_key"|_authToken=[^$]'
   base=$(git rev-parse -q --verify origin/HEAD || git rev-parse -q --verify origin/main || git rev-parse -q --verify origin/master)
   git ls-files -z -co --exclude-standard --deduplicate | tr '\0' '\n' | grep -iE "$names"
   git log -z -m --format= --name-only HEAD $base -- | tr '\0' '\n' | sort -u | grep -iE "$names"
   git grep -z --untracked -lIE "$keys" | tr '\0' '\n'
   git log -z -m --format= --name-only -G"$keys" HEAD $base -- | tr '\0' '\n' | sort -u
   ```

   No output means that nothing was found under these names and with these keys, not that there is nothing.

3. Put every tracked file that must stay under `exclude` in `takt.yml`, in the project's top folder. Tracked production settings belong there too, unless a test reads them. With a list, jobs get one commit, without the history and without the default branch. If only one of those has such a file, an `exclude` with its name there keeps them here, and the warning that it matches no file is right then. If the job needs a file that once had a key in it, any other entry that matches one does the same. A key that is in the history has been in every clone: replace it too.

   ```yaml
   exclude:
     - config/prod.json
   ```

4. Do the same in each submodule, then check it. `takt doctor` names each file that stays, and says why nothing could be sent:

   ```text
   ✓ exclude: 1 file stays on this machine
         config/prod.json
   ```

If a test needs an excluded file to exist, make a stand-in in `prepare`, as [Files that stay on your machine](/takt-yml/#files-that-stay-on-your-machine) shows. From the first job on, branches without the list are refused until they have it. A value a job really needs, such as a token for a test service, goes under [`secrets`](/secrets/), never one for production.

### Write takt.yml

`takt init` writes an empty one. This one has a job of each kind, and yours needs only those the project has:

```yaml
image: .devcontainer
prepare: npm ci

exclude:
  - config/prod.json

local:                           # stays in the session
  - npm run test src/**
  - npm test src/**

jobs:
  unit:
    run: npm test
    move: [npm test, npm run test, npx vitest run]
  e2e:
    run: npm run test:e2e
    runs-on: browser
    timeout: 45m
    artifacts: test-results/
    move: npm run test:e2e
  train:
    run: python3 train.py --epochs 1
    runs-on: cuda
    gpu-mem: 8G
    data: data/images
    artifacts: out/
    move: [python3 train.py --epochs 1, python3 train.py]   # the second for other values
```

| Key | Write |
| :--- | :--- |
| `run` | The command as in CI. It runs in the folder you start it from, so start jobs in `takt.yml`'s folder. |
| `runs-on` | What it needs (`browser`, `cuda`, `amd64`, `windows`), never a machine. `takt capabilities` lists what your fleet has. |
| `prepare` | What installs the packages. It runs in the folder the job starts in. If jobs start in a folder below too: `( cd "$(git rev-parse --show-toplevel)" && npm ci )`. |
| `timeout` | One hour if you leave it out. The first build of the image counts, so be generous. |
| `mem`, `cores` | Nothing at first. Takt learns them from the job's runs. |
| `gpu-mem` | What the job needs on the card, for every GPU job. |
| `artifacts` | Every file somebody looks at afterwards: reports, screenshots, models. The rest is gone with the job. They come back into your checkout, so put their folders in `.gitignore`: otherwise they are committed, and travel with the next job. |
| `data` | A folder git ignores that this job reads, such as a training set. It isn't in the checkout otherwise. It has to be in `.gitignore`, and is read-only in containers. A big one can go ahead with `takt data push train`. See [Data folders](/takt-yml/#data-folders). |
| `move` | The commands people and agents type for this job, each written out. |

All keys are in [`takt.yml`](/takt-yml/).

### Move typed commands into jobs

The hook knows test runners and builds by name (`npm test`, `pytest`, `cargo build`). It never reads a script, so `npm run test:e2e`, `make test` and `bash ci.sh` run here unless they are under [`move`](/takt-yml/#a-command-that-has-a-job), and so does `firebase emulators:exec`. List every spelling that `AGENTS.md`, the README and the package scripts use. `local` keeps the light ones here, such as a single test file, and wins.

For a command whose values change, name its beginning too, as `train` does above. With `python3 train.py --epochs 1` alone, `python3 train.py --epochs 2` would run here without a word. With `python3 train.py` beside it, the hook refuses that and names `takt run train`. The beginning typed by itself starts the job as well, here with one epoch. If it means something else by itself, such as the full training, end it with the option instead: `python3 train.py --epochs`.

Agents like to add `-v`. When the job says more than `run` and `move`, such as a `timeout`, or its `run` is another command than those under `move`, `pytest -v` is refused with the lines to run instead, and otherwise it goes to another machine as typed. Listed under `move`, a spelling with `-v` starts the job, which runs without it: put `-v` into `run` if you want it.

On one line only the first heavy command is moved, so `npm test && npm run test:e2e` belongs on two.

A job's `move` counts in `takt.yml`'s own folder only, and takes no `cd`. For a command that belongs in a folder below, such as `cd api && make check`:

- If it needs nothing a job declares, put it under `move` at the top of `takt.yml`, without the `cd`: `move: make check`. That counts in every folder of the project. The command runs in the folder it is typed in, with the project's image and secrets, for one hour at most.
- If it needs a job's `timeout`, `runs-on`, `env` or `artifacts`, give it a script at the top, such as `scripts/check-api.sh` with `cd api && make check` in it. The job has `bash scripts/check-api.sh` as both `run` and `move`, and `AGENTS.md` names this command instead of the other.

If `takt hook check` says Claude Code has the hooks, they are there for all your projects, and this step is done. Otherwise give this project the hook, in `.claude/settings.json`. Add it to the file if there is one:

```json
{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "timeout": 10,
            "command": "command -v takt >/dev/null 2>&1 || exit 0; exec takt hook pre-tool"
          }
        ]
      }
    ]
  }
}
```

It does nothing on a computer without Takt, and it counts at once for sessions already open in this folder. `git check-ignore .claude/settings.json` prints nothing when git takes the file. This hook is Claude Code's. Other agents go by `AGENTS.md`, or by the hooks `takt skill install` gives [Codex and Hermes](/agents/#set-up). An agent that may not write to `.claude/` shows the person this content instead of looking for a way around it.

A [Git hook](/hook/#git-hooks) that runs the suite on each commit isn't moved: it needs `takt run` in its own line.

### Tell the agents

```sh
takt init --agents
```

It adds a pointer to Takt's skill and a section between two `takt:` marks in `AGENTS.md`. Below the marks, where the next `takt init` leaves it alone, add the jobs:

```md
Where `takt` is installed, the full suites run on another machine: `takt run unit`,
`takt run e2e`, `takt run train`. They take uncommitted changes along and bring
`test-results/` and `out/` back. Lint and single test files run here, as `local` in `takt.yml` lists them.
Wait for a job with `takt wait <id>`, and never start it twice.
```

Claude Code reads `CLAUDE.md`. It needs a line `@AGENTS.md`: if the project has no `CLAUDE.md`, create one with that line. Then it belongs in the commit too.

### Rehearse without a machine

Ask the hook what it would do. This runs nothing, and works before this computer has joined a fleet:

```sh
ask() {
  cmd=$(printf '%s' "$1" | sed 's/[\\"]/\\&/g')
  out=$(printf '{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"%s","tool_input":{"command":"%s"}}' "$(pwd -W 2>/dev/null || pwd)" "$cmd" |
    TAKT_STATE_DIR=/nonexistent takt hook pre-tool)
  case "$out" in
    '') printf '%s: stays here\n' "$1" ;;
    *'"deny"'*) printf '%s: refused\n' "$1" ;;
    *) printf '%s: ' "$1"; printf '%s\n' "$out" | sed -e 's/.*status lists it\....u003e.u00262; //' -e 's/"}}}$//' \
      -e 's/\\u0026/\&/g' -e 's/\\u003c/</g' -e 's/\\u003e/>/g' -e 's/\\\(["\\]\)/\1/g' \
      -e 's/\(--from-hook [a-z]*\):[0-9a-f]*/\1/' ;;
  esac
}
ask "npm run lint"
ask "npm run test:e2e"
ask "npm run test:e2e -- login.spec.js"
ask "python3 train.py --epochs 2"
```

```text
npm run lint: stays here
npm run test:e2e: takt run --from-hook command e2e
npm run test:e2e -- login.spec.js: refused
python3 train.py --epochs 2: refused
```

`--from-hook command` stands for the command as typed, `--from-hook job` for a job whose `run` is another one. In the real line a long number follows, which `ask` leaves out: the hook's mark for what `takt.yml` said. If `takt.yml` changes before the job's turn, as in `git checkout other && npm run test:e2e`, `takt run` starts nothing and ends with exit code 4. Type the command again then, on its own line. "Refused" means that the agent gets the line to use instead: a job's command with more words or with input from a pipe, or a job with `here: true` or `isolation: native`, which the hook [never starts by itself](/safety/#what-takt-yml-can-start).

Go through all commands from [the first step](#find-the-heavy-commands). Then run `takt doctor` in the project: it names a `move` it can't use, an unknown key, a missing image, and what `exclude` keeps here. Its section "This project" has to be free of problems.

With a clone of Takt's source and Go, `script/simfleet up` in that clone starts a [simulated fleet](https://github.com/crmne/takt/blob/main/CONTRIBUTING.md) on this computer. From the project, `/path/to/takt/script/simfleet takt laptop run -- git ls-files` then shows the files that arrive on the other machine. Its jobs run on your own computer without the image, so this proves neither the image nor a GPU, nor anything about Windows.

### Run each job once

Now with a real machine, and in this order:

```sh
takt status                    # a machine is ready, or asleep
takt run -- true               # builds the image, once per change
takt run -- git ls-files       # no file that should have stayed here
takt run unit
takt run e2e
```

Then:

- Compare the number of tests with the last CI run. Fewer means that something was skipped.
- Look for the artifacts in your checkout.
- Read the times in the result line. `prepare` there is the image and the container. The `prepare` of `takt.yml` is part of `run`, the job's own time.
- Run one job a second time: the image and the packages are cached now, and Takt knows its size.
- In an agent session in this folder, type a light and a heavy command, such as `npm run lint` and `npm test`. The first runs here. The second says `takt: ran this as Takt job <id>`.
- Commit the files from [the table at the start](#connect-a-project). `git status --short` shows what is left.

An agent whose shell gives up on a command after some minutes starts a long job with `takt run --detach unit`. That prints the job's ID at once, and `takt wait <id>`, as a background command, brings the result and the artifacts.

| It says or does | Do |
| :--- | :--- |
| `no Linux MXC sandbox advertised` | Takt found no image. Look at `image` and `.devcontainer/`. |
| `must stay on this machine by exclude`, or `this branch's takt.yml has no exclude` | Another branch or worktree has a list, or an entry, that this one lacks. [Bring it here](/takt-yml/#other-branches). |
| `a private key is in ..., and not in the last commit` | Nothing was sent. Move the key out of the checkout, or ignore its file. [Commit only one that was made for tests](/takt-yml/#private-keys-in-new-files). |
| A program isn't found | It belongs in the image. |
| A package or module isn't found | It belongs in `prepare`. A folder git ignores, such as `node_modules` or a virtual environment, is never sent: a path into one works only once `prepare` has made it. |
| A test looks for `origin/main`, a tag or an older commit | With `exclude` there is no history. Pass the value with `--env`. |
| The job waits | `takt status` says for what. |
| It passes here and fails there | Read `takt logs <id>`. Often it is a file git ignores, a time zone, or a service that only runs here. |
| A command ran here though it has a job | It was typed in another way: add that to `move`. Or behind another heavy command on the same line, or in [a folder below](#move-typed-commands-into-jobs). |
| `Executable doesn't exist`, for a browser | The image has another version than the lockfile, or has it [in root's home](#no-image-yet). |
| `can't reach the coordinator, and this job runs another command` | The job wasn't started in your checkout instead. `takt run <job>` does that, if you want it. |

### Take it back

| To | Do |
| :--- | :--- |
| Keep one command here | Put it under `local` |
| Stop moving commands | Take the hook out of `.claude/settings.json`. Jobs still run by name. |
| Leave Takt altogether | Revert the commit, but keep `exclude` until [no branch needs it](/takt-yml/#other-branches). The project's own commands were never changed. |
| Give up a job that waits or runs | `takt cancel <id>` |
| Remove a file that was sent by mistake | Replace the credential first, then [remove the copies](/secrets/#files-you-already-sent) |

Next: [Use Takt with agents](/agents/).
