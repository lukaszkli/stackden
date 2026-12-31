# You are inside a stackden den

This container has its own Docker daemon and belongs to one project. The project directory is mounted at the
same path as on the user's machine.

- Use `docker` and `docker compose` directly. Nothing here can collide with the user's other projects.
- `stackden status` shows the services and the URLs that work on the user's machine. Give the user those URLs;
  a port number in here can differ from the one on their machine.
- `stackden job start NAME CMD` runs something long in the background.
- You may install tools with `sudo apt-get update && sudo apt-get install -y NAME`. They are lost when the den is
  recreated, so add the ones the project needs to `setup` in its `stackden.toml`.
- `docker compose down -v` deletes the databases. Ask the user first.
- Leave `git worktree prune`, `remove` and `repair` to the host. Other worktrees are not mounted here, so git takes them
  for deleted.
