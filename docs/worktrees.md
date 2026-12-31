# Git worktrees and Docker Compose

`git worktree` gives you a second checkout of a repository. Docker Compose does not play along: the second stack fails
with `Bind for 0.0.0.0:3000 failed: port is already allocated`, or, with a fixed `name:` in the compose file, replaces the
containers of the first one.

With stackden each worktree gets its own den, so both stacks run unchanged:

```
cd ~/shop
stackden up
git worktree add ../shop-login -b login
cd ../shop-login
stackden up
```

## Start with a copy of the data

```
stackden up --from shop
```

This copies the volumes (databases etc.), images and build cache of den `shop` into the new one. After that they are
independent. The source must be stopped during the copy; if it is running, add `--pause-source` and stackden stops it,
copies, and starts it again with the same containers, also when you cancel. Commands that run in the source den at that
moment are cut off. If one of them is a background job, stackden refuses and names it. Several worktrees can start from the
same den at once; the copies are made one after the other.

The copied images contain the code of the source's branch. The first `stackden up` therefore builds them again, with
`docker compose up -d --build`; what did not change comes from the build cache. If your `stackden.toml` has its own `up`
command, stackden runs that one as it is and reminds you.

The volumes keep their names, although Compose would name them after the new directory. [How it
works](how-it-works.md#data) explains how.

`--from` only works for a new den. To replace the data of an existing one, delete it first with
`stackden rm --purge shop-login`.

## Files git does not carry over

A new worktree has no `.env`. stackden copies the one next to the compose file from the main checkout, unless the worktree
already has one. List other ignored files in [`stackden.toml`](configuration.md):

```toml
copy = ["config/local.yaml", "certs"]
```

Symbolic links are copied as links. One that leads out of the project does not work in a den, which sees the project only.

## Use the original ports

The first den gets the original port numbers. Every den also has fixed numbers of its own between 21001 and 21999. To move
the original ones to another den:

```
stackden use          # to the den of this directory
stackden use shop     # to den "shop"
```

Existing connections to the old owner are closed. If another program on your machine has a port, `stackden status`
says so and the other address keeps working.

## Clean up

```
stackden rm --purge shop-login
git worktree remove ../shop-login
```

Without `--purge` the volumes stay, and `stackden ls` keeps listing them.

If you rename the main repository, run `git worktree repair PATH...` in it, as git needs that anyway. The next `stackden up`
in each worktree adapts its den.

Run `git worktree` commands on the host. A den only sees its own worktree, so `git worktree list` in there calls all
others "prunable", and `git worktree prune` would make git forget them.
