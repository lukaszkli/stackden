# stackden

**Give every coding agent its own copy of your whole stack.**

One agent builds the login page. A second one reviews a pull request. A third one chases a bug in the checkout. They work on
the same project at the same moment, and each of them has the complete app running: web server, workers, database.

## The problem

Your project runs on localhost, and there is only one localhost.

- **Ports.** Start the project a second time and you get `Bind for 0.0.0.0:3000 failed: port is already allocated`. So the
  second agent waits, or stops the first one's containers to get its own running.
- **Changing the port doesn't really help.** The login redirect, the CORS settings and the frontend's API address still say
  3000. You end up maintaining a second configuration, and sooner or later it lands in a commit.
- **One database for everybody.** One agent runs a migration, and another one's tests fail for no reason it can see.
- **You lose track.** Is the page you are looking at from the branch you think it is?

## With stackden

Every copy of the project gets its own **den**: a container with a Docker daemon of its own. Inside, port 3000 is free, the
database is private and your compose file runs exactly as it is. You sit in front of one browser and switch between them:

```
$ stackden ls
DEN              STATE     SERVICES    MEMORY   BRANCH            DIRECTORY
shop *           running   2 of 2 up   100 MB   main              /home/me/shop
shop-login       running   2 of 2 up   100 MB   login             /home/me/shop-login
shop-review      running   2 of 2 up   100 MB   review-checkout   /home/me/shop-review

$ stackden use shop-review
shop-review  running  branch review-checkout  /home/me/shop-review

SERVICE   STATE     OPEN ON THIS MACHINE    PORT IN THE DEN
db        healthy   localhost:5432          5432
web       running   http://localhost:3000   3000
```

Now `localhost:3000` shows the reviewer's version. One more command, or one click in the dashboard, and it shows yours again.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="The dashboard: three dens of one project with their services, states and addresses" src="docs/dashboard-light.png">
</picture>

## When it comes in handy

- **Several agents at once.** Give each one a git worktree and a den. They start, stop, rebuild and migrate whatever they
  like without noticing each other.
- **Reviewing while you work.** Open a colleague's branch, or an agent's, as a running app. Your own stack stays up.
- **Trying something risky.** `stackden up --from shop` starts with a copy of your database. If the migration goes wrong,
  throw the den away. The original never knew.
- **Several projects a day.** They all want ports 3000 and 5432. They can all have them.
- **Picking up where you left off.** Stop a den and its memory is free. Start it next week and the data is still there.

## Ready for agents

```
stackden agent install
```

You don't have to explain any of this to your agent, or paste rules into every project. After this one command:

- **It knows where it is.** Every Claude Code session and subagent starts with the name of its den, the state of the services
  and the URLs that work right now, so the link it gives you opens the right app.
- **It is kept from starting the stack in the wrong place.** A `docker compose up` aimed at your host is stopped before it
  runs, and the agent gets the correct command back.
- **It gets answers it can use.** Every error names the next command to try. There is `--json`, there are fixed exit codes, and
  output stays short unless something fails.
- **Long builds and test runs survive.** `stackden job start test npm test` keeps going when the session ends, and keeps its
  log and exit code.

Claude Code gets a plugin. Codex, Gemini CLI and other agents that read `~/.agents/skills` get a skill.
[More about agents](docs/agents.md).

## Get started

You need Linux or WSL2 with [Docker Engine](https://docs.docker.com/engine/install/).

```
curl -fsSL https://raw.githubusercontent.com/lukaszkli/stackden/main/install.sh | sh
stackden doctor
```

Then, in any project with a compose file:

```
cd ~/shop
stackden up
```

That is all. No config file, nothing to add to the repository. For a second copy with the same data:

```
git worktree add ../shop-login -b login
cd ../shop-login
stackden up --from shop --pause-source
```

`--pause-source` stops the first den for the few seconds the copy takes.

## Everyday use

```
stackden exec docker compose logs web         # any command, in the directory you are in
stackden exec 'npm run migrate && npm test'
stackden status                               # what runs, on which URLs, what is broken
stackden stop                                 # free the memory, keep everything
stackden rm                                   # remove the den, keep its databases
```

You keep editing files and using git as always. The project has the same path inside, so error messages and stack traces
point at real files. After a crash or a reboot, `stackden up` brings everything back. `stackden help` lists all commands.

## What it costs

Measured on WSL2 with Docker 28: a new den is ready in 1.3 seconds and uses about 52 MB of memory before your containers.
The den image takes 750 MB on disk, once. Each den keeps its own copy of your project's images; those your Docker already has
are copied, not downloaded.

## Good to know

- A den is a privileged container. It keeps projects out of each other's way. It is not a sandbox for code you don't trust.
- Docker Desktop and macOS are not supported yet.

## Why I built this

I run several coding agents on the same repositories, and each of them needs the whole stack: web app, workers, database.
I wanted to give every one its own without keeping a second set of compose files. The first version was a pile of shell
scripts. Most of what it taught me came from WSL crashing with dens running, and that is why getting a stack back after a
crash has more tests here than anything else.

## Documentation

- [Coding agents](docs/agents.md)
- [Git worktrees and Docker Compose](docs/worktrees.md)
- [Configuration: stackden.toml](docs/configuration.md)
- [WSL2](docs/wsl.md)
- [Troubleshooting](docs/troubleshooting.md)
- [How it works](docs/how-it-works.md)

MIT license. Bug reports are welcome; please include the output of `stackden doctor`.
