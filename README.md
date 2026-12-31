# stackden

stackden runs each checkout of a project in its own Docker daemon. Two copies of the same Compose stack can be up at
once, with the same ports, container names and volumes, and you don't change the compose file.

```
$ cd ~/shop && stackden up
shop  running  branch main  /home/me/shop

SERVICE   STATE     OPEN ON THIS MACHINE    PORT IN THE DEN
db        healthy   localhost:5432          5432
web       running   http://localhost:3000   3000

$ cd ~/shop-login && stackden up --from shop
shop-login  running  branch login  /home/me/shop-login

SERVICE   STATE     OPEN ON THIS MACHINE     PORT IN THE DEN
db        healthy   localhost:21003          5432
web       running   http://localhost:21004   3000
```

The second copy is a git worktree that started with a copy of the first one's database. `stackden use` moves ports
3000 and 5432 to it when something insists on the original numbers, such as an OAuth redirect.

It is meant for people who run several coding agents on one repository, and works just as well without any agent.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="The dashboard: three dens with their services, states and addresses" src="docs/dashboard-light.png">
</picture>

## What you get

- **Nothing to add to the project.** No config file, no second compose file, no rewritten ports.
- **Databases outlive the den.** `stackden rm` keeps them, and the next `stackden up` in the same directory uses them again.
  Only `--purge` deletes them.
- **A copy of a database in one command.** `stackden up --from shop` starts a branch with real data, and nothing you do there
  reaches the original.
- **Stacks come back after a crash.** A den cleans up what a killed Docker daemon leaves behind, which matters on WSL2.
- **Agents know where they are.** They get the den's name and current URLs, and a Compose command aimed at the wrong
  Docker daemon is stopped before it runs.
- **One dashboard for all of it,** with logs, start and stop, and a button that moves the original ports.

## Install

You need Linux or WSL2 with [Docker Engine](https://docs.docker.com/engine/install/) and cgroup v2, which is the default
on current distributions. Docker Desktop and macOS are not supported yet.

```
curl -fsSL https://raw.githubusercontent.com/lukaszkli/stackden/main/install.sh | sh
stackden doctor
```

The script puts one binary in `~/.local/bin`. `go install github.com/lukaszkli/stackden@latest` works too.

Then, in any project with a compose file:

```
stackden up
```

There is nothing to configure and nothing to add to the repository. The first start downloads the den image (about
750 MB on disk, once).

## Everyday use

```
stackden exec docker compose logs web      # any command, in the directory you are in
stackden exec 'npm run migrate && npm test'
stackden status                            # what runs, on which URLs, what is broken
stackden stop                              # free the memory, keep everything
stackden rm                                # remove the den, keep its databases
```

You keep editing files and using git on the host. The project is mounted in the den at the same path, so error messages
and stack traces point at real files. `stackden help` lists all commands.

## With coding agents

```
stackden agent install
```

This teaches the agents on your machine, not your repositories. Claude Code gets a plugin that does two things:

- Every session and subagent is told which den the project uses and which URLs work right now.
- `docker compose up` aimed at the host is stopped, and the agent gets the command to run instead.

Codex, Gemini CLI and other agents that read `~/.agents/skills` get the same instructions as a skill.
[More about agents](docs/agents.md).

## What it costs

Measured on WSL2 with Docker 28: a new den is ready in 1.3 seconds and uses about 52 MB of memory before your containers.
Each den has its own copy of your images, so a stack with 5 GB of images takes 5 GB per den. Images your host's Docker
already has are copied from there instead of being downloaded.

## What it does not do

**A den is not a sandbox.** It is a privileged container. It keeps projects from getting in each other's way, and it
does not protect your machine from code you don't trust. If you need that, use a virtual machine.

It also doesn't help if your services call each other through hard-coded host ports from outside the den, or if all
copies must share one database.

## Why I built this

I run several coding agents on the same repositories, and each of them needs the whole stack: web app, workers, database.
I wanted to give every one its own without keeping a second set of compose files. The first version was a pile of shell
scripts. Most of what it taught me came from WSL crashing with dens running, and that is why getting a stack back after a
crash has more tests here than anything else.

## Documentation

- [Git worktrees and Docker Compose](docs/worktrees.md)
- [Coding agents](docs/agents.md)
- [Configuration: stackden.toml](docs/configuration.md)
- [WSL2](docs/wsl.md)
- [Troubleshooting](docs/troubleshooting.md)
- [How it works](docs/how-it-works.md)

MIT license. Bug reports are welcome; please include the output of `stackden doctor`.
