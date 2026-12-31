package inside

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lukaszkli/stackden/internal/api"
)

// The marker sits in the container's own layer on purpose: tools installed by
// setup live there too, so a recreated den runs setup again.
const setupMarker = "/var/lib/stackden/setup"

// Setup runs the project's setup commands once per container and list of
// commands. Two callers at the same time are fine, the second one waits.
func Setup(key, asUser string, commands []string) error {
	lock, err := os.OpenFile("/var/lib/stackden/setup.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if done, err := os.ReadFile(setupMarker); err == nil && string(done) == key {
		return nil
	}
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "setup: %s\n", c)
		cmd := exec.Command("sudo", "--preserve-env", "--set-home", "--user", asUser, "bash", "-c", c)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("setup command failed (%v): %s", err, c)
		}
	}
	return os.WriteFile(setupMarker, []byte(key), 0o644)
}

// Copy fills /dst with /src. The marker makes a den refuse data from a copy that
// was interrupted.
func Copy(src, dst string) error {
	if err := checkSpace(src, dst); err != nil {
		return err
	}
	marker := filepath.Join(dst, filepath.Base(copyMarker))
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("cp", "--archive", src+"/.", dst+"/").CombinedOutput(); err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%v: %s", err, first)
	}
	if err := disableAutostart(dst); err != nil {
		return err
	}
	return os.Remove(marker)
}

// Stacks lists the Compose projects and volumes in the data of a Docker daemon that
// may not be running.
func Stacks(root string) (api.Stacks, error) {
	var out api.Stacks
	files, _ := filepath.Glob(filepath.Join(root, "containers", "*", "config.v2.json"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue // the daemon runs and has just removed it
		}
		var cfg struct {
			Config struct{ Labels map[string]string }
		}
		if err == nil {
			err = json.Unmarshal(raw, &cfg)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", f, err)
		}
		if p := cfg.Config.Labels["com.docker.compose.project"]; p != "" && !slices.Contains(out.Projects, p) {
			out.Projects = append(out.Projects, p)
		}
	}
	volumes, _ := filepath.Glob(filepath.Join(root, "volumes", "*", "_data"))
	for _, v := range volumes {
		out.Volumes = append(out.Volumes, filepath.Base(filepath.Dir(v)))
	}
	return out, nil
}

// checkSpace refuses a copy that would fill the disk, which all other containers
// of the machine share.
func checkSpace(src, dst string) error {
	const reserve = 1 << 30
	out, err := exec.Command("du", "--summarize", "--one-file-system", "--block-size=1", src).Output()
	if err != nil {
		return fmt.Errorf("cannot measure the data: %w", err)
	}
	text, _, _ := strings.Cut(string(out), "\t")
	need, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dst, &st); err != nil {
		return err
	}
	if free := st.Bavail * uint64(st.Bsize); need+reserve > free {
		return fmt.Errorf("not enough disk space: the data takes %d MB and %d MB are free", need>>20, free>>20)
	}
	return nil
}

// disableAutostart keeps copied containers from starting on their own, because
// they still point at the original project directory. Compose recognises its
// containers by a hash of their settings. Without it, `docker compose up` replaces
// every one of them, with the new directory and the restart policy from the
// compose file, and keeps their volumes.
func disableAutostart(root string) error {
	if err := rewrite(root, "hostconfig.json", func(cfg object) error {
		cfg["RestartPolicy"] = json.RawMessage(`{"Name":"no","MaximumRetryCount":0}`)
		return nil
	}); err != nil {
		return err
	}
	return rewrite(root, "config.v2.json", func(cfg object) error {
		var config, labels object
		if json.Unmarshal(cfg["Config"], &config) != nil || json.Unmarshal(config["Labels"], &labels) != nil {
			return nil // a container without labels is not one of Compose's
		}
		const hash = "com.docker.compose.config-hash"
		if _, ok := labels[hash]; !ok {
			return nil
		}
		labels[hash] = json.RawMessage(`"copied"`)
		var err error
		if config["Labels"], err = json.Marshal(labels); err != nil {
			return err
		}
		cfg["Config"], err = json.Marshal(config)
		return err
	})
}

type object = map[string]json.RawMessage

// rewrite changes one of the files in which Docker keeps its containers. Fields
// it does not touch stay as they are.
func rewrite(root, name string, change func(object) error) error {
	files, _ := filepath.Glob(filepath.Join(root, "containers", "*", name))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var cfg object
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := change(cfg); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if raw, err = json.Marshal(cfg); err != nil {
			return err
		}
		if err := os.WriteFile(f, raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}
