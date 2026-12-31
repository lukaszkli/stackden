# Changelog

## 0.1.1

- Commands, messages and docs now speak of volumes, not only of databases: every stack has its own, and they survive until
  you delete them.

## 0.1.0

First public release, for Docker Engine on Linux and WSL2, on amd64 and arm64.

- `stackden up` gives a project, a git worktree or a copy its own Docker daemon, ports and volumes (databases etc.).
- `stackden use` and the dashboard switch which one has the original ports on localhost.
- `stackden up --from` starts a second version with a copy of the first one's volumes.
- `stackden agent install` teaches Claude Code, Codex and other agents to work in the right den.
