# How it works

```
host
├── stackden            the command you run
├── stackden-dash       container: dashboard, and the owner of the localhost ports
├── stackden-shop       container: den of ~/shop
│   ├── dockerd         a Docker daemon of its own
│   │   ├── web         port 3000
│   │   └── db          port 5432
│   └── stackden        starts dockerd, reports state, forwards ports
└── stackden-shop-login container: den of ~/shop-login, same content
```

One Go binary does all of this. The den image is Ubuntu with Docker, git, Node.js and Python, and contains the same
binary.

## Files

The project directory is mounted at its own path, so relative and absolute bind mounts in compose files work. A linked
git worktree also gets the `.git` directory it shares with the main checkout. Nothing else of your home directory is
visible, even if the home directory is a git repository itself. The user inside has your uid, so new files belong to you.

## Which den a directory uses

Commands use the den of the directory you are in, or of the closest one above it. If there is none, `stackden up` makes one
for the closest directory with a compose file or a `stackden.toml`, up to the root of the git repository. A folder that only
holds the compose file of a project above it belongs to that project.

A project inside another one that has a den uses that den, and `stackden up` says so. `stackden up --name api` gives it one
of its own. A linked worktree never uses the den of the main checkout.

## Data

On your machine, each den has two volumes. `stackden-NAME-data` belongs to its Docker daemon and holds images, containers and
the volumes of your stack (databases etc.), apart from those of every other stack. `stackden-NAME-home` holds logins, caches
and shell history. Both survive when you stop, upgrade or remove the den; `stackden rm --purge` deletes them.

A den belongs to a directory, not to a path. stackden notes the directory's inode number and the time it was made. If you
rename the project, its den comes along, and another project that you put at the old path does not get its volumes. Where
the file system does not record that time, as on Windows drives in WSL, stackden goes by the path. For a folder of a git
repository, its place in the repository counts as well, because git deletes such folders and makes them again when you
switch branches.

Compose names volumes after its project, which usually has the name of the directory. A copy or a renamed project
is in another directory and still has to find its volumes. So each den keeps a list of the stacks that ran in it, next to
their data, and `docker compose` in the den gives every stack the name it had before. A name from `-p`, from the environment
of the command or from the compose file always wins. `stackden exec docker compose ls --all` shows the names.

Containers remember the directory they were made for. After a copy or a move they do not start on their own any more. The next
`stackden up` replaces the ones of your stack. Containers from a plain `docker run` stay stopped until you start them.

An upgrade sets the old container aside until the new one works, and brings it back if it does not. Commands that change
the same den wait for each other.

## Ports

Docker publishes ports when a container is created, but the ports of a stack are only known later. That is why
stackden does not publish anything on the den. The dashboard asks each den every two seconds which ports are open, listens
on `127.0.0.1` and `::1`, and passes connections on. Services that only listen on localhost inside the den are reachable,
too. When a service goes away, its port stays open for ten more seconds, so a restart does not cost it its address.

UDP is not forwarded. Neither are ports from 32768 up, unless a container publishes them: Linux uses these numbers for
outgoing connections.

## Network

Dens share a network on which they cannot reach each other. Containers in a den use your machine's DNS settings; without
extra care, Docker would switch them to 8.8.8.8 and names from a VPN would not resolve.

## Shutdown

On stop, the den's Docker daemon stops its containers with their own grace periods and has 75 seconds for that. This is
below the 90 seconds systemd gives Docker when the machine shuts down.

## Who can use the dashboard

Any page in your browser can send requests to localhost. The dashboard checks the `Host` and `Origin` headers of every
request, so other pages can neither read it nor use its buttons.

Other users and services on the machine can connect to localhost as well. The kernel lists each local connection with the
user who owns it, so the dashboard answers root, the user who started it and users who have a den, and refuses everybody
else. This covers the dashboard only: the ports of your stacks are open to all local users, like any port that Docker
publishes on localhost.

The dashboard runs without Linux capabilities except the one for ports below 1024, but it can use your Docker socket, which
it needs to start and stop dens.
