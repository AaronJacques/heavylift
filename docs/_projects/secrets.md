---
layout: default
title: Keep secrets
nav_order: 3
redirect_from:
  - /code-and-secrets/
description: Give jobs API keys and credentials, sealed to the one worker that runs the job and never readable by the coordinator.
---

# Keep secrets

Declare a project's secrets in its [`takt.yml`](/takt-yml/), for every job or for one job:

```yaml
secrets:
  RAILS_MASTER_KEY: { from_file: config/master.key }
  OPENAI_API_KEY: $(pass show openai/api-key)
  GITHUB_TOKEN:                # bare: the submitter's GITHUB_TOKEN

jobs:
  deploy:
    run: bin/deploy
    secrets:
      DEPLOY_KEY: { from_env: PROD_DEPLOY_KEY }
```

| Form | Value from |
| :--- | :--- |
| `NAME:` | the submitter's environment variable `NAME` |
| `NAME: { from_env: OTHER }` | the submitter's `OTHER` |
| `NAME: { from_file: config/master.key }` | a file in the repository; from a linked worktree, the main checkout's copy when the worktree has none |
| `NAME: $(pass show api/key)` | expanded like a double-quoted `.env` value: `$VAR` and `$(command)` work, so any password manager's CLI does |

Commit only references, never values. A secret that can't be read is named in one line at submit, and the job runs without it.

## How they travel

1. **Read on your machine.** At submit, `takt run` reads each secret where you are.
2. **Sealed to one worker.** Each worker has its own key pair. Takt seals the values with a NaCl sealed box to the public key of the worker that runs the job; only that worker can open them.
3. **Ciphertext only on the coordinator.** The coordinator relays the sealed box and can't read it. It keeps it only until the job ends, outside the database, then deletes it.
4. **Environment only.** The worker opens the box in memory, right before the job starts, and passes the values to the job's environment: in its container, native process or VM. Nothing is written to disk.
5. **Masked.** A secret that shows up in the job's output is replaced with `[REDACTED]`. Values never reach the database, the dashboard, `takt status` or MCP output.

To allow specific secrets during an image build, see [Secrets in the build](/images/#secrets-in-the-build).

## Files you already sent

A credential in a versioned file isn't a secret in this sense: it travels with the code. [`exclude`](/takt-yml/#files-that-stay-on-your-machine) in `takt.yml` keeps such files on your machine from then on. It can't take back what was sent before, so **replace every credential a job ever shipped**, then remove the copies.

Takt doesn't delete older copies itself, since a running job may still read them. A job's log names each project store that is left, with the command that removes it. A store no job uses goes by itself after 14 days. To remove everything at once, wait until none of the project's jobs run:

| Where | What to remove |
| :--- | :--- |
| Coordinator | `repos/<project>-<id>.git` in its state folder |
| Worker | `mirrors/<project>-<id>.git` and `worktrees/<project>-<id>/` in its cache folder. A Windows PC with the Linux VM has a second set in the `takt-linux` distro. |
| Images on a worker | `docker image ls --filter label=takt.repo` lists them as `takt/<project>-<id>`; then `docker image rm`, and `docker builder prune` for the build cache |
| Images on the coordinator | `repos/takt/<project>-<id>/_tags/<tag>` in its registry folder. Takt then clears the layers. |

Cache volumes, old job logs, artifacts and the coordinator's backups can hold the content too, and Takt doesn't look there.

## Who gets a secret

A job never receives a secret its project doesn't declare, and a worker only receives secrets for the job it runs. Only join machines you trust: see [Run Takt safely](/safety/).
