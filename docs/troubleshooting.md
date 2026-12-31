# Troubleshooting

Start with `stackden doctor` for the machine and `stackden status` for a project. Both name the next step.

## port is already allocated

Two stacks on the same Docker daemon want the same port. Bring them up with `stackden up`, each in its own directory. If
the message comes from inside a den, two services of the same stack publish the same port.

## address already in use for port 53

In a den, port 53 belongs to the relay that gives containers your machine's DNS. Publish another number, for example
`5353:53`.

## Port 3000 is used by another program on this machine

`stackden status` prints this when something outside of stackden has the port. `ss -ltnp 'sport = :3000'` shows which
program it is. Often it is a stack that still runs on the host. Until the port is free, use the other address from
`stackden status`.

## too many open files, or: failed to create fsnotify watcher

Linux allows each user a small number of file watchers, and every Docker daemon needs some. `stackden doctor` prints the
command that raises the limit.

## The den does not start

`stackden logs` without a service name shows the den's own log, with the last messages of its Docker daemon.

## pull access denied, or: toomanyrequests

Each den has its own Docker login. Log in once per den; the login is kept in its home directory:

```
stackden exec docker login registry.example.com
```

Images that the host's Docker already has are copied to the den, so `docker pull` on the host helps as well.

## no such file or directory, although the file is there

A den sees the project's repository and nothing else of your home directory. Move the file into the project, or pass it
through stdin: `stackden exec 'cat > /tmp/dump.sql' < ~/dump.sql`.

## I moved the project

Containers and volumes belong to the old path. In the new place:

```
stackden up --name shop --adopt
```

The den moves along with its databases, also if the directory has another name now.

## this dashboard belongs to another user of this machine

The dashboard answers root, the user who started it and users who have a den. Create one with `stackden up`, or list yours
with `stackden ls`, which works without the dashboard.

## git push does not work in the den

Your SSH keys and git credentials stay on the host. Run git there; it is the same checkout.

## Remove everything

```
stackden ls                              # lists all dens and kept data
stackden rm --purge NAME...
stackden dash stop
docker network rm stackden
docker volume rm stackden-dash
stackden agent uninstall
rm ~/.local/bin/stackden
```
