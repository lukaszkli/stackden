package inside

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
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
	marker := filepath.Join(dst, filepath.Base(copyMarker))
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return err
	}
	cmd := exec.Command("cp", "--archive", src+"/.", dst+"/")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	if err := disableAutostart(dst); err != nil {
		return err
	}
	return os.Remove(marker)
}

// disableAutostart keeps copied containers from starting on their own. They
// still point at the original project directory; `docker compose up` replaces
// them with containers for the new one and keeps their volumes.
func disableAutostart(root string) error {
	files, _ := filepath.Glob(filepath.Join(root, "containers", "*", "hostconfig.json"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var cfg map[string]json.RawMessage
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		cfg["RestartPolicy"] = json.RawMessage(`{"Name":"no","MaximumRetryCount":0}`)
		if raw, err = json.Marshal(cfg); err != nil {
			return err
		}
		if err := os.WriteFile(f, raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}
