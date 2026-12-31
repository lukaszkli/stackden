# Configuration

stackden works without configuration, and `COMPOSE_FILE` in the project's `.env` counts. If a project needs more than
`docker compose up -d`, put a `stackden.toml` next to its compose file. Every key is optional.

```toml
# Brings the stack up. Default: docker compose up -d
up = "docker compose -f compose.yaml -f compose.dev.yaml up -d && npm run seed"

# Runs once in every new den, in the project directory, as a user with passwordless sudo.
setup = [
  "sudo apt-get update && sudo apt-get install -y postgresql-client",
  "npm ci",
]

# Git-ignored files or directories that a new worktree gets from the main checkout.
# The .env next to the compose file is always copied.
copy = ["config/local.yaml"]

# Memory limit for the den with everything in it. Default: none
memory = "8g"

# Access to an NVIDIA GPU, on WSL2 or with the NVIDIA Container Toolkit.
gpu = true

# Another image for the den. Build it FROM ghcr.io/lukaszkli/stackden:VERSION.
image = "registry.example.com/team/den:3"
```

An unknown key is an error, so a typo does not go unnoticed.

## Approval

`up`, `setup` and `image` run code. Because the file comes with the repository, stackden asks before it uses them for the
first time and again after every change to the file. Without a terminal it refuses; `stackden trust` shows and
approves the commands. An approval covers all worktrees of the repository, and each branch can have an approved version
of its own.

The question is asked on the host. `stackden up` inside a den runs the file as it is, because whoever is in there can run
anything in that den already.

## When changes take effect

`up` and `copy` apply to the next `stackden up`. For `memory`, `gpu` and `image`, run `stackden upgrade`, which
recreates the den and keeps its data. If the new den does not start, the old one comes back. `setup` runs again when the
file changes or the den is recreated.

## Browsers for tests

The image has no browser. For Playwright:

```toml
setup = ["npx playwright install --with-deps chromium"]
```

Downloaded browsers are kept in the den's home directory. The system packages are installed again when the den is
recreated.

## Environment variables

| Variable | Meaning |
|:--|:--|
| `STACKDEN_PORT` | Port of the dashboard, 21000 by default. Read when the dashboard starts. |
| `STACKDEN_IMAGE` | Image for all dens, instead of the one that belongs to your stackden version. |
| `STACKDEN_GUARD=off` | In front of a Compose command: let an agent run it on the host. |
