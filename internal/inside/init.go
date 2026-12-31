// Package inside is the part of stackden that runs in a den: it starts the
// den's Docker daemon, reports what is running and forwards ports.
package inside

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/engine"
)

const (
	dataRoot   = "/var/lib/docker"
	copyMarker = dataRoot + "/.stackden-copy-in-progress"
	runDir     = "/run/stackden"
	dockerdLog = "/var/log/dockerd.log"
	home       = "/home/dev"
)

func logf(format string, args ...any) { fmt.Printf("stackden: "+format+"\n", args...) }

// Init is the main process of a den. It returns the container's exit code.
func Init() int {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	if _, err := os.Stat(copyMarker); err == nil {
		logf("this den's data is an incomplete copy; remove it with: stackden rm %s --purge", os.Getenv(api.EnvName))
		return 1
	}
	if err := prepare(); err != nil {
		logf("%v", err)
		return 1
	}
	dns, err := serveDNS()
	if err != nil {
		logf("warning: no DNS relay: %v", err)
	} else {
		defer dns()
	}

	list, err := openStacks(dataRoot, os.Getenv(api.EnvDir))
	if err != nil {
		logf("cannot prepare the data for %s: %v", os.Getenv(api.EnvDir), err)
		return 1
	}
	if raw, err := json.Marshal(list.Earlier); err == nil {
		_ = os.WriteFile(earlierFile, raw, 0o644)
	}

	dockerd, err := startDockerd()
	if err != nil {
		logf("cannot start dockerd: %v", err)
		return 1
	}
	exited := make(chan error, 1)
	go func() { exited <- dockerd.Wait() }()

	ready := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { ready <- waitDocker(ctx, 90*time.Second) }()

	for {
		select {
		case <-stop:
			// dockerd stops the containers itself and honours each one's own grace
			// period. Stopping them one by one from here would mark them as stopped by
			// hand, and `restart: unless-stopped` services would stay down next time.
			logf("shutting down")
			_ = dockerd.Process.Signal(syscall.SIGTERM)
			<-exited
			return 0
		case err := <-exited:
			logf("dockerd exited: %v; its last messages:\n%s", err, tailFile(dockerdLog, 12))
			return 1
		case err := <-ready:
			if err != nil {
				logf("%v; last messages of dockerd:\n%s", err, tailFile(dockerdLog, 12))
				_ = dockerd.Process.Signal(syscall.SIGTERM)
				<-exited
				return 1
			}
			e := engine.New("/var/run/docker.sock")
			go list.watch(ctx, e, dataRoot)
			if err := serveAPI(e); err != nil {
				logf("cannot serve the den API: %v", err)
				return 1
			}
			logf("%s", api.ReadyLine)
			ready = nil
		case <-time.After(10 * time.Minute):
			tidy()
		}
	}
}

// prepare brings the container's file system into a known state. /run belongs to
// the container's own layer, so files of the previous boot are still there.
func prepare() error {
	for _, pattern := range []string{"/run/docker*.pid", "/run/docker/containerd/*.pid", runDir + "/exec/*", urlsFile} {
		files, _ := filepath.Glob(pattern)
		for _, f := range files {
			_ = os.Remove(f)
		}
	}
	if err := os.MkdirAll(runDir+"/exec", 0o755); err != nil {
		return err
	}
	if err := os.Chmod(runDir+"/exec", 0o777|os.ModeSticky); err != nil {
		return err
	}
	if err := os.WriteFile(runDir+"/boot", []byte(strconv.FormatInt(time.Now().UnixNano(), 36)), 0o644); err != nil {
		return err
	}
	if err := delegateCgroups(); err != nil {
		return err
	}
	if err := matchUser(); err != nil {
		return err
	}
	if err := os.MkdirAll("/var/lib/stackden", 0o755); err != nil {
		return err
	}
	if err := writeGitConfig(); err != nil {
		return err
	}
	linkGPU()
	return nil
}

// delegateCgroups lets the inner daemon set limits on its containers. Controllers
// can only be enabled while the root group is empty, and any `docker exec` lands
// in the root group first, so this has to be repeated until it works.
func delegateCgroups() error {
	const root = "/sys/fs/cgroup"
	raw, err := os.ReadFile(root + "/cgroup.controllers")
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("stackden needs cgroup v2 on the host")
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root+"/init", 0o755); err != nil {
		return fmt.Errorf("cannot create a cgroup (is the container privileged?): %w", err)
	}
	enable := "+" + strings.Join(strings.Fields(string(raw)), " +")
	for range 400 {
		procs, _ := os.ReadFile(root + "/cgroup.procs")
		for _, pid := range strings.Fields(string(procs)) {
			_ = os.WriteFile(root+"/init/cgroup.procs", []byte(pid), 0o644)
		}
		if err = os.WriteFile(root+"/cgroup.subtree_control", []byte(enable), 0o644); err == nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("cannot enable cgroup controllers: %w", err)
}

// matchUser gives the den's user the uid and gid of the person on the host, so
// files in the project have one owner on both sides.
func matchUser() error {
	uid, gid := os.Getenv("STACKDEN_UID"), os.Getenv("STACKDEN_GID")
	u, err := user.Lookup("dev")
	if err != nil {
		return err
	}
	run := func(args ...string) error {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %s", args[0], out)
		}
		return nil
	}
	if uid != "" && u.Uid != uid {
		// usermod gives all files in the user's home to the new uid. When the host's
		// user is called dev as well, the project is mounted below /home/dev, and its
		// files must keep their owners. So the home is hidden from usermod.
		if err := run("usermod", "--home", "/nonexistent", "dev"); err != nil {
			return err
		}
		if err := run("usermod", "--non-unique", "--uid", uid, "dev"); err != nil {
			return err
		}
	}
	if gid != "" && u.Gid != gid {
		if err := run("groupmod", "--non-unique", "--gid", gid, "dev"); err != nil {
			return err
		}
	}
	if u, err = user.Lookup("dev"); err != nil {
		return err
	}
	if u.HomeDir != home {
		if err := run("usermod", "--home", home, "dev"); err != nil {
			return err
		}
	}
	st, err := os.Stat(home)
	if err != nil {
		return err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && (fmt.Sprint(sys.Uid) != u.Uid || fmt.Sprint(sys.Gid) != u.Gid) {
		// A second view of the home volume, which does not include what is mounted
		// below it.
		const view = runDir + "/home"
		if err := os.MkdirAll(view, 0o700); err != nil {
			return err
		}
		if err := syscall.Mount(home, view, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("mount %s: %w", view, err)
		}
		defer func() { _ = syscall.Unmount(view, syscall.MNT_DETACH) }()
		return run("chown", "--recursive", "--no-dereference", u.Uid+":"+u.Gid, view)
	}
	return nil
}

func writeGitConfig() error {
	// A den does not see the other worktrees of a repository. Without the gc
	// setting, git inside could one day forget them.
	cfg := "[safe]\n\tdirectory = *\n[gc]\n\tworktreePruneExpire = never\n"
	name, email := os.Getenv("STACKDEN_GIT_NAME"), os.Getenv("STACKDEN_GIT_EMAIL")
	if name != "" && email != "" {
		cfg += fmt.Sprintf("[user]\n\tname = %s\n\temail = %s\n", strconv.Quote(name), strconv.Quote(email))
	}
	return os.WriteFile("/etc/gitconfig", []byte(cfg), 0o644)
}

// linkGPU makes the driver libraries that WSL provides visible to the linker.
func linkGPU() {
	const lib = "/usr/lib/wsl/lib"
	if _, err := os.Stat(lib); err != nil {
		return
	}
	_ = os.WriteFile("/etc/ld.so.conf.d/stackden-wsl.conf", []byte(lib+"\n"), 0o644)
	_ = exec.Command("ldconfig").Run()
	_ = os.Symlink(lib+"/nvidia-smi", "/usr/local/bin/nvidia-smi")
}

func startDockerd() (*exec.Cmd, error) {
	_ = os.Rename(dockerdLog, dockerdLog+".1")
	f, err := os.Create(dockerdLog)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cmd := exec.Command("dockerd")
	cmd.Stdout, cmd.Stderr = f, f
	return cmd, cmd.Start()
}

func waitDocker(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	e := engine.New("/var/run/docker.sock")
	for {
		if e.Ping(ctx) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("dockerd was not ready after %s", limit)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func tailFile(path string, n int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
