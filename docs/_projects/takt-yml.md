---
layout: default
title: takt.yml
nav_order: 2
redirect_from:
  - /takt-toml/
description: Name a project's jobs, their needs and their secrets in takt.yml, then run them with takt run <job>.
---

# `takt.yml`

Takt needs no config: `takt run -- <command>` runs anything in the project's `.devcontainer/` or `Dockerfile`, sized from history, wherever there is room. `takt.yml` is optional. It names the jobs a project runs again and again, so agents type `takt run test`. `takt init` writes a commented one.

```yaml
image: .devcontainer             # optional; detected otherwise
prepare: bin/setup --skip-server

secrets:
  RAILS_MASTER_KEY: { from_file: config/master.key }
  OPENAI_API_KEY: $(pass show openai/api-key)
  GITHUB_TOKEN:                  # bare: the submitter's GITHUB_TOKEN

jobs:
  lint: bin/rubocop
  test:
    run: bin/rails test
    mem: 6G
  system:
    run: bin/rails test:system
    cores: 4
    timeout: 30m
    artifacts: tmp/screenshots/
  ios:
    run: xcodebuild test -scheme App -destination 'platform=iOS Simulator,name=iPhone 16'
    runs-on: [darwin, xcode]
  render:
    run: script/render
    runs-on: nvenc
    gpu-mem: 8G
```

```sh
takt run test                  # a named job
takt run --mem 10G system      # flags win over takt.yml
takt run --detach lint         # returns the job id at once
takt run -- bin/rails test     # any command, as always
```

Over MCP, `run` takes `job` instead of `command`: `{"job": "test", "work_dir": "/path/to/repo"}`.

## Top-level keys

| Key | Description |
| :--- | :--- |
| `image` | The image Linux jobs run in: an image name, a Dockerfile path, or `.devcontainer`. Leave it out to detect `.devcontainer/`, then a root `Dockerfile`. A devcontainer's compose services start beside the job as sidecars. A job's output says in one line when a built image is ready (`takt: image ready (all 9 steps cached, 0.4s)`); a failed build prints its whole log. |
| `prepare` | A command run before each job, in the same environment and folder as the job. A failure fails the job. |
| `secrets` | Secrets every job gets. See [Secrets](#secrets). |
| `windows` | What the project's Windows jobs need. See [Windows jobs](#windows-jobs). |
| `with` | Other local git repositories every job builds against, one or a list, relative to `takt.yml`'s folder or absolute. See [Build against another local repository](#build-against-another-local-repository). |
| `exclude` | Versioned files that never leave the submitting machine, one or a list, as in `.gitignore`. See [Files that stay on your machine](#files-that-stay-on-your-machine). |
| `data` | Folders git ignores that every job needs, one or a list, relative to `takt.yml`'s folder. Better under the jobs that read them. See [Data folders](#data-folders). |
| `move` | Project commands the hook should move into a Takt job as they are, without a job's needs. Uses the same patterns as `local`. For a command that has a job, use that [job's own `move`](#a-command-that-has-a-job). |
| `local` | Commands the agents' hook lets run in the agent's session, one or a list. See [Commands that stay local](#commands-that-stay-local). |
| `hook` | What the agents' hook does with heavy work started in an agent's session: `rewrite` (the default) runs it as a Takt job in place, `deny` refuses it with the `takt run` line to use. `TAKT_HOOK=deny` in the environment does the same for every project. See [the hook](/hook/). |
| `jobs` | Named jobs: a command (`lint: bin/rubocop`) or the keys below. |

## Job keys

| Key | Description |
| :--- | :--- |
| `run` | The command, run with `sh -c` in the folder `takt run` starts from. Required. |
| `runs-on` | What the job needs, one or a list: `darwin`, `xcode`, `ios-simulator`, `windows`, `arm64`, `amd64`, or a GPU capability (`cuda`, `nvenc`, `vaapi`, `vulkan`, `opengl`, `rocm`, `metal`). Never a machine. |
| `cores`, `mem` | Cores and memory (`512M`, `6G`). Leave them out to size from history. `cores` says how many workers the job's tools start, and fences nothing. |
| `gpu-mem` | GPU memory (`8G`). |
| `timeout` | Seconds or a duration (`25m`). Default one hour. |
| `priority` | `P0` (landing) to `P3` (idle). Default `P1`. |
| `isolation` | `auto` (default), `isolated` (project image or OS guest), `native` (trusted host) or `sandbox` (MXC). Explicit modes require a shipped Git checkout. See [execution choices](/safety/#execution-choices). |
| `here` | `true` runs it on the submitting machine, in the checkout as it is. Only for jobs that need that machine's running services or attached devices. |
| `env` | Plain environment variables. Not for secrets. |
| `secrets` | This job's own secrets, on top of the top-level ones. |
| `artifacts` | Paths, globs or folders copied back to the working directory after the job, passed or failed. See [Artifacts](#artifacts). |
| `with` | This job's own local repositories to build against, on top of the top-level ones. |
| `data` | This job's own data folders, on top of the top-level ones. See [Data folders](#data-folders). |
| `move` | The commands the agents' hook runs as this job when an agent types one, one or a list. See [A command that has a job](#a-command-that-has-a-job). |

Flags on the command line win over a job's keys. `--feature`, `--env`, `--artifact` and `--with` add to them. Every job gets `TAKT_JOB_ID`, `TAKT_CORES` and `TAKT_MEM_MB` in its environment, so parallel suites can size themselves, and the well-known worker counts (`PARALLEL_WORKERS`, `OMP_NUM_THREADS`, `CARGO_BUILD_JOBS`, `GOMAXPROCS`, `MAKEFLAGS=-jN`, `CMAKE_BUILD_PARALLEL_LEVEL`, `PYTEST_XDIST_AUTO_NUM_WORKERS`) set to its cores unless `env:` or `--env` sets them (see [CPU](/scheduling/#cpu)). On Linux and macOS, a job that runs in no container, VM or sandbox also gets `TAKT_RUN`, by which Takt finds what it left running when it is stopped (see [Safety](/safety/)); leave it as it is.

## Artifacts

`artifacts` and `--artifact` take paths, globs and folders, relative to the folder the job was submitted from. A folder brings back every file in it, however deep. `**` goes no deeper than `*`, so name the folder instead. An empty folder doesn't come back. When an artifact brings no file back, the job's log names it, and for a job that passed `takt run` and `takt wait` do too.

A link comes back as the file it leads to, when that file is in the checkout. A link that leads out of the checkout brings nothing back, and neither does one with an absolute path, wherever it leads. A link counts only when an artifact matches it itself: `out/*` brings back the file `out/latest` leads to, but `out` leaves the link out, and the log does not say so. For a link to a folder, name what is in it (`out/latest/*`).

Git's own files never come back, whether an artifact names them or a `*` takes them in: neither `.git` nor that of a submodule or of another repository in the checkout. They would replace those of your repository. Nor is a file written where a link in your checkout leads to them (`cfg -> .git/config`). The job's log, or `takt run` and `takt wait`, say what was left out.

Every file an artifact matches is written over yours, also one of the repository that the job never changed: `*` puts back the state from when you submitted the job, over what you edited since. So name results only (`out/`, `report.html`).

A native Windows job usually has a link as a file, and one in a Windows VM always does: its target's name is all that is in it. Where your checkout has that link, the file is left out, and the job's log, or `takt run` and `takt wait`, say so.

Bring back results, not data sets: the coordinator holds all of a job's artifacts in memory, twice for a job from a subfolder, until they are written.

## Build against another local repository

An app often builds against a library you are changing in a checkout beside it, not pushed yet. `--with <folder>` (repeatable), or `with:` in `takt.yml`, ships that repository with the job the way Takt ships the job's own: its `HEAD` plus uncommitted edits and untracked files that aren't gitignored.

Each repository is checked out where it sits relative to the job's own on your machine. With the app at `src/app` and the library at `src/fastlib`, the job's root holds `app/` and `fastlib/` side by side, so the app's `../fastlib` resolves in a container, a macOS VM or a Windows VM alike.

```sh
cd ~/src/app
takt run --with ../fastlib -- cargo test
```

Takt includes checked-out submodules, even nested ones, with their uncommitted edits and untracked files that Git does not ignore. This includes private code. Workers receive snapshots without needing access to the private origin. Uninitialized submodules stay empty. Run `git submodule update --init --recursive` locally first if your job needs them.

```yaml
with: ../fastlib          # every job; relative to this file's folder
jobs:
  test:
    run: cargo test
    with: [../fastlib-ui] # this job too
```

Each job also gets `TAKT_WITH_<NAME>`, the absolute path of each repository in the job: `../fastlib` sets `TAKT_WITH_FASTLIB`, `../fast-lib` sets `TAKT_WITH_FAST_LIB`.

Point the dependency at the folder by a relative path:

- Cargo: a `[patch]` in an untracked `.cargo/config.toml` in the app (untracked files ship, gitignored ones don't), for example `[patch."https://github.com/example/fastlib"]` with `fastlib = { path = "../fastlib" }`. The patch changes `Cargo.lock`, so leave out `--locked` for these runs.
- npm and pnpm: `"fastlib": "file:../fastlib"`, or a pnpm override to `link:../fastlib`.
- Go: an untracked `go.work` with `use ( . ../fastlib )`, or a `replace` in `go.mod`.

Takt refuses a folder that isn't in a git repository, repositories that share no folder below the filesystem's root, one repository inside another, and two with the same folder name. An identical job attaches to a running one only when every `--with` snapshot matches too. The image is built from the job's own repository only, so a library change never rebuilds it. A `--here` job ships nothing and still gets `TAKT_WITH_<NAME>`.

## Files that stay on your machine

A job gets every file git tracks, and the repository's history with it. When production credentials are in there, list them under `exclude`, and no other machine gets them, the coordinator included:

```yaml
exclude:
  - prod.json            # in any folder
  - config/prod/         # a whole folder
  - "*.p12"              # quote a pattern that starts with * or !
```

Patterns read as in `.gitignore`, from the repository's top. An entry that is a file's name also matches that file as it is, `app/[env]/keys.json` for example. Upper and lower case are the same on every system, umlauts included. Write `?` for a backslash, or for a `!` at the start of a name. What counts is the path, so new, edited and uncommitted files stay behind too. `takt doctor` in the project lists what stays, before anything is sent, and `takt run` says how many files do.

With a list, a job gets the working tree as a single commit, because old commits could still hold the files. `git status`, `git ls-files` and `git describe --always` work in the job. There is no `origin/main`, no tag and no earlier commit: pass a version, or the list of changed files, with `--env`.

| Case | What Takt does |
| :--- | :--- |
| A list of this checkout it can't read or apply | Sends nothing, and the job doesn't start. That includes `../` paths, `exclude` under a job, in `takt.toml`, `takt.yaml` or `.takt.yml`, after a `---`, merged in with `<<` or in a `takt.yml` below the top, and a misspelled `excludes`. |
| A list that can't be what was meant | Sends nothing: an entry without a match that has a space or comma in it (`prod.json, config/prod/`), or a list that matches no file at all. It only warns when each of its patterns has a wildcard, or names a file of another branch, an earlier commit or a `.gitignore`, and in a shallow clone. |
| One pattern of several that matches no file | Warns, in `takt run`, the MCP result, the job's log and `takt doctor`. The job runs, as a file can be missing on some branches. |
| A list in another branch or worktree of the clone names a file that would be sent | Sends nothing, and names the pattern and where it is. See [Other branches](#other-branches). |
| A copy of an excluded file under another name | Sends nothing and names both files. Takt compares with what the files on the list hold now, and with what they held in any commit of this clone: on a branch, a tag or a stash, and amended or undone ones for as long as Git remembers them. See [Copies](#copies). |
| Submodules | The list of the repository around them holds (`vendor/lib/keys/`), and so does their own, in a linked worktree of the submodule too. If the repository around it can't be found, nothing is sent. |
| `artifacts` | A file the list names is never written back over yours. The job's log or `takt run` says which were left out. |
| `with` repositories | Each one's own `takt.yml` holds. |
| `--here`, or no coordinator to reach | The job runs in your checkout, where the files are. |

When a build needs an excluded file to exist, make a stand-in in `prepare`. Keep the test, or a `--here` run would overwrite the real file:

```yaml
exclude: prod.json
prepare: '[ -e prod.json ] || echo "{}" > prod.json'
```

`prepare` doesn't run in Windows jobs, so put that line in their own script. An artifact folder may have the stand-in in it: Takt leaves it out as it writes the others back. A job that needs the real content gets it as a [secret](#secrets) with `from_file`.

### Copies

Takt knows a copy by its content, also when Git ignores the file on the list. An ignored one is compared with the files as they are on your disk. So a copy that a sparse checkout leaves out, or that changes at that moment, isn't found, nor is one of a file in a folder that you may not open. Takt doesn't recognize an edited copy either, or a build output with the content in it, so list those too; `"*.bak"` and `"*.orig"` are worth an entry. An empty file, `{}`, `[]` and `null` count as no content.

It compares within one repository only. A copy of the project's `prod.json` in a submodule or in a `with` repository is sent, and so is the other way round, so list it in the repository that has it.

It can't tell a harmless copy from a secret either. If `README.md.orig` was committed once and `README.md` still has that content, `"*.orig"` stops every job. The message names both files. Do one of these with the file that would be sent:

- Take that content out of it, or move it out of the checkout.
- Give it a name that the list keeps here.
- When the file on the list held that content earlier and holds another one now, or is gone, and the content is no secret: change something in it. An empty line is enough, as Takt compares whole files.

The message speaks of the last one only when it holds for every file it names. A copy of what an excluded file holds now, here or at the end of another branch whose list this one lacks, may be a real secret, and with an empty line in it Takt would send it.

For a file that must stay as it is, such as a picture, moving and renaming are left. There is one more way, and no message speaks of it, as only the project's owner can decide on it: an entry with `!` at the end of the list, with the path from the top.

```yaml
exclude:
  - "*.orig"
  - "!/README.md.orig"   # the owner lets this file go
```

**With it the owner lets the file itself go, with whatever it holds.** Takt sends it from wherever there is one, today or later: from another branch, after a merge, or from a submodule. Below an excluded folder the file still stays here with what it holds now, and only what it held before may go under another name. `takt doctor` names every file that an entry with `!` lets go, a `.env.example` after `".env*"` too. `takt run` names 20 of them, first those that an entry has by their own path.

| The clone | What Takt can compare with |
| :--- | :--- |
| Shallow (`git clone --depth`) | The commits it has. `takt run` and `takt doctor` warn that a file renamed in one it lacks may be sent. `git fetch --unshallow` gets the others. |
| Made with `--filter=blob:none` | Every commit. The old files aren't needed, and none is fetched. |
| Made with `--filter=tree:0` | Nothing, as it lacks the folders of earlier commits. Takt sends nothing, and names the command that gets them. |

### Other branches

Before it sends anything, Takt reads `takt.yml` in every branch of the clone, every branch of its remotes as last fetched, and every worktree, uncommitted changes included. If one of their lists names a file that would go along from here, by the files of this branch or by the history a job without a list gets, nothing is sent. A branch from before the list, or with a shorter one, is stopped this way before the coordinator ever saw a list. The same holds for `with` repositories and submodules.

A file that was moved counts under its old name too: with `config/prod/` on the list of `main`, an older branch that still has the same content as `prod.json` at the top is stopped. That works while the content is the same as in the last commit of a branch or worktree with a list. Once the file was edited there, only its name counts, so after moving an excluded file keep its old path on the list as well. A file that Git ignores is compared under this branch's own list only. A submodule that was moved isn't recognized at all: with `third/lib/keys/` on the list, a branch that still has the submodule in `vendor/lib` sends its keys, so list `vendor/lib/keys/` too.

Bring the entry into the branch, by hand or by merging the branch that has it. When a job really is meant to get a file from now on, the project's owner says so in the list, where everyone sees it in the diff:

```yaml
exclude:
  - "!config/prod/"      # first: other branches still list it
  - prod.json
```

An entry with `!` counts against another list only when it repeats that list's entry word for word. `takt doctor` names every file that is sent this way, `takt run` and the job's log the first 20. So an exception for one file, `"!test/dev.pem"` after `"*.pem"`, needs `"!*.pem"` as the first entry too, as long as another branch has `"*.pem"` without the exception.

There is no option or variable for it. To end `exclude` altogether, remove it from every branch and worktree, run `git fetch --prune`, and delete the file that the coordinator's refusal names. When a branch that nobody can change still has the list, keep `exclude` with only its entries, each with `!`: jobs then get every file, still without the history. Once that branch is gone, `takt run` and `takt doctor` say that `exclude` can go too. Whoever still has the branch in their clone runs `git fetch --prune` first.

A `takt.yml` elsewhere that can't be read, or in a clone with a list a worktree whose folder isn't there, stops no job. `takt run` and `takt doctor` warn of it, and the lists that can be read hold. What only the unread one names is sent, so put it right soon: correct the file, commit the file itself where `takt.yml` is a link to one outside the repository, reconnect to the server of a clone made with `--filter`, or run `git worktree prune`. A worktree on a drive that comes and goes isn't mentioned once it is locked (`git worktree lock`).

### Start using it

`exclude` protects from the first job sent with it. Bring it in this order:

1. Update Takt on the coordinator, the workers and every machine that submits jobs, then restart running agents. An older Takt ignores the key with a warning and sends everything.
2. Add `exclude`, check it with `takt doctor`, then run `takt run -- true` once.
3. From then on the coordinator refuses a snapshot of that clone without a list, from a branch that lacks `exclude` or an older Takt.

Another clone, a colleague's for example, knows the list once it has fetched a branch with it. A clone that never fetched one sends everything.

If the project was sent before, see [Files you already sent](/secrets/#files-you-already-sent).

## Private keys in new files

A key can have any name, so no list of names keeps every one here. Before it sends anything, Takt therefore looks for a private key in each file that the last commit doesn't have as it is now: new and edited ones, staged or not, in the project, its submodules and its `with` repositories. When it finds one, it sends nothing, starts no job and names the file, never what is in it. `takt doctor` says the same, but for a repository that only one job has under `with`: that is looked at when the job is sent. There is nothing to switch on.

| The key | Do |
| :--- | :--- |
| Is real | Never commit it. Move it out of the checkout, or add the file to `.gitignore` if git doesn't track it. Take it out again if it was put into a versioned file. |
| Is real, and the job needs it | Keep it here all the same, and pass it as a [secret](#secrets) with `from_file`. |
| Was made for tests, and opens nothing | Commit it. Takt sends what is committed. |

Files that git ignores or [`exclude`](#files-that-stay-on-your-machine) names aren't looked at, as they stay here. A key that the last commit has, in whichever file, stops nothing: it goes along with every job already. Neither does one that a merge, a cherry-pick or a rebase under way brings in, while Git still has it staged. Once you take the commit apart, with `git reset HEAD~1` where a rebase stopped for an edit for example, the key is new again. It stays new when a later commit of that rebase stops, as only a key that this very commit adds counts. In a repository without a reflog (`core.logAllRefUpdates=false`) every key that a rebase brings in is new. So is a test's key that comes with `git merge --squash`, `git cherry-pick -n`, `git revert` or `git stash pop`, that you took from another branch with `git checkout`, or whose commit you undid: until you commit it. With `--here` nothing is sent, so nothing is looked at.

Takt finds private keys that are text: those OpenSSL, OpenSSH and PGP write (`-----BEGIN ... PRIVATE KEY-----`), also inside a program or in JSON, as in the key file of a Google service account. It finds them packed in Base64 once more too, as in a Kubernetes secret. A test or a manual that only quotes the `BEGIN` line stops nothing. Takt doesn't find:

- passwords, tokens and cloud logins without such a key in them
- keys in binary files, such as `.p12` and `.jks`, in PuTTY's `.ppk`, in archives, or in text saved as UTF-16
- keys packed in any other way, or in Base64 that is packed again or whose lines happen to break in the words `PRIVATE KEY`
- keys in files over 8 MB
- keys that are committed, today or in the history

Those files travel as they always did, without a word about them. Keep the names in [`.gitignore`](/first-job/#keep-secrets-and-production-here) too, and keys outside the checkout.

## Data folders

A job gets the files git tracks, and none that git ignores. A training set or a set of sample images usually belongs to the second kind. Name its folder under `data`, and Takt brings it to the machine that runs the job:

```yaml
jobs:
  train:
    run: python train.py
    data: data/images        # one or a list, relative to this file's folder
```

```sh
# .gitignore
data/images/
```

The job finds the folder where it is in your checkout. The first run sends all of it, which can take hours for a big one. After that only files with new content go, and a renamed or deleted file sends nothing. Each run says what it did, and so does the job's log:

```text
takt: data/images: 6722 files (28.0 GB) checked, 3 hashed, the rest unchanged since last time
takt: data/images: on win-pc: 6722 files (28.0 GB) checked, 3 sent (6.1 MB), 6719 already there, 4.1s
```

Every checked file is in one of the numbers after it. Empty files, and those with the content of another one, are never sent, so they have a number of their own when there are some: `1200 sent (2.1 GB), 0 already there, 35 empty or the same as another`.

`takt run` submits the job once all of its data is there and checked, and says what it waits for until then. Press Ctrl+C at any time, or lose the connection: what arrived stays, and the next run goes on from there. To send a big folder ahead of the first job, run `takt data push train`. `takt data push --verify` reads every file on both sides, and sends again what is damaged. `takt data status` lists what each machine has.

Put `data` under the jobs that read it. At the top it holds for every job, and a lint job would wait for 28 GB too.

| Case | What Takt does |
| :--- | :--- |
| Files in the folder that git neither tracks nor ignores | Sends nothing, and names the line for `.gitignore`: they would travel twice. Versioned files in the folder go with it. |
| Files that [`exclude`](#files-that-stay-on-your-machine) names | Sends nothing. `exclude` always wins, a list in another branch or worktree included. |
| Copies of such files under another name | Sends nothing. Takt compares with the excluded files in this checkout, the main checkout, their submodules, other Git repositories inside them, and any commit of these: on a branch, a tag or a stash, and amended or undone ones for as long as Git remembers them. |
| Files a `takt.yml` reads a secret from (`from_file`), and copies of them, with or without a line break at the end | Sends nothing, a `takt.yml` in another branch or worktree included. The job gets the value as a [secret](#secrets) only. |
| Files that look like keys or passwords (`.env`, `id_rsa`, a private key inside a file) | Sends nothing, and names them. Pass such values as [secrets](#secrets). |
| Links in the folder | Sends nothing, and names the link: Takt follows none, so nothing from outside the folder can go along. |
| `.DS_Store`, `._*`, `Thumbs.db`, `desktop.ini`, empty folders | Leaves them out. |
| A file that changes while it is read or sent | Reads the folder again, up to three times. A job never gets half of one state and half of another, also across its data folders. |
| A folder written in other capitals than on the disk | Sends nothing, and says how it is called there. |
| A linked worktree without the folder | Uses the main checkout's, and says so. |
| Submodules, `artifacts` in the folder, one data folder in another, `../`, wildcards | Refuses them. |

Takt reads a file again when its size or times changed. A program that has a file mapped into its memory (`numpy.memmap`, some databases) changes it at once, but its times tell only once the program writes it out or ends. Until then a run may use the content from before. Close such files before you start the job, or have `takt data push --verify` read all of them.

Two runs that need the same large file at once don't both send it: one brings it, and the other waits for that and goes on if the first one stops.

What the job sees:

- In a container the folder is read-only. A job on Windows, macOS or Linux itself gets a copy of its own, which goes with the job. Write results elsewhere and bring them back with `artifacts`.
- All files have the same time, 1 January 2000, and none is executable. Tools that look for changes by file times don't notice new data, so have them compare content.
- `--here` jobs use the folder in your checkout. Windows VMs don't get data folders yet: use a container job or `--feature windows-native`.

A machine keeps what it got. A folder no job used for 30 days goes, and sooner when the disk runs short or unused ones take more than 100 GB or a fifth of it. The next run sends it again. A machine takes a folder only if 5% of its disk stays free. A Windows PC that runs both container and Windows jobs with the same data keeps it twice, once in WSL and once on Windows.

If your own machine can run the job too, its worker gets the folder as well, without a second copy where the disk can clone files (APFS, Btrfs, XFS). A [fallback machine](/scheduling/#fallback-machines) can then stand in when the others are away. That one goes after 7 days unused.

Update Takt on the coordinator and the workers first. An older coordinator or worker is named in the message, but an older `takt run` ignores `data` with a warning, and its jobs start without the folder.

## Secrets

Each secret is an environment variable in the job, read on the submitting machine and sealed to the worker that runs it:

| Form | Value from |
| :--- | :--- |
| `NAME:` | the submitter's `NAME` |
| `NAME: { from_env: OTHER }` | the submitter's `OTHER` |
| `NAME: { from_file: config/master.key }` | a file in the repository |
| `NAME: $(pass show api/key)` | expanded like a double-quoted `.env` value |

How they travel and who can read them: [Keep secrets](/secrets/).

## Commands that stay local

[The agents' hook](/hook/) keeps a coding agent from starting a test runner, a build, a container, a browser, a server, a render or an eval in its own session: it moves the command into a Takt job (or, with `hook: deny`, refuses it with the `takt run` line to use). `local` lists what this project lets run in the session anyway:

```yaml
local:
  - go vet
  - bin/rails test test/models/** test/helpers/**
  - bundle exec rspec spec/models/**
```

A pattern is the command's first words, then optionally globs. Without globs it allows the command with any arguments (`go vet` allows `go vet ./...`). With globs, every other argument the command is given must match one of them, and it must name at least one: `bin/rails test test/models/user_test.rb:12` runs in the session, while `bin/rails test`, `bin/rails test test/system/upload_test.rb`, and a run that mixes the two still go to Takt. `*` stays within a folder, `**` doesn't; options (`--verbose`) are skipped, so an option's value has to match too (`-n=/name/` is one word). `local` covers the session only, never the same command over `ssh`.

Keep it to tests that start nothing else: no browser, app server, database or parallel workers.

## Project commands that need a job

Use `move` for the project's own wrappers, scripts and task-runner targets. The hook judges a command by the program it starts and never reads a script, so `bin/ci`, `bash scripts/integration.sh`, `make test` or `npm run e2e` runs in the session unless it is listed here. The same matching rules apply. A specific `local` exemption still wins, and `hook: deny` gives the agent a command to run instead of rewriting it.

```yaml
move:
  - bin/ci
  - bash scripts/integration.sh
  - make test
  - npm run e2e
local: bin/ci --help
```

### A command that has a job

A command under the top-level `move` runs bare: in the project's image, with the project's secrets, and with none of the needs, artifacts or data folders a job declares. When there is a job for it, put the command under that job:

```yaml
jobs:
  e2e:
    run: bash scripts/e2e.sh npm run test:e2e
    runs-on: browser
    artifacts: test-results/
    move: npm run test:e2e       # one or a list
```

An agent that types `npm run test:e2e` now gets `takt run e2e`. A `cd` into the project, variables, and the pipes and redirections its output goes to stay as they were typed. The agent is told the job's name and its `run`.

| Typed | What the hook does |
| :--- | :--- |
| Exactly the command, in `takt.yml`'s own folder | Starts the job. `nohup` and `time` in front stay, and `timeout` goes: the job has its own. |
| The command with more words (`npm run test:e2e -- login.spec.js`), or behind `sudo` or `env` | Refuses it. The agent reads the job's name and a line that runs the command with its own arguments. A test runner or build that the hook knows (`npm test -- a.test.js`, `pytest -v`) is moved by itself instead, but only when the job says no more than `run` and `move`, and `run` is one of the commands under `move`: anything else, such as `runs-on`, `timeout`, `artifacts` or a script around the tests, would be lost. |
| The command reading a pipe or a file (`cat list \| ...`, `... < data.csv`) | Refuses it: a job gets no input from the line. The agent reads how to give it to the job. |
| The command of a job that may run outside a container or VM: `here: true`, `isolation: native`, or a `-native` feature in `runs-on` | Refuses it, and names the job and what it runs. The agent can start it with `takt run <job>`. In Codex so too when `run` is [another command](/safety/#what-takt-yml-can-start) than the one typed. |
| The command with `--help`, or with something that updates snapshots | As without the job's `move`. |
| Anything under `local` | Runs it in the session. List single test files and the like there. |
| The command from another folder, or over `ssh` | As without the job's `move`. The [`move` at the top](#project-commands-that-need-a-job) counts in the folders below too. |

Write each command out as it is typed, without `*`, `cd`, variables or pipes. A command belongs to one job. When its values change from run to run, name its beginning too: with `move: [python3 train.py --epochs 1, python3 train.py]`, `python3 train.py --epochs 2` is refused with the job's name, and without the second entry it runs in the session. Each entry typed by itself starts the job. The job always runs its `run`: with `pytest -v` under `move` and `run: pytest`, it runs without `-v`. A program's bare name, such as `make`, stands for that command alone: `make lint` still runs in the session. Where the hook knows the program, as with `pytest`, `pytest -v` counts as the command with more words. Without a coordinator to reach, a job whose `run` is the command typed runs in the checkout, outside the image, unless it uses a GPU, or asks for isolation or another system. One that runs another command stops with exit code 4 instead, and says how to run it here. What counts as the same is [strict](/safety/#what-takt-yml-can-start): for that, write `run` exactly as the command is typed.

The hook reads `takt.yml` before the line runs. If the line changes it before the job's turn (`git checkout other && npm run test:e2e`), nothing starts either, with exit code 4: type the command again, on its own line. See [What a repository's `takt.yml` can start](/safety/#what-takt-yml-can-start).

## Windows jobs

Declare what Windows jobs need once. Takt installs it into the project's own Windows image, and every Windows job starts from a fresh copy of it.

```yaml
windows:
  setup: |
    winget install --id RubyInstallerTeam.RubyWithDevKit.3.4 -e --silent --accept-package-agreements --accept-source-agreements
    gem install bundler
  env:
    RUBYOPT: -W0
jobs:
  test-windows:
    run: bundle install && bundle exec rspec
    runs-on: windows
```

`setup` is PowerShell, one step a line, run as the VM's administrator. The first job builds the image and says how far it got; later jobs start from it at once. The image is keyed by a hash of `setup`, `env` and the base image, so every checkout with the same setup shares it. A failing setup fails the job with its log, and isn't tried again until something changes or a day passes.

## Errors and older files

A key Takt doesn't know is named in one line and ignored, so a newer `takt.yml` still runs on an older Takt. A bad value is an error with the file, line and key:

```text
takt: takt.yml:7: jobs.test.mem: "6Q" is not a size (use 512M or 6G)
```

A `move` that Takt can't use only warns, in `takt run` and `takt doctor`, and is left out: an error would stop the commands the hook moves as well. An older Takt ignores a job's `move` with a warning too.

Takt still reads a `takt.toml` from an earlier Takt, for now, and says so on every run that reads it. Next to a `takt.yml` it fills in only what `takt.yml` leaves out. `takt config migrate` writes the `takt.yml` for you.
