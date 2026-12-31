# Coding agents

```
stackden agent install      # also after an update of stackden
stackden agent status
stackden agent uninstall
```

Nothing is written to your projects.

## Claude Code

`agent install` adds a local plugin with three hooks and a skill. It is active in new sessions.

| Hook | What it does |
|:--|:--|
| `SessionStart`, `SubagentStart` | Tells the agent the den's name, the state of its services and their current URLs. Silent in projects without a den. |
| `PreToolUse` on Bash | Stops `docker compose` commands that would start a second, empty stack on the host, and says how to run it in the den. |

The check reads the shell command, including `cd`, `pushd`, `sudo` and `bash -c`. If it cannot tell what a command does, it lets it
pass. It only acts in projects that have a den, or in worktrees whose main checkout has one. To run Compose on the host on
purpose, put `STACKDEN_GUARD=off` in front of the command.

To see what an agent is told, run this in your project:

```
echo "{\"cwd\":\"$PWD\",\"hook_event_name\":\"SessionStart\"}" | stackden hook context
```

## Codex, Gemini CLI, Cursor and others

`agent install` also writes the skill to `~/.agents/skills/stackden-docker-stacks`. Agents that read this directory load
it when they work with Docker. They get no automatic facts and no check, so it helps to add a line to your own global
instructions: "If `stackden status` finds a den, run Docker commands through `stackden exec`."

## Permissions

`stackden exec` runs any command in a privileged container, with your project mounted. A blanket allow rule such as
`Bash(stackden exec *)` therefore gives an agent about as much power as an allow rule for `Bash(*)`. Allow the commands
you mean, for example `Bash(stackden exec docker compose ps)` and `Bash(stackden status *)`.

## For scripts

- `status`, `ls`, `up` and `job ls` accept `--json`.
- Without a terminal, `up` prints command output only when something fails.
- Exit codes: 0 success, 2 wrong usage, 3 no den for this directory, 4 den not running, 1 anything else. `exec` and
  `job wait` return the code of the command they ran. `job wait` adds 124 when the time is up and 125 when there is no such
  job or the den stopped before the job was done.
- After Ctrl-C or another signal, the exit code is never 0, so `stackden exec ... && next` stops. It is 130 for Ctrl-C and 143
  for SIGTERM, unless the command itself ended with another code.
- Errors go to stderr with a line `try: ...` that names the next step.
