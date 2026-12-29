# Heavylift

**Your agents work on the laptop. The heavy jobs run on the PC.**

Heavylift moves builds, tests, renders and training runs that coding agents start on a laptop to a Windows PC with a GPU, and brings the results back. A small Mac that is always on holds the queue and wakes the PC when there is work.

Heavylift is a modified version of [Takt](https://github.com/crmne/takt), the job scheduler for coding agents by Carmine Paolino. Most of what it does is Takt's work. It is an independent project, not made or endorsed by Takt's author. The command is still called `takt`, and so are its services and files, so it can't run beside the original on one machine.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/images/dashboard-dark.webp">
  <img alt="The Takt dashboard: machines with live stats, what their jobs use, running jobs by priority, and the queue (example data)" src="docs/assets/images/dashboard-light.webp">
</picture>

## What Heavylift changes

Based on Takt 0.4.0 ([`ec728021`](https://github.com/crmne/takt/commit/ec728021fcd1ec7e86c6cc53e8bb14bd8d1f5975)), modified since 23 December 2026. The git history has every change.

- **GPU for containers on Windows.** Linux containers in WSL 2 can use an NVIDIA card (`cuda`), once the PC has proved that a container reaches it. [Windows and macOS](docs/_machines/windows-and-macos.md)
- **Data folders.** A job names folders that git ignores, such as training images. They are checked by hash, and later runs send only what changed. [takt.yml](docs/_projects/takt-yml.md)
- **A laptop as fallback.** It runs CPU jobs only while no other machine can. GPU jobs wait and say why. [Add machines](docs/_machines/add-machines.md)
- **A Mac that only coordinates.** It holds the queue and wakes the others, and never runs a job. [Add machines](docs/_machines/add-machines.md)
- **Project commands that move by themselves.** `takt.yml` lists the commands that belong in a job, so an agent types `npm run test:e2e` and the job starts. [Hook](docs/_agents/hook.md)
- **Files that stay at home.** `exclude` keeps versioned files on your computer, and a job with a private key in a new file isn't sent. [takt.yml](docs/_projects/takt-yml.md)
- **More control in Orca.** Cancel and reorder jobs and read their logs in the panel. [Orca panel](extensions/orca/README.md)
- **Fewer lost and doubled jobs.** Dropped connections, sleep and cancelled jobs are handled in more cases. [Scheduling](docs/_reference/scheduling.md)

## Install

There are no ready-made builds yet, so build it yourself. You need Git and Go 1.27.4 or newer.

> The installer at takt.now, the Homebrew, Linux and Nix packages, and `install.sh` and `install.ps1` in this repository all install the original Takt, without these changes.

**1. Build** for every machine, from a checkout on a Mac or Linux:

```sh
git clone https://github.com/AaronJacques/heavylift.git
cd heavylift
script/fleet-build ~/takt-builds
```

**2. Start the coordinator.** Copy the folder to the Mac that is always on, and run there:

```sh
cd ~/takt-builds
sudo ./takt-darwin-arm64 setup --coordinator-only --builds "$PWD" --dry-run   # shows what it will do
sudo ./takt-darwin-arm64 setup --coordinator-only --builds "$PWD"
```

**3. Join the other machines.** `takt join-command` on the coordinator prints the line for a Mac or Linux machine, `takt join-command --windows` the one for a Windows PC. [Add machines](docs/_machines/add-machines.md) has the details.

**4. Connect a project.** [Your first job](docs/_start/first-job.md) goes through it step by step.

**5. Add the Orca panel**, on the computer Orca runs on:

```sh
orca plugin dev load extensions/orca
```

## Run

```sh
takt run --name "webapp: tests" -- npm test
takt run --name "model: train" --feature cuda -- python3 train.py
```

Say what a job needs, never which machine. Name recurring jobs in an optional [`takt.yml`](docs/_projects/takt-yml.md).

## Documentation

The pages in [`docs/`](docs) describe this version, except for their install commands. [takt.now](https://takt.now) describes the original. [DESIGN.md](DESIGN.md) explains how it works, and [CONTRIBUTING.md](CONTRIBUTING.md) how to build and test it.

Please report problems with Heavylift [here](https://github.com/AaronJacques/heavylift/issues), not to Takt.

## License

[AGPL-3.0](LICENSE), like Takt.

Copyright (c) 2026 Carmine Paolino. Changes copyright (c) 2026 AaronJacques.
