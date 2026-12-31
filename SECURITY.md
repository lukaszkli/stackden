# Security

Please report vulnerabilities through
[GitHub's private reporting](https://github.com/lukaszkli/stackden/security/advisories/new), not in an issue.

## What counts

Dens are privileged containers. Code in a den can take over the machine if it tries to, and that is a known limit, not a
vulnerability. These are:

- a web page, or a user of the machine who has no den and no root access, controlling the dashboard or reading from it
- a repository running commands through `stackden.toml` without approval
- one den, or a container in it, reaching another den
- ports that listen on more than localhost
- stackden changing or deleting Docker resources it did not create
