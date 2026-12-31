---
name: stackden-docker-stacks
description: Run a project's Docker Compose stack in its own isolated den with the stackden CLI. Use when starting, testing or debugging services with Docker or Compose, when a port is already in use, when working in a second checkout or git worktree of the same project, or when the user mentions stackden or a den.
---

# Running Docker stacks with stackden

A den is a container with its own Docker daemon, made for one project directory. Two checkouts of a
project can run the same stack at once: ports, container names and volumes never collide. Each stack has
volumes of its own, which survive `stackden stop`, `upgrade` and `rm`. The project is mounted at the
same path inside, so you edit files and use git on the host as usual.

## The rule

Everything that touches the stack goes through `stackden exec`. Plain `docker compose` on the host would
start a second copy of the stack with empty volumes (databases etc.).

```
stackden up                                  # create or start the den, bring the stack up, print URLs
stackden exec docker compose ps
stackden exec 'npm run migrate && npm test'  # one quoted string runs in bash
stackden exec docker compose exec -T db psql -U app < seed.sql
stackden exec docker compose up -d --build   # after changing code that is built into an image
```

`exec` keeps your current directory and returns the command's own exit code. If a command says there is no
den, or that it is stopped, run `stackden up`. It is safe to repeat.

## Addresses

Port 3000 in the den is not always port 3000 on this machine. Take URLs from `stackden status` (or
`--json`, field `url`) and give the user those. Inside `stackden exec`, the original ports work.

`stackden use` moves the original port numbers to this den, for example when a login only accepts
localhost:3000. It takes them away from another den, so ask the user if `status` says another den has them.

## Long commands

```
stackden job start test 'npm ci && npm test'
stackden job wait test -t 300     # exit code of the job, 124 if it is still running, 125 if it was cut off
stackden job logs test -n 50
```

Stopping, removing or upgrading a den cuts off its jobs. Look at `stackden job ls` first; another agent may be waiting.

## A second checkout

```
git worktree add ../shop-login -b login
cd ../shop-login
stackden up                       # empty volumes (databases etc.)
stackden up --from shop           # or: a copy of den shop's volumes
```

Copying needs the source den stopped. `--pause-source` stops and restarts it; ask the user first.
Run `git worktree` commands on the host only: a den sees no other worktrees and would prune them.

## When something is wrong

- `stackden status` names the broken service and the next command.
- `stackden logs SERVICE` shows a service's log, `stackden logs` the den's own.
- `stackden doctor` checks the machine: disk space, Docker, limits.
- After the project's directory was moved or renamed, `stackden up` in the new place takes the den along. If it
  does not find it, `stackden ls` shows the name: `stackden up --name DEN --adopt`.
- If a den "belongs to another directory", ask the user whether this is the same project. `--adopt` gives it the
  existing volumes, `--name OTHER` a new den.

## Ask the user first

- `stackden rm --purge` and `docker compose down -v` delete volumes (databases, uploads etc.) for good.
  `stackden rm` keeps them.
- `stackden trust` approves commands from the project's `stackden.toml`. Show them to the user.
