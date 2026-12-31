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
visible. The user inside has your uid, so new files belong to you.

## Data

Each den has two volumes: `stackden-NAME-data` for its Docker daemon (images, containers, databases) and
`stackden-NAME-home` for logins, caches and shell history. Removing or upgrading a den replaces only the container. The
volumes carry the project's path in a label, and stackden refuses to attach them to another directory unless you say
`--adopt`.

## Ports

Docker publishes ports when a container is created, but the ports of a stack are only known later. That is why
stackden does not publish anything on the den. The dashboard asks each den every two seconds which ports are open, listens
on `127.0.0.1` and `::1`, and passes connections on. Services that only listen on localhost inside the den are reachable,
too. UDP is not forwarded.

## Network

Dens share a network on which they cannot reach each other. Containers in a den use your machine's DNS settings; without
extra care, Docker would switch them to 8.8.8.8 and names from a VPN would not resolve.

## Shutdown

On stop, the den's Docker daemon stops its containers with their own grace periods and has 75 seconds for that. This is
below the 90 seconds systemd gives Docker when the machine shuts down.

## The dashboard and other web pages

Any page in your browser can send requests to localhost. The dashboard checks the `Host` and `Origin` headers of every
request, so other pages can neither read it nor use its buttons. It runs without Linux capabilities except the one for ports
below 1024, but it can use your Docker socket, which it needs to start and stop dens.
