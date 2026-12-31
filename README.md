# stackden

**Every project and every branch gets its own localhost.**

![Animation: three agents want port 3000, only one gets it. With stackden all three run, and "stackden use" switches which one localhost:3000 shows.](docs/demo.gif)

One agent builds a new checkout for your shop. Another one reviews a pull request in the same shop. A third one fixes a bug
in your blog. All three need a web server on port 3000 and a database on 5432, and all three have them, at the same time.
Nobody waits, nobody changes a port, and nobody touches anyone else's data. You choose which one you see in your browser.

## The problem

There is only one localhost, and everything you work on wants it.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/problem-dark.svg">
  <img alt="Two versions of a shop and a blog all want ports 3000 and 5432 on the same localhost. Only the first one gets them." src="docs/problem-light.svg">
</picture>

**Different projects want the same ports.** The shop, the blog and the admin panel all start on 3000, with Postgres on 5432.
To work on one, you stop another.

**So do different versions of the same project.** An agent is busy with a feature and you want to look at a pull request. The
second copy answers with `Bind for 0.0.0.0:3000 failed: port is already allocated`.

**Other ports only move the trouble.** The login redirect, the CORS settings and the frontend's API address still say 3000. Now
you maintain a second configuration, until it slips into a commit.

**A shared database breaks things from a distance.** One agent runs a migration, and another one's tests start to fail for no
reason it can see.

With one project at a time, this is a nuisance. With several agents, it decides how many of them can work at once.

## With stackden

Each copy of each project gets a **den**: a container with a Docker daemon of its own. In there port 3000 is free, and your
compose file runs exactly as it is.

Every stack has its own volumes (databases, uploads etc.), independent of all the others. They survive a stop, a crash, a
reboot and even `stackden rm`, and stay until you delete them with `stackden rm --purge` or `docker compose down -v`.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dens-dark.svg">
  <img alt="Each copy runs in its own den with its own ports 3000 and 5432. localhost:3000 leads to the den you choose, the others stay reachable at their own addresses." src="docs/dens-light.svg">
</picture>

In the terminal it looks like this, here with one project in three versions:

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

Now `localhost:3000` shows the reviewer's version. One more command and it shows yours again. The others keep running the whole
time, each at an address of its own.

### Or do it in the browser

Open **http://localhost:21000**. The dashboard lists all your dens with links to every service. "Use original ports" moves 3000,
5432 and the rest to another den with one click. You can also start and stop dens there and read logs. It starts together with
your first den; `stackden dash` prints its address.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="The dashboard: three dens of one project with their services, states and addresses" src="docs/dashboard-light.png">
</picture>

## When it comes in handy

- **Several projects side by side.** Shop, blog and admin panel stay up together, each on the ports it was written for.
- **Several versions of one project.** One git worktree and one den per branch. Agents start, stop, rebuild and migrate
  without noticing each other.
- **Reviews that don't interrupt you.** Open a pull request as a running app while your own work stays where it is.
- **Risky ideas.** `stackden up --from shop` starts with a copy of all volumes, databases included. If the migration
  goes wrong, throw the den away. The original never knew.
- **Coming back later.** Stop a den and its memory is free. Start it next week and its volumes are still there.

## Ready for agents

```
stackden agent install
```

You don't have to explain any of this to your agent, or paste rules into every project. After this one command:

- **It knows where it is.** Every Claude Code session and subagent starts with the name of its den, the state of the services
  and the URLs that work right now, so the link it gives you opens the right app.
- **It is kept from starting the stack in the wrong place.** A `docker compose up` aimed at your host is stopped before it
  runs, and the agent gets the correct command back.
- **It gets answers it can use.** Errors name the next command to try. There is `--json`, there are fixed exit codes, and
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
stackden exec docker compose up -d --build    # after changing code that is built into an image
stackden status                               # what runs, on which URLs, what is broken
stackden stop                                 # free the memory, keep everything
stackden rm                                   # remove the den, keep its volumes
```

You keep editing files and using git as always. The project has the same path inside, so error messages and stack traces
point at real files. After a crash or a reboot, `stackden up` brings everything back. If you rename or move the project, it
takes the den along. `stackden help` lists all commands.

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
