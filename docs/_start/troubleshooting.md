---
layout: default
title: When something goes wrong
nav_order: 6
description: The usual problems with Takt, one per heading, each with the command that finds the cause and the fix.
---

# When something goes wrong

Start with `takt doctor`. It checks this machine, its coding agents and the project you run it in, and gives the command that fixes each problem. It only reads, and exits 1 when it finds one. `takt status` lists every machine, what each still needs, and why each queued job waits.

## A job stays queued

Select the job in the [dashboard queue]({{ '/dashboard/#why-is-my-job-waiting' | relative_url }}) or run `takt status` to see why it waits. If a GPU looks idle, [check its available memory]({{ '/dashboard/#why-is-a-job-waiting-for-gpu-memory-when-the-gpu-is-idle' | relative_url }}). `takt capabilities` says which machines could run it and what the others lack, with the command or setting that would change it.

## My other machines sit idle

If the project has no image, only Linux workers with MXC can run its portable jobs. Ask your agent to add a devcontainer. See [Project images](/images/).

## Agents don't use Takt

Start a new agent session: sessions that were open during the install don't have Takt's skill. If a new session still doesn't, `takt skill status` says what's missing or outdated, and `takt skill install` fixes it.

## Codex ignores the hook

Codex runs a hook only once you trust it. Open `/hooks` in Codex and trust `takt hook pre-tool` and `takt hook session-start`, then check with `takt skill status`. See [Trusting the hook in Codex](/agents/#trusting-the-hook-in-codex).

## A machine says "needs setup"

`takt status` and the dashboard show what it lacks and the command that fixes it. On Linux it's usually Docker: install it with buildx, as in [Linux notes](/installing/#linux-notes). A machine without git (Fedora and Arch cloud images have none, a new Mac has only Apple's placeholder) takes no job that ships code until git is installed; it picks it up within a minute, without a restart.

## A Windows PC says "Container GPU"

Its Linux containers can't use its NVIDIA card yet, and the note says why. Usually an update of the NVIDIA driver on Windows, or of WSL (`wsl --update`), fixes it. Then run `takt doctor` on that PC, which checks again at once. Its other jobs run meanwhile. See [CUDA in containers on Windows](/windows-and-macos/#cuda-in-containers-on-windows).

## A machine won't wake

Wake-on-LAN must be on in its firmware and its network settings. A whole-machine install turns on the network settings itself; the firmware's are yours, and the dashed Auto-sleep button on the dashboard says what is still off. Packets don't cross routers, so an awake machine of the fleet must be on the same network. Cloud VMs can't be woken. See [Sleep and wake machines](/sleep-and-wake/).

## A machine can't reach the coordinator

Other machines dial the coordinator on TCP 7743, so a firewall on the coordinator's machine can keep them out. Starting a fleet opens the port when firewalld or ufw is on; a firewall turned on later, or another one, needs it opened by hand:

```sh
sudo firewall-cmd --permanent --add-port=7743/tcp && sudo firewall-cmd --reload   # firewalld
sudo ufw allow 7743/tcp                                                            # ufw
```

When something else on the coordinator's machine has that port, `takt status` there says so. The coordinator tries again every 5 seconds until the port is free; `sudo lsof -nP -iTCP:7743 -sTCP:LISTEN` shows who has it. The same goes for the dashboard's port, 7742.

A worker learns the coordinator's current addresses each time it connects. When the coordinator's address changed and none of those the worker knows works any more, join the machine again: the line `takt join-command` prints has the new ones. With Tailscale on both machines that doesn't come up, since tailnet addresses stay. A laptop that joined before the coordinator had Tailscale learns the tailnet address the next time it connects at home.

A coordinator-only Mac answers its local network and the tailnet only. A machine elsewhere reaches it once both are on your tailnet, or through `takt join <host> --tunnel`. The coordinator's log names each address it turned away.

## Takt says this session isn't in its group

Takt's people are in its group, `takt`, and a session gets a new group only when it starts. Right after installing or joining, log out and back in, or run `newgrp takt` in that terminal.

## A Mac can't reach the fleet

macOS may keep apps off the local network until you allow them. The installer and `takt doctor` say so when it happens: allow `takt` in System Settings > Privacy & Security > Local Network.

## "The coordinator doesn't answer, so this job runs here"

The coordinator's machine is off, asleep or out of reach. A blocking `takt run` runs the job in your checkout instead, under its memory limit and outside its project's image, so a Git hook doesn't hold up a commit. These don't run there and end with exit code 4: a job that uses a GPU, one with `--isolation isolated` or `sandbox`, one for another operating system or machine, and a detached one. A failed snapshot also stops the job before execution. Use `takt -v run` for details. Turn the coordinator's machine on, or check the network between the two.

## A job waits and no machine takes it

`takt status`, the dashboard and the panels name the machine that could run the job, how it is away and since when:

- *needs cuda: win-pc has it, offline since 13:40*, or *off since 13:40*: turn that machine on, or check its network.
- *waits for win-pc, asleep since 13:40 and Takt can't wake it*: wake it by hand. [Sleep and wake](/sleep-and-wake/) says what Wake-on-LAN needs. With *no awake machine on its network can send the wake packet* behind it, turn on any of your Takt machines in that network, and Takt wakes this one through it.
- *needs cuda: win-pc needs setup: Docker isn't usable yet (sudo systemctl start docker) · oldbox: offline since 13:40*: win-pc is on and lacks one step. Run the command beside it, and the job doesn't need the machines behind it. Of those, the one seen last comes first.
- *waits for win-pc to run jobs again (its Run jobs here is off since 13:40; ...)*: someone turned its jobs off. The command that turns them on stands beside it.
- *needs cuda (no online machine)* or *needs rocm: no machine has it*: no machine Takt knows could run it. `takt capabilities` lists what each one has.

## A job waits although my laptop is idle

A [fallback machine](/add-machines/#a-laptop-you-work-on) takes a job only while every other machine that could run it is away. `takt status` says which it waits for:

- *waits for win-pc, offline since 14:02; laptop, the fallback machine, takes it at 14:04 unless win-pc is back*: nothing to do.
- *needs cuda: waits for win-pc, off since 14:02; the fallback machine laptop runs no GPU jobs*: turn that machine on.
- *win-pc is offline since 14:02, and laptop can't take it: it runs container jobs in its Linux VM, which is off*: run the command it names.
- *waits for win-pc, which is connected since 14:02 but doesn't answer*: the machine is there, so the laptop doesn't stand in for it, but Takt's worker on it hangs. Restart that machine, or Takt's worker on it.

To run a job on the laptop now, use `--machine laptop`, or `--here` for your checkout as it is.

## "Only laptop can run this, and it is a fallback machine"

No other machine could ever run the job, such as a macOS job in a fleet with one Mac. Takt refuses it rather than leave it waiting. Send it there with `--machine laptop`, or run it with `--here`. A GPU job runs there only with `--here`.

## "The coordinator may have job ..."

The connection broke after the job went out and before the coordinator answered. Takt asked again for a minute under the same job ID, which never makes a second job, and got no answer. It doesn't run the job in place then, because the coordinator may be running it. Once the coordinator answers again, `takt wait ID` brings the result, or says there is no such job.

## A job was stopped at its memory cap

Takt runs it again once with 1.5 times the memory, and remembers the size for next time. If that isn't enough, ask for more with `--mem`.

## A job went back to the queue

Its Linux machine ran short of memory, so Takt sent its newest job back to the queue to free some. The job keeps its id, runs again there or elsewhere, and counts as no failure. See [when memory runs short](/scheduling/#when-memory-runs-short).

## The coordinator runs another version

Workers move to the coordinator's build within a minute. When the CLI on a machine differs, update the coordinator: see [Update Takt](/installing/#update-takt). A worker that can't update, because its package repository doesn't have that version yet or it can't run the package manager, says why under its machine in `takt status` and `takt doctor`, with the command that updates it.

## A disk fills up

Takt removes what it keeps on its own schedule and leaves 15% of each disk free. See [What Takt keeps on a machine](/add-machines/#what-takt-keeps-on-a-machine). `TAKT_CACHE_DIR` moves the cache to a bigger disk.

## Still stuck

Open an [issue on GitHub](https://github.com/crmne/takt/issues) with `takt version` and the output of `takt doctor` and `takt status`.
