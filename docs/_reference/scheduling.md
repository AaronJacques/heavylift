---
layout: default
title: How scheduling works
nav_order: 4
redirect_from:
  - /design/
  - /prior-art/
description: "How Takt's job scheduler works, in the vocabulary of Borg, Kubernetes and Nomad: admission by measured memory and CPU, spread scoring, learned sizing, wake-on-demand and rescheduling."
---

# How scheduling works

Takt has one coordinator with a central queue, and a worker on each machine. The scheduler is a pure function: given a snapshot of machines, running jobs, the queue and run history, it returns a list of actions (start, wait, cancel). The coordinator runs it whenever something changes. State lives in one SQLite database.

Takt decides the three things the kernel can't: which machine a job runs on, when it starts, and which job yields when memory runs short. Everything else it leaves to the kernel. Every number is a measurement or a forecast from one, and the only hard wall is the machine.

This page uses the usual cluster-scheduling words. If you only want to build with agents, the short version is: **say what a job needs, leave the size out, and Takt puts it where it fits without hurting anything else.**

## A job's life

1. **Submit.** `takt run` snapshots the working tree as a git commit, uncommitted changes included, and pushes it to the coordinator. The coordinator keeps one store per repository, which its linked worktrees (`git worktree add`) share, so a new worktree's first job sends only the commits the coordinator doesn't have yet, not the repository's whole history. Under [`exclude`](/takt-yml/#files-that-stay-on-your-machine) in `takt.yml` the commit has no history, and each list has a store of its own.
2. **Size.** The scheduler forecasts the job's size from its history, and from what it asked ([learned sizing](#learned-sizing)).
3. **Place.** The job is filtered, scored and bound to a machine, or stays queued with a reason.
4. **Run.** The worker fetches the commit (only what its copy of the repository lacks), starts the job in the selected container, VM or native checkout, and streams the log.
5. **Report.** The worker reports the exit code, peak memory, CPU and GPU memory, which feed back into sizing. Files the job declared as artifacts come back to your checkout, whether it passed or failed, and so do the screenshots a failed job's log names (`tmp/screenshots/`, `tmp/capybara/`).

Binding is late: a job stays in the central queue until a machine has room, and is never pre-assigned to a per-machine queue (as in Sparrow).

## Queue order and priority classes

Four priority classes: `P0` (landing a change), `P1` (checks, the default), `P2` (exploration), `P3` (idle). The queue is ordered by priority, then age. To keep a steady stream of checks from holding exploration back forever, a `P2` or `P3` job that has waited 30 minutes queues one class higher (`P3` as `P2`, `P2` as `P1`); `P1` never ages into `P0`, which stays for landing. The dashboard and `takt status --json` list the queue in this order; `takt status` lists your own jobs first, the newest on top. A job that can't be placed doesn't block the jobs behind it: each scheduling pass considers every queued job, so a small job runs as soon as it fits somewhere (no head-of-line blocking).

`takt move ID up` moves a queued job past the one ahead of it, `down` past the one behind it. It stays within the class it queues in then, and takes its place along when it goes back to the queue. When it ages into the next class, it queues there by its age again. A place says when Takt looks for room for the job, never where it may run: moving a job up doesn't bring a [fallback machine]({{ '/add-machines/' | relative_url }}#a-laptop-you-work-on) in any sooner, and the waits below still count from when it was submitted. With `--past ID` nothing moves when another job is next to it by now. A job attached to an identical one has no place of its own.

Takt never stops a running job to make room for a more urgent one. A higher priority starts first when room frees up, and gets a larger CPU weight while it runs. Only a machine short of memory sends a job back to the queue ([below](#when-memory-runs-short)).

Takt never keeps a machine idle for a job that can't start yet. A large job waits until enough frees up on a machine it fits, and smaller jobs behind it run meanwhile wherever they fit. When room frees up, the queue order decides who gets it, so the large job goes first if it is ahead. A large job that has to start soon should be submitted in a higher class. A job that an asleep machine could take waits for that machine's wake instead, and a request no machine could ever satisfy is clamped (below).

GPU memory is the one thing a waiting job holds. Once a job has waited a minute for it, jobs behind it take none on the machines it waits for, so a stream of small GPU jobs can't keep a bigger one waiting for good. That holds for every job expected to take GPU memory there, whether or not it passed `--gpu-mem`. On Windows, a job that only another program such as a game keeps waiting holds nothing: smaller GPU jobs start in the room that is left.

## Feasibility filtering

A machine is **feasible** for a job only if all of these hold:

- **Constraints.** It is online, not asleep (or its lid closed), not stopped by its owner, not in a failure cooldown, and has every feature the job needs (`darwin`, `windows`, `cuda`, `arm64`...). A job in its project's container gets `browser` from its image, not from the machine, so any machine that runs containers, a Mac's Linux VM included, takes it. Before such a job runs, the worker checks its image has a Chromium (on its `PATH` or in Playwright's cache), once per image; if it has none, the job fails at once, since every machine builds the same image, and says to add it to the project's `.devcontainer/` (which Takt uses before a root `Dockerfile`), not to a production image. Jobs name needs, never machines.
- **Size.** The job's size fits the machine at all: its memory, less what Interactive mode keeps, and its GPU memory.
- **Room now.** The machine has memory, CPU and GPU memory for it at this moment ([admission control](#admission-control)).
- **Limits per kind.** At most two macOS VMs per Mac and two Windows VMs per host.
- **Disk.** At least 5% of the disk its jobs write to is free.
- **Data.** It has all of the job's [data folders](/takt-yml/#data-folders), whole and checked. They go to a machine before the job is submitted: one that has them already, else a regular one that is awake, else one Takt wakes for it. If no machine has them any more for 5 minutes, the job ends and says to run it again.

A request no machine can ever satisfy is clamped to the most the biggest feasible machine could give. One that would fit but finds too little free memory waits, and is clamped only when the shortage has lasted two minutes without a break. A clamped job says so when it asked for that size (`--mem`); a size Takt chose itself, such as a Windows job's 4 GB, is clamped without a word. What Takt's own jobs hold on a machine counts as memory that comes back, so a job waits for it rather than being clamped. So does the whole size of its Linux VM in WSL 2 while that runs, since Takt stops the VM 15 minutes after its last job. A job waits for the VM's memory for at most 20 minutes, as other container jobs may keep the VM busy and other programs may hold the memory. After that it is clamped to what the machine has without it. A job whose needs no machine has, and no setting could give, is rejected at submit with the reason.

## Admission control

A job starts on a machine when the machine has room for it now. Where Takt can measure what jobs use, room is measured. Elsewhere it adds up the sizes jobs reserved.

| Where the job runs | Memory | CPU |
| :--- | :--- | :--- |
| Linux (cgroup v2) | measured: what the jobs there really use | measured: CPU use and CPU pressure |
| A Mac's Linux VM (container jobs) | measured: what Docker says each job's container uses, against the VM's memory | reserved cores, up to 2x while the Mac's CPU is under 85% busy |
| macOS and Windows VMs | reserved: a VM holds its whole size | reserved cores, as above |
| Native macOS and Windows | measured when every running job is native and has a reading | the host's measured load with room for new jobs |
| Windows Linux VM (WSL 2) | reserved sizes | reserved cores, as above |

GPU memory is measured on NVIDIA cards under Linux and Windows ([below](#gpu-memory)). On other cards it is reserved, from `--gpu-mem`.

### Memory by measurement

On Linux, all jobs share one **budget**: the memory free now, plus what the jobs already use, less headroom for the system (5% of RAM, between 512 MB and 2 GB; in Interactive mode what it keeps for the person, 4 GB unless set for the machine). The budget moves with what you and your sessions use. The kernel holds the jobs to it (`MemoryHigh` on their slices): past it, it takes memory back from the jobs and slows them, never your programs or agent sessions.

Against that budget, each running job counts for what it takes:

- A job that has run 5 minutes counts at what it uses, plus 10%.
- A younger job hasn't grown to its size yet, so it counts at what an ordinary run of it uses, or at its use plus 10% when that is more. An ordinary run is the median peak of its past runs; with none, what its project's similar jobs used; else its whole size.
- A job in a VM counts at the VM's size.

A new job starts when an ordinary run of it fits in what is left, with spare room for one bad run: the largest gap, among it and the young jobs there, between a job's forecast size and its ordinary run. Takt keeps room for one such surprise at a time, since jobs rarely have their worst run together. The machine's memory pressure outside its jobs (PSI `some avg10`) must also be under 10%. A job that waits for memory says so: *2 GB of 31 GB of the memory for jobs free, needs 3 GB plus 1 GB spare for a bigger run*.

So memory a job asked for but doesn't use no longer keeps others waiting.

A job's own memory limit there is three times its size. It only stops a runaway: the budget is what keeps the machine safe. A job that reaches its own limit is stopped whole and [runs again once with more](#rescheduling).

Container jobs in a Mac's Linux VM start the same way, against the VM's memory less a tenth (at least 512 MB) for the VM's own system. Each keeps a limit of its size.

On macOS, Takt samples native jobs' process trees. On Windows, it reads CPU accounting and the private resident memory of the processes in each native job's Job Object. When every running job is native and has a memory reading, Takt uses the same past-run estimates and spare room for growth. Native jobs keep their individual limits. They share no system-wide Takt ceiling. If any reading is missing, or a VM job is running on the host, admission uses reservations.

### Memory by reservation

A macOS or Windows VM holds its whole size, whatever the job in it uses. Containers in WSL 2 also use reservations. A job starts when the sizes reserved on the machine, plus its own, fit the machine's memory (less what Interactive mode keeps), and the memory free right now covers the job plus the headroom above. Each job runs under a hard limit of its size (see [how jobs are bounded](/safety/#how-jobs-are-bounded)).

Learned sizes keep those reservations close to what jobs use.

### CPU

On Linux no cores are fenced or pinned. A job runs on every core, and the kernel shares them by the jobs' weights, which come from their cores and priority. Exceeding its cores slows neighbours a little and kills nothing.

A job starts by what the machine measures. Up to 85% CPU use a machine simply takes the job. Past that it takes one more job at a time, each once the last has shown its load (15 seconds), while its CPU pressure (the share of the time work waits for a CPU) stays under 30%. The wait reason then reads "CPU 97% busy, and its work waits for a CPU 34% of the time". In Interactive mode the cores kept for the person come off that 85%, and the machine stops there.

A macOS or Windows machine running measured native jobs checks host CPU load plus what the arriving job expects to use. It stops admitting new jobs at its normal CPU threshold, with room for a large job to start by itself. With reservations, it admits up to 2x its cores while measured CPU use stays under 85%. If no eligible machine has the requested cores, the job may get an **elastic grant** of at least half.

**`--cores` is a hint, not a fence.** A test runner or build tool starts a worker per core it sees, so every job gets variables that say how many to start, unless it sets them itself: `TAKT_CORES`, `PARALLEL_WORKERS` (Rails), `OMP_NUM_THREADS`, `CARGO_BUILD_JOBS`, `GOMAXPROCS`, `MAKEFLAGS`, `CMAKE_BUILD_PARALLEL_LEVEL` and `PYTEST_XDIST_AUTO_NUM_WORKERS`. The number is the job's cores, and at least a quarter of the machine's (two at least).

### GPU memory

The [dashboard’s VRAM bars]({{ '/dashboard/#why-is-a-job-waiting-for-gpu-memory-when-the-gpu-is-idle' | relative_url }}) show each card’s usage and, where measured, how much room is left for new jobs.

A GPU's memory can't be taken back from a job. A job that asks a full card for more fails, or goes on and writes garbage. So on NVIDIA cards under Linux and Windows, Takt starts GPU jobs by what the card really has free, which its worker reads with `nvidia-smi`. Under Linux it also reads what each process holds on the card, and tells jobs apart by their cgroups.

Every job that passes `--gpu-mem` or asks for a GPU capability the card offers (`cuda`, `nvenc`, `vulkan`, `opengl`) has a **forecast**, the GPU memory it is expected to take:

- what it asked with `--gpu-mem`;
- else the median peak of its own passing runs;
- else what its project's similar jobs used (the same command and features);
- else 4 GB, for a first run.

The job starts when its forecast fits in the card's memory, less:

- what is in use on the card now, by anything: Takt's jobs, a desktop, a model server someone started by hand;
- what the jobs that started in the last 10 minutes are still expected to take (each one's forecast less what it holds so far), since a job may pull its image and load its model before it takes its memory;
- headroom of a twentieth of the card, between 256 MB and 1 GB.

A forecast is never more than the card less that headroom, so a job alone on a card starts. On Windows it is also cut by what the desktop holds: with no GPU job of Takt's there, up to 3 GB in use, and a third of the card at most, counts as the desktop's. The job then has less than its forecast, so close what you don't need before a run that must have the whole card. With more in use, a game or your own training is on the card. The job waits for it and says *4.6 GB of 11 GB GPU memory free, other programs hold 5.9 GB, needs 8.8 GB*. A job that waits says so: *4 GB of 24 GB GPU memory free, after 3 GB kept for jobs still loading, needs about 6 GB, as its past runs*. On a machine with several such cards, the one with the most room counts.

On a Windows machine, Windows jobs and containers in its Linux VM share the card, and both count, as the desktop does. NVIDIA's driver doesn't say there what each process holds. Takt learns what a job takes when it is the only GPU job on the machine from its start: how much more the card has in use than right before it. What another program takes meanwhile counts as the job's. A job that shares the card, starts right behind another or was running when the worker restarted has no such reading. It counts for its whole forecast in its first 10 minutes, besides what the card has in use, so another job may wait a little longer than it had to.

Where a job's use is measured, its run records the most GPU memory it held, and its result says it: *used 3.1G of 4G reserved, 2.6G GPU memory*. Takt only decides when the job starts. It sets no limit on a job's GPU memory, so pass `--gpu-mem` for a job whose first run needs more than 4 GB.

On other cards (AMD, Intel) GPU memory is reserved: jobs that pass `--gpu-mem` start while their sum fits the cards' memory, and a job without it counts for none.

### When memory runs short

Jobs that grow after they start can still leave a Linux machine short of memory. When its `MemAvailable` falls below the headroom above, when memory pressure outside its jobs reaches 25%, or when its jobs fill their budget and stall there, Takt sends one job running there back to the queue: the lowest priority class first, and in it the newest, which loses the least work. The job keeps its id, reruns later or on another machine, and no failure is counted. A `--here` job is never picked, since it would run a second time: it runs to its end. The log of a job that goes says *build-box was short of memory (...), so Takt sent this job back to the queue to free it*. Takt waits 30 seconds before it sends another from the same machine, so each one's memory comes back first.

Agent sessions are protected apart from jobs. On Linux they get a guaranteed floor (`MemoryLow` on `takt-agents.slice`), and systemd-oomd stops jobs first. When a session reaches its own memory cap and the kernel kills one of its processes, such as a build or a `takt wait` it started, the session keeps running (`OOMPolicy=continue` on its scope, from systemd 253). On macOS a watcher samples each agent's process tree. On Windows a Job Object enforces the memory limit. See [agent session limits](/safety/#agent-sessions).

## Placement and scoring

Among feasible machines, Takt picks one by these keys, in order:

1. **No overcommit.** A machine whose jobs' cores, with this job's, stay within its own beats one that would go past them.
2. **No avoidable VM.** A Linux machine's own Docker beats a Mac's Linux VM or WSL 2, and a joined Windows machine beats a Windows VM: no boot, and no share of a host held for the VM.
3. **Spread score.** The share of cores and memory left free after placing the job: measured CPU use where it is higher than the jobs' cores, and the measured budget for jobs where there is one. Highest wins. This is spread (worst fit), not bin packing: on a few machines people also use, keeping load even matters more than leaving whole machines empty.
4. **Not the coordinator's machine**, where someone is most likely working.
5. **Image locality.** A machine that already holds the project's newest image (no pull, no build).

Building a project's image on a machine that hasn't it takes minutes (a Mac's Linux VM or WSL 2 spends them on apt and bundle), longer than many test suites run. So for a job whose history says it runs for less than 3 minutes, image locality comes right after overcommit, before everything else, and a machine with the image that would overcommit still beats one without it. When only machines without its image have room, such a job waits up to 3 minutes for one that has it (*waits up to 3 minutes for build-box, which has its image ready: building it on mac-mini would take longer than the job runs*), then builds where there is room. A job with no history, or a longer one, is placed by room as above.

## Wake-on-demand

Sleeping machines are capacity too. When a job has no feasible awake machine, or the best one would have to overcommit, and an asleep machine with auto-sleep on would take it outright, the coordinator wakes that machine with Wake-on-LAN and holds the job for it. Jobs held for the same machine count against it, so one wake isn't promised to more work than fits. If the machine isn't back within 3 minutes, the job overcommits after all. A job bigger than every machine runs with less on one that is awake. Only when none is does Takt wake one for it, the biggest.

An auto-sleep machine sleeps after 10 minutes with no jobs (or the time set for it with `takt machine set MACHINE --auto-sleep-after`), when nothing queued could run on it. See [Sleep and wake machines](/sleep-and-wake/).

## Fallback machines

A machine set to `--fallback on` (a laptop someone works on) stands in for the others. For each job, Takt looks at the regular machines that could run it once awake and idle, and the fallback machine is a candidate only while all of them are away:

| A regular machine that could run the job | Away? |
| :--- | :--- |
| online or just connected, even when it is full, has jobs off, is draining or just failed the job | no |
| asleep or dropped off, and Takt can wake it | once a wake went unanswered for 3 minutes |
| shut down, its lid closed, or asleep with no way to wake it | yes |
| asleep with its jobs off or draining, so that Takt doesn't wake it for work (`takt sleep --requeue` leaves it so) | yes |
| offline without a word | after 2 minutes |

A machine that is away or asleep counts with what it could do when it last had Docker: Docker and WSL 2 often go a moment before the link when a machine shuts down. One that is online with its Docker down is there, and container jobs wait for it. After 5 minutes online without Docker, that machine counts as one that has none, until Docker runs there again: Takt doesn't wake it for container jobs, and the fallback machine doesn't stand in for it. New container jobs are still taken, and wait for it: *waits for win-pc, which had no Docker when it was last up (14:02): start Docker there, or run the job again with --machine laptop*. An hour after it was last up, Takt counts on it once more: it wakes the machine to look again, or the fallback machine takes the job when it can't. A machine woken for a job stays awake for it for up to an hour, so a Docker that is slow to start gets its time. A job that nobody waits for any more is tried less and less often: see [Submitter away](#rescheduling).

For a job with [data folders](/takt-yml/#data-folders), only a regular machine that has them counts. If only the fallback machine has them, it runs the job.

A job that uses a GPU (a GPU feature, `--gpu-mem`, or a devcontainer that requires one) never goes to a fallback machine, and neither does one no regular machine could ever run. `--machine` and `--here` still send work there, GPU jobs with `--machine` excepted. Overflow workers come first. The job's log and `takt status` say what happened: *on the fallback machine laptop: win-pc is offline since 14:02*.

## Learned sizing

Agents are bad at guessing resource requests. They over-ask by habit, which strands capacity, or under-ask, which gets jobs killed. Takt forecasts instead. Each job has a kind (its name, within its project), and every run records its peak memory and average cores.

The learned size is:

- **memory:** the larger of the p95 and the maximum peak, plus 25%, rounded up to 512 MB (at least 1 GB);
- **cores:** the p95 of average cores used, plus 25%, rounded up.

The effective request then follows these rules:

| The job asks | Its size | Its own limit |
| :--- | :--- | :--- |
| nothing | the learned size; with no history, its project's similar jobs, else 2 GB and 1 core | its size |
| far more than learned: over 2x after one run, or any amount over after three | the learned size | what it asked |
| less than its measured peak | the peak | its size |
| about what it uses | what it asked | what it asked |

The size is what a machine that reserves books for the job, and on a machine that measures, the most Takt expects it to grow to. The limit is tripled where jobs share a budget ([above](#memory-by-measurement)). So an over-ask no longer strands free memory, and the job still keeps its own limit as a safety margin. When a job asks at least twice its peak over at least three runs, Takt tells the agent: *this job peaked at 2.8G over the last 5 runs; ask --mem 4G (or omit --mem: Takt reserves 4 GB)*. A memory-cap kill is recorded too, at its cap, which says only that the job needs more: when no run reached more, the next estimate is 1.5x that cap, the step its retry got, and the hint says *a run of this job was stopped at its 3 GB memory cap, so it needs more than that; ask --mem 5G (or omit --mem: Takt reserves 4.5 GB)*, never the cap as its peak. One cap kill may be an accident (a leak in one branch) rather than what the job needs, so it sizes only until the runs after it say otherwise: once three passing runs recorded after it each used less than that cap, the kill stops counting, and the job is sized from its passing runs again. A job that really needs more passes above the cap, or is killed again, and stays sized up. Only passing runs and memory-cap kills set the learned size. A failed run may have stopped before its real work (a missing database), so its peak can only raise the size above what passing runs used, and alone it never sizes a job below the 2 GB default; a run that failed within 10 seconds, or for an infrastructure reason, counts for nothing.

A job whose name has no history yet (names that change every run, such as "app: test <files>") is sized from its project's other jobs of the same family: the same command (as `bin/rails test` or `go test`) and the same features (`browser`). It takes the 90th percentile of what those jobs needed, plus the same margin, and never less than the 2 GB default; it needs at least two such runs. The result line says where an unsized job's size came from: *used 4.1G of 6G reserved (sized from 12 runs of similar bin/rails test +browser jobs)*. A job with no such runs yet gets the 2 GB default, and its result says only what it used: *used 3M of 2G reserved*. A `--here` job on Linux whose containers ran in its own slice (see [how jobs are bounded](/safety/#how-jobs-are-bounded)) is measured with them: its result reads *used 6G of 14G asked (with the containers it started)*, and its run sizes the next. A run whose work went elsewhere (a `docker build`, which the daemon runs itself, or containers on another Docker host) measured only the client, so it sizes nothing and its result says *(not counting the containers it started)*.

Cores work the same way, with one more rule: since CPU is a weight, a job that uses more cores than it asks counts at what it really uses.

## Rescheduling

- **Memory limit.** A job killed at its own limit is requeued once with 1.5x the memory it reached (bounded by the biggest machine), and placed again. On Linux the first process the kernel kills at the cap stops the whole job: a `--here` job's scope goes at once (`OOMPolicy=kill`, which sets `memory.oom.group`), and a container job's container within a fraction of a second, so the kernel never kills its processes one at a time while the job starts new ones. Its log says it in one line, *stopped at its 4G memory cap; retrying with 6G*, and so does the result of a job stopped there again (*stopped at its 6G memory cap; it was retried once already, so ask for more with --mem*). A `--here` job isn't requeued: it ends there and says so. A cap hit is never reported as an infrastructure failure, even when the job's runner was lost with it.
- **Infrastructure failure.** A run that ended without a result (its runner was lost) or a known crash pattern requeues the job once on another machine. It is never blamed on the commit. A `--here` job is the exception: it runs in your folder as it is, and what it already did there isn't undone, so it is never run again by itself. It ends as lost and says why, for example *the job's runner on build-box ended without a result (its worker restarted, or the runner was stopped); it was not rerun because --here jobs may have side effects*. Two infrastructure failures in a row put a machine in a short cooldown. A container job whose Linux VM (on a Mac or in WSL 2) doesn't confirm that the job ended there isn't requeued either, since it may still run in the VM: it ends as lost and says so. The same holds when only the job's runner was lost: Takt stops what it left in the VM first. When the VM confirms it, or runs no more, the job is requeued like any other.
- **Linux VM that didn't take the job.** The call that hands a container job to its machine's Linux VM can fail before anything ran there. When the VM confirms that the job never began, or WSL failed before the job was handed over, the job goes back to the queue under its own id, counted as neither failure nor retry. If another machine has room for it now, that one takes it at once. Otherwise it starts again after 10 seconds, then 20, 40, 80 and 160, on the same machine too, whose VM may have failed for a moment only. When the same machine fails it twice in a row, the job waits for another one that can run it. The job avoids a machine it left like that for 10 minutes. Once every machine that can run it has failed it, they take turns after those pauses. Its log says *back in the queue: win-pc's Linux VM failed to take the job, which never began*, and so does its wait reason during a pause. While it waits for another machine, the wait reason names what keeps it from each one, for example *win-pc: already tried, its Linux VM failed to take the job*. The sixth time it is lost. When WSL fails like that 3 times in a row over 2 minutes or more, the PC offers no container jobs until its Linux VM works again, and its card and `takt status` say why.
- **Link failure at start.** When a machine's link fails as a job starts there (its worker restarting to update, say), the machine may have taken the start or not. Takt asks it once it reconnects. A run it has is the job's and goes on. A job it never started goes back to the queue under its own id and place, and only after 3 such trips within 2 minutes is it lost. When the machine stays away for 2 minutes, the job runs on another machine that can take it. With none, or when it was starting on a fallback machine, or for a `--here` job, it waits for the machine to say. The same holds for a job on its way into a Windows VM, whether the link breaks as its machine starts the VM, as the VM gets the checkout, or as it takes the start. The next attempt gets a VM of its own. A third broken link before the job started counts as an infrastructure failure, however far apart the three are, since the VM may be what brings its machine down. A restart of the machine under the job (see *Machine restarted* below) is one of the three too: after two restarts, the first broken link counts as a failure.
- **Coordinator restart.** Running jobs keep running on their machines, and the next coordinator attaches to them again. A job the restart caught before it started on its machine goes back to the queue, counted as neither failure nor retry. A job whose time limit passed while the coordinator was away isn't timed out unheard: its machine is asked first how it ended.
- **Submitter away.** A job runs on whether or not the machine that submitted it is there, and `takt wait ID` brings its result later. A job still in the queue keeps its place too when another machine's `takt run` drops off (a laptop that sleeps). It is cancelled once nobody has waited for it for 24 hours, and so is a job that `takt run` handed back with exit 75. Only `--detach` jobs wait without end. Most often only a person can end such a wait, so a machine doesn't stay awake for it all day. It stays awake for the job for the first hour. After that Takt wakes it for the job 2, 6 and 14 hours after the last one stopped waiting, for up to an hour each time. Once someone waits again (`takt wait ID`), the machine is woken and kept awake as for any other job. Ctrl+C in `takt run` stops the job at once.
- **Lid closed.** When a Windows laptop's lid closes, its worker lets Windows sleep and tells the coordinator, which puts its running jobs back in the queue under the same id, counted as neither failure nor retry, and places nothing there until the lid opens. A `--here` job stays: see [below](#here-jobs).
- **Going to sleep.** A Linux worker hears from logind that its machine is about to sleep (a closed lid, a suspend from a menu) and tells the coordinator first, holding the sleep off for the moment that takes. Its running jobs go back to the queue at once, counted as neither failure nor retry, and the machine takes nothing until it wakes. A `--here` job stays: see [below](#here-jobs). This needs systemd 257 or later.
- **Machine gone offline.** A machine whose link drops without a word (it slept without saying so, or lost its network) keeps its running jobs for 2 minutes, which covers a network blip or its worker restarting to update: if it reconnects in time, Takt attaches to them again and they finish there. Meanwhile the dashboard shows them as waiting (*laptop went offline at 21:36; back to the queue at 21:38 unless it reconnects*), not as holding room. After that they go back to the queue when another regular machine can take them, counted as neither failure nor retry, and whatever is left of their run there is stopped once the machine connects again. With no other machine, or only a [fallback machine]({{ '/add-machines/' | relative_url }}#a-laptop-you-work-on), a job stays with its machine, since it may still run there and would run twice: *win-pc is offline since 14:02; the job may still run there, so Takt doesn't start it twice. takt cancel ID gives it up*. A job on a fallback machine stays there in the same way, even when the machine it stood in for is back: a laptop that lost its network still runs it. It ends once the laptop is back, its time is up, or someone cancels it. Nothing set meanwhile moves a job that stays: not its machine's jobs or fallback role turned off, not a drain, not another machine that joins or takes jobs again. Takt sends the machine a wake packet if it may (never a fallback machine), and picks the job up again once it connects. What still runs there of a job that was cancelled or ended as lost meanwhile is stopped at that moment. A machine that said it was shutting down or going to sleep runs nothing any more, so its jobs go back to the queue (a `--here` job ends as lost with a shutdown, and sleeps with a sleeping machine).
- **Time limit while the machine is away.** A limit that passes within those 2 minutes counts once the machine is back: a run that ended by then keeps its result, and one still going is stopped. The same holds for a machine that doesn't answer at the limit though its link still looks up. When the machine stays away longer, a job that stays with it ends as lost once its time is up, since nobody knows how it ended. A job that may never have started waits for its machine to say, past its time limit too, but for no more than 24 hours: after that it ends like any other whose time is up. A job without a time limit waits on. A coordinator that restarts meanwhile counts the 24 hours afresh. `takt cancel ID` gives the job up at any time.
- **Link lost while artifacts come back.** A job whose command has ended stays running until its artifacts are here. When its machine's link drops meanwhile, Takt collects them once it reconnects, for up to 10 minutes, which the job's timeout doesn't count. A coordinator that restarts meanwhile tries for 10 minutes more. After that the job ends as its command did, and `takt run`, `takt wait`, `takt artifacts` and the MCP tools say that its artifacts are missing and why.
- **Machine restarted.** A machine that restarts under a job (a system update, a power cut) and comes back without its run sends the job back to the queue, counted as neither failure nor retry, up to twice per job. After that it counts as an infrastructure failure, since the job itself may be what brings the machine down. Links to a Windows VM that broke before the job started there (*Link failure at start* above) count towards the same two. A PC that shuts down slowly, as Windows does for an update, ends the run before its link. So when a run vanishes and no other machine can take the job, or it may still run in a Linux VM, Takt waits up to 2 minutes to see whether the machine is going down, and says so in the job's log. If it is, the job runs again once the machine is back, and not before. The same holds for a container job whose Linux VM ended first, on a Mac or in WSL 2, or ended alone while the machine's link was away. The job then says that the VM ended, not that the machine restarted. When the VM didn't confirm that the job had ended there, only a machine that said it was shutting down counts, since the VM can outlive its worker's link. A `--here` job ends as lost, as above.
- **Drain.** Turning **Run jobs here** off on a machine stops its jobs and puts them back in the queue under the same id, counted as neither failure nor retry. A `--here` job ends for good instead, and says why. A machine out of reach can't be told to stop: a job that stays with it (*Machine gone offline*) stays there with jobs off too, `takt machine set` names it, and it goes on once the machine is back. Turning jobs off once more then stops it, and `takt cancel ID` gives it up. When the link turns out to be gone only as Takt stops the job, the job stays there in the same way, and its log says so: *laptop didn't answer as Takt was stopping this job, so it stays there instead of going back to the queue*. Once the machine is back the job ends there, or goes back to the queue if the stop had arrived after all. The same holds when the coordinator restarts while it is stopping a job. A `--here` job doesn't stay in that case: it counts as cancelled at once, and whatever still runs of it is stopped once the machine is back. `takt machine drain MACHINE` is the gentle way: the machine takes no new job, and the ones running there finish. With `--remove`, Takt then removes it from the fleet, as `takt remove` does. `takt drain` stops new placements on every machine so the coordinator can restart.
- **Stop not confirmed.** Whenever Takt stops a job to run it again (jobs off, a sleep, a closed lid, memory running short), it starts again only once its machine confirms that the run ended. A machine that answers but can't say so, because its Linux VM is silent or a process won't end, keeps the job. `takt status` and the job's log say why: *Takt is stopping this job, but win-pc can't say that it ended there, so it starts nowhere else and Takt asks again*. Takt asks every 30 seconds, also after the machine or the coordinator was away, and the job goes back to the queue once the machine confirms the end. Its time limit ends it before that, and so does `takt cancel ID`. One exception: when a machine that goes to sleep, or whose lid closed, loses its link before it answers the stop, the job goes back to the queue without that confirmation and may start on another machine (see *Machine gone offline*).
- **Ownership.** If the agent that ran `takt run` on the coordinator's own machine goes away, its job is cancelled. A job from another machine outlives its `takt run` (see *Submitter away*), and so does one that `takt run` handed back with exit 75, because only a person can end its wait: it stays queued under the same 24 hours. `takt run --detach` jobs keep running on their own.

### What a running job is waiting for

A running job is in one of these stages. The coordinator stores each before it acts on it, so the next coordinator, or the same one after a dropped link, knows what is left to do. No stage is run through twice for the same attempt.

| Stage | The coordinator knows | When the link or the coordinator was away |
| :--- | :--- | :--- |
| Starting | It gave the job a machine. The machine hasn't answered the start yet. | It asks the machine. Never started: back to the queue. Started: the next stage. |
| Started | The machine took the start, or was found with the run. | It attaches again. A run that has ended keeps its result, whatever the clock says. One still going past its time limit is stopped. Run lost: back to the queue, or lost for a `--here` job. |
| Command ended | How the command ended (exit code, memory and CPU used), stored with the job. | It only collects the artifacts, for up to 10 minutes. The job never runs again, and a group's fail-fast no longer cancels it. |
| Over | The job's end, which is its command's, with its artifacts or why they are missing. | Nothing is left to do. |

After a restart or a dropped link, a `--here` job starts again only when its machine says it never took the first start. A worker from before Takt could ask can't say so, and the job then ends as lost.

### `--here` jobs

A `--here` job works in your folder as it is, and what it did there isn't undone. So Takt never runs one a second time by itself:

- **Its machine sleeps** (a closed lid, a suspend, or a laptop whose link drops without a word, as a Mac's does): the job sleeps with it and goes on once the machine wakes. Until then its wait reason says *laptop is asleep since 21:36; the job sleeps with it and goes on once it wakes*. Takt sends no wake packet to a machine that said it goes to sleep. The machine itself keeps the job's time limit from then on; Linux and macOS don't count the time asleep. Any other machine that drops off without a word may still run the job, which then ends as lost at its time limit (*Time limit while the machine is away*).
- **Its machine runs short of memory:** the job runs to its end, and another job goes.
- **Someone turns Run jobs here off,** or `takt sleep --requeue` does: the job ends: *Run jobs here was turned off on laptop; it was not rerun because --here jobs may have side effects; run it again yourself if that is safe*.
- **It reaches its memory limit, its machine shuts down, or its runner is lost:** the job ends as lost and says why.

## Not wasting work

- **Fail-fast groups.** When a job in a `--group` fails, the group's other jobs are cancelled on every machine, except one whose command has already ended.
- **In-flight deduplication.** An identical job already queued or running is joined instead of run twice: the same snapshot (uncommitted and untracked files included), command, subdirectory, features, environment, artifact patterns and `--with` snapshots. Files under `exclude` don't count, as the job doesn't get them. The joined job names the run it joined, gets its result, and gets its artifacts in its own checkout. If that run is cancelled, it runs on its own. When the coordinator stops just as the run ends, the joined job takes its result once the coordinator is back. It runs on its own if the run's artifacts are gone by then. `--no-cache` opts out.

`takt status` reports wasted machine-hours by cause, and submit-to-result latency at p50 and p90.

## Prior art

| From | Takt borrows | Takt leaves out |
| :--- | :--- | :--- |
| [Borg](https://doi.org/10.1145/2741948.2741964), [Kubernetes](https://kubernetes.io/docs/concepts/scheduling-eviction/scheduling-framework/) | filter then score, reservations vs limits, compressible CPU, image locality | preemption by priority, the plugin framework |
| [Nomad](https://developer.hashicorp.com/nomad/docs/job-specification/constraint) | one Go binary, workers that dial in, constraints, spread | Raft, Serf, placement by declared asks only |
| [HTCondor](https://htcondor.readthedocs.io/en/latest/concepts-overview/matchmaking-with-classads.html) | probed machine features matched against job needs | the ClassAd language |
| [Slurm](https://slurm.schedmd.com/priority_multifactor.html) | multi-resource accounting, priority classes | backfill, fair-share trees |
| [Sparrow](https://cs.stanford.edu/~matei/papers/2013/sosp_sparrow.pdf) | late binding | random probing |
| [Bazel remote execution](https://github.com/bazelbuild/remote-apis) | in-flight deduplication | hermetic action caching |
| [Zuul](https://zuul-ci.org/docs/zuul/latest/gating.html), merge queues | fail-fast groups | rebasing inside the scheduler |

## Reproducing the scheduler benchmarks

Run the planner benchmark and the fixed workload replay with Go.

```sh
takt run --name "Takt scheduler benchmarks" -- go test ./internal/sched -run '^TestAdmissionReplay$' -bench '^BenchmarkPlan$' -benchmem -count 3 -v
```

On an AMD Ryzen 9 9900X, the median planning times from three runs were
36 µs for 8 jobs on 3 hosts, 484 µs for 64 on 6, and 4.88 ms for 256 on 16.
Each iteration calls the real planner on a synthetic queue of portable jobs.
This measures elapsed time spent planning a batch. Network, checkout and startup
time are outside the benchmark.

The replay submits 48 identical one-core jobs together to one 24-core host
with 128 GiB of RAM, 120 GiB available. Each requests 16 GiB and takes ten
minutes. The planner runs every simulated minute. The only change between
each pair of runs is whether the scheduler receives memory measurements.

| Actual use per job | Reservation only, jobs/hour | Measured, jobs/hour | Reservation only, p95 wait | Measured, p95 wait |
| :--- | ---: | ---: | ---: | ---: |
| 4 GiB | 48 | 57.6 | 50 min | 40 min |
| 8 GiB | 48 | 48 | 50 min | 45 min |
| 16 GiB | 48* | 41.1 | 50 min* | 60 min |

At 16 GiB the reservation-only run scheduled 128 GiB against 120 GiB
available. The starred results assume all those jobs survive. Measured
admission peaked at 112 GiB. This model does not simulate contention, kills,
retries, changing memory use or cache effects. A fleet throughput claim
would need real workloads and repeated trials.
