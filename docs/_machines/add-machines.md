---
layout: default
title: Add machines
nav_order: 1
redirect_from:
  - /machines/
description: Join a Mac mini, a home server or a rented VPS to your fleet, check on it, and remove it.
---

# Add machines

Every machine runs a Takt worker. The worker dials out to the coordinator over TLS, pinned to the coordinator's key, and keeps one connection open for jobs, code, logs and images. Takt uses no SSH and workers open no ports. The route can be your LAN, Tailscale, or both. Agents on a joined machine submit to the whole fleet too; see [How Takt works](/how-it-works/#agents-on-more-than-one-machine).

## Join

From the coordinator's machine, join another one you can `ssh` to:

```sh
takt join gpubox.local
takt join vps-1 --tunnel        # a machine outside your network, through an SSH tunnel
```

It checks that the host reaches the coordinator, installs Takt there for the whole machine (sudo asks for your password there once, over the same SSH; `--user` installs it for your login alone), joins it already approved, waits until it's online and says what it can run. It uses your own SSH config and keys, and works for Linux, macOS, and Windows hosts with OpenSSH. `--name` picks the machine's name; `--no-agents` skips teaching its agents.

Without SSH, run the installer on the machine and approve the code it shows (see [Install Takt](/installing/)), or paste the line `takt join-command` prints.

A Windows PC has no SSH server out of the box, so `takt join` can't reach it (it says so when it finds one). Run this on the coordinator's machine, and paste the line it prints into PowerShell on the PC:

```sh
takt join-command --windows
```

Windows asks once for an administrator. Its prompt can open behind the PowerShell window, as a flashing shield on the taskbar; if nobody approves it within 5 minutes, the line stops, changes nothing, and says how to try again. Setup installs Git for Windows with winget. On a brand-new PC winget may not work yet for the first few minutes after the first sign-in: then install Git for Windows from [git-scm.com](https://git-scm.com) and run `takt doctor`.

To try a machine before it takes the fleet's jobs, print the line with `--not-used`, test it with `takt run --machine <name> -- <command>` from the coordinator's machine, then turn it on. Until then it holds its own `--here` jobs too, and their wait reason says so:

```sh
takt machine set <name> --jobs on
```

`takt status` and the dashboard show each machine as **ready**, **getting ready** or **needs setup** (with the command that fixes it), **asleep**, **off** (it was shut down; Wake-on-LAN turns it on only if its firmware allows), **won't wake** (Wake-on-LAN didn't bring it back), **stopped** (someone took it out of use), or **offline**. A Mac with FileVault waits for its disk to be unlocked at its screen after a reboot. The coordinator's own machine is marked `(coordinator)`.

## A Mac mini or a home server

Any machine that is on most of the time makes a good build machine. Turn on auto-sleep if it can wake over the network, and it sleeps when there is no work and wakes when there is:

```sh
takt machine set mac-mini --auto-sleep on
```

A Mac runs automatic macOS jobs in MXC or a fresh VM and Linux containers in its Linux VM. A Linux box with KVM can also run Windows VMs (`takt machine set home-server --windows on`). See [Run Windows and macOS jobs](/windows-and-macos/).

## A laptop you work on

A laptop that sends jobs to the fleet can also stand in for it. Make it a **fallback** machine:

```sh
takt machine set laptop --fallback on
```

It takes a job only while every regular machine that could run it is away: shut down, offline for two minutes, or asleep and either not coming back when Takt wakes it or not to be woken for work. A machine that is full, has jobs off, is draining or is waking up isn't away, so jobs wait for it. Asleep, one with its jobs off or draining is away all the same, since Takt doesn't wake it for work: that is how [`takt sleep --requeue`](/sleep-and-wake/#auto-sleep) leaves a machine, and the laptop may take its jobs right then. The next job goes to the regular machine again once it is back.

- It never gets a job that uses a GPU. Those wait for the machine that has one.
- Takt never wakes it for work, and a fallback Mac may sleep while it runs no job.
- A job that runs there stays there. When the laptop loses its network, the job waits for it, even if the regular machine is back, so nothing runs twice. `takt cancel ID` gives it up.
- It doesn't get jobs no regular machine could ever run, such as macOS jobs in a fleet with no other Mac. Send those there with `--machine laptop`, or run them in your checkout with `--here`.
- A project with an image runs in the laptop's Linux VM, which is off on a new Mac: `takt machine set laptop --linux-vm on`.

To keep fleet jobs off it until its role is set, join it with `--not-used`, then set `--fallback on` and `--jobs on`. A fallback machine is the opposite of an [overflow worker](/sleep-and-wake/#use-a-cloud-machine-for-overflow), which takes jobs when the others are full, so a machine can't be both.

## A cloud machine (Hetzner example)

A Linux VM you rent joins like a machine at home. We tried the smallest Hetzner Cloud VM, a **cx23**: 2 vCPU, 4 GB of memory, 40 GB of disk, Ubuntu 24.04, about EUR 5.49 a month (EUR 0.0088 an hour).

| Step | Took |
| :--- | ---: |
| Create the VM through Hetzner's API | 33 s |
| Install Docker | 43 s |
| Run the join line | 7 s, connected 1 to 2 s later |
| A small Dockerfile job | 18.9 s |
| A cold `go build ./...` of a mid-size Go project | 74 s (a busy 24-thread desktop: 38 s) |

**1. Make the coordinator reachable.** The worker dials out to the coordinator on port 7743, which a VPS can't reach at home by itself. Two ways:

1. **An SSH tunnel Takt keeps up.** `takt join vps-1 --tunnel` puts a key of the coordinator's own on the VPS, allowed only to listen on its `127.0.0.1:7743` (no shell), and keeps `ssh -N -R` open from the coordinator's machine, reconnecting when it drops. No tailnet, and no port open at home. The machine's card says it's "reached through an SSH tunnel from" the coordinator, and `takt remove` closes the tunnel and takes the key back out, once the machine's worker hears it was removed. In our trial with a hand-made tunnel, the worker reconnected 9 s after it dropped and kept its settings.
2. **A tailnet**, better for machines you keep: put the VPS on Tailscale and join it with `takt join vps-1 --host <the coordinator's tailnet name>`.

**2. Prepare the VM.**

```sh
sudo apt update && sudo apt install -y docker.io docker-compose-v2 docker-buildx
sudo systemctl enable --now docker
sudo apt install -y systemd-oomd   # optional: Ubuntu Server doesn't run it
```

**3. Join** it with `takt join vps-1 --tunnel`; add `--not-used` to test it first. The installer puts Takt's own account, `takt`, in the `docker` group. Cloud VMs can't be woken with Wake-on-LAN, and most don't expose KVM, so Windows and macOS VMs stay on your own machines. When you're done, `takt remove <name>`, then delete the VM.

## A Mac that only coordinates

The fleet needs its coordinator whenever someone wants a job run, so it belongs on a machine that is always on. A small Mac with other work to do, such as a home server, can do just that and never run a job itself:

```sh
sudo takt setup --coordinator-only
```

It holds the queue, serves the dashboard on the Mac itself, and wakes sleeping machines on its network. Before `sudo` asks for a password, and with `--dry-run`, setup lists all it will add: the account `takt`, one LaunchDaemon (`now.takt.coordinator`), Takt's folders, the command `/usr/local/bin/takt`, and Apple's Command Line Tools where they are missing. An earlier takt that it replaces is in that list. Another program called `takt` is never replaced: while one is at `/usr/local/bin/takt`, setup refuses.

- The Mac gets no worker, so the fleet doesn't list it. `--here` and `--machine` jobs for it are refused, and `takt run` there never falls back to running a job in place. Jobs you send from it run on the other machines.
- It installs no Tart, no VM, no sudo rule and nothing for coding agents. It changes no power setting, and leaves other services, Docker and VMs alone. While the coordinator runs, it keeps the Mac from idle sleep.
- Its port, TCP 7743, answers the local network and your tailnet only (`takt serve --link-peers local`). To let machines dial in from anywhere, set `"link_peers": "any"` in `/etc/takt/system.json` and run `sudo takt setup` again.
- The coordinator starts at boot with nobody logged in. With FileVault on, that waits until someone unlocks the disk after each restart or power cut: at the Mac's screen, or from macOS 26 on over SSH with a password when Remote Login is on. Setup says so. It also says when the Mac would stay off after a power cut.
- `sudo takt setup` keeps the role, and so does an update. `sudo takt setup --whole-machine` gives the Mac a worker.
- `sudo takt uninstall` removes what setup added and nothing else. Apple's Command Line Tools stay, and so does `/usr/local/bin` when setup had to make it. A takt that setup replaced doesn't come back.

To run a fleet on a build of your own, bring the builds for its other machines along, since no release has them. In a checkout with Go installed:

```sh
script/fleet-build ~/takt-builds                                   # every OS and architecture, about 200 MB
cd ~/takt-builds                                                   # on the Mac, once the folder is copied there
sudo ./takt-darwin-arm64 setup --coordinator-only --builds "$PWD"
```

The coordinator serves them, and workers move to its version by themselves. Later builds go in with `sudo ./takt-darwin-arm64 system update --builds "$PWD"`. Both refuse a folder of another version than the `takt` that installs it, and leave the builds that are there. Without `--builds`, a build of your own is refused once the coordinator serves another version's, since the other machines would be left on that.

A Mac that already is a worker of another fleet, or still runs jobs, is refused until it has left or they have ended. One that was a worker of its own fleet stops being one, and its Linux VM stops too. The VM images, Tart and the job caches stay until `takt uninstall`; setup lists them.

## What Takt keeps on a machine

Everything Takt keeps can be rebuilt, and Takt removes it again:

| What | Removed after | Except |
| :--- | :--- | :--- |
| Job checkouts | 1 day after the job | |
| Project images and canary builds | 7 days unused | |
| Project caches and repository mirrors | 14 days unused | |
| VM images a machine no longer needs | 30 days | |
| A Rust project's cargo target dirs (one for each of its jobs running at once) | each removed whole once it takes over 30 GB, or a tenth of the disk if that is less; one beyond the first goes whole after a day unused | anything used in the last 10 minutes, and never while a job uses it |
| Images in the coordinator's registry | beyond each project's newest three | images a queued or running job needs, and any pushed in the last 30 minutes. The last image of each Dockerfile, which the next build takes unchanged steps from, stays as long as it is one of these |
| The coordinator's copy of a repository's snapshots | 14 days with no job | |

Cargo never removes what it built, so a target dir keeps growing. Takt doesn't pick through it: once one is over its cap, the next cleanup that finds no job using it removes it whole, and that project's next build there starts cold, unless the project uses a shared compiler cache such as sccache.

A canceled job can leave a checkout without a final result. Takt checks for a live runner and container mounts before reclaiming it. A live retry protects the whole checkout. If the runner never recorded a process ID, Takt waits up to a week before treating the attempt as abandoned.

Takt aims to keep at least 15% of each disk it writes to free and its own removable files under a quarter of it. When a disk falls short, the worker tidies at once (it looks every 5 minutes, and before each job) and removes whatever of Takt's was used least recently, whatever kind it is, until the disk is back within budget. Nothing a running job uses goes, and nothing used in the last 10 minutes. Docker's build cache, which other builds on the machine share, goes in the same order, but only to free space.

Takt never touches Docker images or volumes that aren't its own, nor folders in its cache dir that aren't its own: the event log names those when a disk stays short. A machine with less than 5% of its disk free takes no new job until it has more. `TAKT_CACHE_DIR` moves the cache to a bigger disk.

In the web dashboard or Herdr, expand a machine and open **Hardware details → Takt storage**. Its hourly reading shows free space on the cache disk, which may differ from the home disk. **Reclaimable** estimates the size of job checkouts and project caches eligible under pressure. **Protected** covers those currently in use or too recent to remove. A lock or shared disk blocks can reduce what cleanup frees. The image registry has its own policy and appears separately. These estimates exclude personal scratch folders, Docker volumes and external build caches.

### A cleanup command of your own

Takt removes only its own files. To free space another tool keeps, such as a shared compiler cache, set `TAKT_CLEANUP_COMMAND` in your own shell profile:

```sh
export TAKT_CLEANUP_COMMAND='mbx gc --max-size 40GiB'
```

Each session's background cleanup and `takt gc` run it as you, from your home directory, when the disk holding your home or your sessions' scratch folders has less than 15% free. It has 10 minutes. Preview with `takt gc --dry-run`, which names the command without running it. The fleet worker never runs it and never requests access to your account. Unset the variable to disable this.

## Remove a machine

```sh
takt remove laptop
```

This revokes its token, cancels its jobs and closes its tunnel. A per-user worker uninstalls itself the next time it connects; a machine-level one stops and forgets the fleet, and `sudo takt uninstall` there removes it.
