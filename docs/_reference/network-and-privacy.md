---
layout: default
title: Network and privacy
nav_order: 6
description: Takt sends nothing to us. Every connection Takt makes, when it happens, where it goes, and how to turn it off.
---

# Network and privacy

Takt sends nothing to us. It has no telemetry, no analytics, no crash reporting, no accounts and no licence checks, and it never checks for new versions on its own.

Everything else it sends goes between your own machines, or fetches something a feature you turned on needs.

## Between your machines

| Connection | When | Where | Turn off or change |
| :--- | :--- | :--- | :--- |
| Workers to the coordinator | Always, one connection kept open | TCP 7743 on the coordinator, TLS pinned to the coordinator's key at join time | |
| The coordinator listens | While it runs | TCP 7743 on every interface: workers, joining, its image registry | `takt serve --link <addr>`, and `--link-peers local` for the local network and the tailnet only |
| The dashboard | While the coordinator runs | `http://127.0.0.1:7742`, this machine only | `TAKT_WEB_ADDR`, or `--web` |
| The CLI and MCP server | Each command | A local socket on the coordinator's machine, pinned TLS on port 7743 from other machines | |
| Fleet discovery | The coordinator advertises; the installer listens for about 3 seconds | mDNS (`_takt._tcp.local`, UDP 5353) on your LAN | `TAKT_NO_ADVERTISE=1` on the coordinator |
| Tailnet discovery | When the installer looks for a fleet | Runs `tailscale status` locally, then TCP 7743 on each online peer | `--fleet <name>` or `--join <code>` |
| Wake-on-LAN | When work needs a sleeping machine, or you wake one | UDP port 9, broadcast on the sleeping machine's network | Auto-sleep off |
| `takt join <host>` | When you run it | Your own `ssh`, with your config and keys. When the host refuses SSH, one TCP connection each to its ports 445 and 135, opened and closed, to tell whether it's a Windows PC | |
| `takt join --tunnel` | While the machine is in the fleet | `ssh -R` from the coordinator to the host, with a key that may only listen on the host's `127.0.0.1:7743` | `takt remove <machine>` |
| Worker updates | Each minute, the worker asks the coordinator's version | The coordinator, over the pinned connection. A worker never installs a build its coordinator didn't serve. | |
| Project images | When a machine needs an image another one built, or builds a new version and reads the last one's step cache | The coordinator's registry, over the pinned connection | |

With `--link-peers local`, the coordinator closes a connection from any other address before TLS starts. Local means this machine, private and link-local addresses, Tailscale's (`100.64.0.0/10` and `fd7a:115c:a1e0::/48`), and public IPv6 addresses in the coordinator's own /64. It comes on top of the token and the pinned key, which every worker needs either way. A [coordinator-only Mac](/add-machines/#a-mac-that-only-coordinates) runs so. The default is `any`, for machines that dial in over a public address.

Each time a worker connects, the coordinator tells it the addresses it has, on the LAN and on the tailnet, and the worker remembers them. The coordinator looks them up once a minute. So a coordinator whose address changes, or that gets Tailscale later, is found again without a new join. New addresses replace the ones a worker was told before, except those of a kind the coordinator names none of (its tailnet addresses, while Tailscale is still starting). The addresses from the join always stay, tried last, and so does the key the worker pinned then.

Workers open no ports. A worker's only listeners are local to its own machine.

A coordinator installed for the whole machine on Windows adds two Windows Firewall rules, "Takt coordinator (TCP 7743)" and "Takt coordinator discovery (UDP 5353)", on private and domain networks only, never public ones, and removes them when Takt is uninstalled. The Windows installer looks for fleets through Windows' own network discovery, so it opens no port of its own. On Linux, one installed for the whole machine opens TCP 7743, and only that port, in firewalld or ufw when either is on, and the uninstall closes it again. Takt changes no firewall on macOS.

## Herdr

Connect Herdr to the machine where the agents run. Jobs submitted there use the
same Takt fleet and secret handling as jobs submitted in an ordinary terminal.
Takt does not copy machine lists, manage SSH access or move conversations.
The optional [Herdr panel]({{ '/herdr-panels/' | relative_url }}) uses the existing Herdr connection.
The client can see account labels and limits, host metrics, scratch paths during cleanup,
project names, requesters, machine events and fleet activity. A client with command access can request
an account change, scratch cleanup or fleet changes on that host. Ordering and event actions use the coordinator’s local client API. Herdr permissions still govern that access.

## Agent accounts

The [account manager]({{ '/accounts/' | relative_url }}) reads local usage records and can ask the
Codex app server and Antigravity CLI for subscription limits. These tools
may contact their provider using the host's sign-in. Usage checks can run on
opening or refreshing Accounts and during opt-in automatic selection.
Takt stores profile references and usage summaries locally. Takt does not
send provider profiles to the coordinator. Project [job secrets]({{ '/secrets/' | relative_url }})
still travel encrypted to the selected worker.

## To the internet

| Connection | When | Where | Turn off or change |
| :--- | :--- | :--- | :--- |
| The installer | When you run it | Takt's release archive and checksums from `github.com/crmne/takt/releases` | `TAKT_RELEASE_URL`, or `TAKT_FROM_DIR` for local files |
| A build for another platform | When a worker on a platform the coordinator has no build for asks for one | The coordinator downloads that platform's archive from GitHub releases once, and checks its checksum | `TAKT_RELEASE_URL` |
| Apple's Command Line Tools, on a Mac | When a Mac joins or is set up without them | Apple's software update servers | Install them yourself first |
| Tart, on a Mac | When the worker starts and Tart isn't installed | `github.com/cirruslabs/tart` releases | Install Tart yourself first |
| macOS VM images | On a Mac with macOS VMs on | `ghcr.io/cirruslabs`: one macOS image with Xcode (about 71 GB) | `takt machine set <machine> --macos off` |
| The Linux VM, on a Mac | With the Linux VM on (off by default) | `ghcr.io/cirruslabs/ubuntu`, then Ubuntu's package mirrors for Docker inside it | `--linux-vm off` |
| The Linux VM, on Windows | With the Linux VM on (off by default) | Alpine Linux's mirrors (`dl-cdn.alpinelinux.org`), checked against a pinned checksum | `--linux-vm off` |
| The containers' GPU check, on Windows | With the Linux VM on and an NVIDIA card, once | `nvcr.io`: NVIDIA's CUDA sample image (about 90 MB), pinned by digest | `--linux-vm off` |
| The Windows image | On one Linux machine with KVM, when Windows VMs are on | Microsoft's download servers, `fedorapeople.org` for the virtio drivers, and GitHub for Git for Windows and OpenSSH | `--windows off`, or `TAKT_WINDOWS_VMS=off` |
| A project's Windows image | The first Windows job after its `setup` changes | `cdn.winget.microsoft.com`, then whatever its `setup` installs | |
| Windows machine setup | When a Windows machine joins | winget for Git for Windows and QEMU, and Microsoft for WSL | |
| Container images | When a job's image is built or pulled | Whatever registry its Dockerfile or devcontainer names | |
| Your jobs | While they run | Whatever the job's own command reaches | |

## What leaves your machine, and what doesn't

- **Your code** goes to the coordinator as a git snapshot, and from there to the worker that runs the job. It never leaves your fleet. The git history goes along, unless `takt.yml` has an [`exclude`]({{ '/takt-yml/' | relative_url }}#files-that-stay-on-your-machine): then only the working tree goes, without the files it names. Those reach neither the coordinator nor a worker. `takt.yml` itself travels, so the patterns can be read there. A private key in a new or edited file stops the job before anything is sent, but [not every credential is recognized]({{ '/takt-yml/' | relative_url }}#private-keys-in-new-files).
- **[Data folders]({{ '/takt-yml/' | relative_url }}#data-folders)** that `takt.yml` names go to the machine that runs the job, through the coordinator, which passes them on and keeps nothing. That machine keeps them for later jobs, for 30 days after the last one. Files that `exclude` names or that look like keys or passwords stop the whole folder before anything is sent. A folder no `data` names never leaves: git ignores it, and so does Takt.
- **Secrets** go to the coordinator sealed to the one worker that runs the job. The coordinator can't read them. See [Keep secrets]({{ '/secrets/' | relative_url }}).
- **Machine statistics** (CPU, memory, disk, network) go from each worker to its own coordinator, for the dashboard and the scheduler. Nowhere else.
- **Agents.** Teaching your agents runs their own CLIs (`claude mcp add`, `codex mcp add`) and writes files in their folders. Takt itself sends nothing. `--no-agents` skips it.

## The dashboard and the website

The dashboard listens on loopback by default. To use the full dashboard from
a laptop, forward the coordinator's port over your existing SSH connection.

```sh
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:17742:127.0.0.1:7742 home-server
```

Open `http://127.0.0.1:17742` on the laptop. Stop SSH to close the tunnel.
Anyone able to use that local port can operate the dashboard: approve
machines, put them to sleep, cancel and move jobs, and read job logs, which
hold whatever a command printed. For fleet status alone, the Herdr Fleet view needs no
port forwarding.

Setting `--web 0.0.0.0:7742` exposes status and live events over HTTP
without a login on every IPv4 interface. Direct remote requests can only
read that: job logs and every button answer only the coordinator's own machine.
Keep this port off the public internet.

The dashboard page loads its fonts from Google Fonts in the browser that opens it. It ends with a link to the source code on GitHub, which loads nothing until you select it. This site, takt.now, serves its own fonts and counts page views with [Plausible](https://plausible.io/data-policy), hosted at stats.paolino.me, which sets no cookies and stores no personal data.
