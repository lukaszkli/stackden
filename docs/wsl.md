# WSL2

stackden is developed on WSL2 with Docker Engine installed inside the distribution. Docker Desktop is not supported,
because its daemon lives in another virtual machine.

## The stack is gone after a crash or restart

After `wsl --shutdown` or a crash, Docker starts the dens again, and each den starts the containers that have a restart
policy. For the rest run `stackden up`. To have a service come back on its own, add this to it in the compose file:

```yaml
restart: unless-stopped
```

Plain docker-in-docker setups often get stuck at this point with `failed to start daemon, ensure docker is not running or
delete /var/run/docker.pid`: the crash left a pid file, and the process id in it belongs to another program now. A den
clears such files every time it starts.

## The Windows drive fills up

The Linux disk is a file on your Windows drive that grows but never shrinks by itself. When the Windows drive is full, WSL
stops with I/O errors. `stackden up`, `stackden doctor` and the dashboard warn when it gets below 10 GB.

To free space, first inside Linux:

```
stackden ls --size        # which den takes how much
stackden gc --all         # untagged images, build cache
stackden rm --purge NAME  # a den you no longer need, with its databases
```

The file on the Windows side stays as large as it was until you compact it. Run `sudo fstrim -a` in Linux, then in a
Windows terminal started as administrator (the first command stops everything that runs in WSL):

```
wsl --shutdown
diskpart
select vdisk file="C:\path\to\ext4.vhdx"
compact vdisk
```

Microsoft documents [where to find the file](https://learn.microsoft.com/en-us/windows/wsl/disk-space) and
[`compact vdisk`](https://learn.microsoft.com/en-us/windows-server/administration/windows-commands/compact-vdisk).

Dens also turn off core dumps for their containers, because WSL writes those to the Windows drive.

## Open a page from Windows

`localhost` addresses work in Windows browsers with WSL's default settings.
