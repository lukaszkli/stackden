package inside

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszkli/stackden/internal/engine"
)

func TestParseListen(t *testing.T) {
	for _, c := range []struct {
		line  string
		inode string
		port  int
		ok    bool
	}{
		{"   0: 0100007F:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 4242 1 0000 100 0 0 10 0", "4242", 3000, true},
		{"   1: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 77 1", "77", 8080, true},
		{"   2: 0100007F:0BB8 0100007F:D2F0 01 00000000:00000000 00:00000000 00000000  1000        0 4243 1", "", 0, false},
		{"  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode", "", 0, false},
		{"", "", 0, false},
	} {
		inode, port, ok := parseListen(c.line)
		if inode != c.inode || port != c.port || ok != c.ok {
			t.Errorf("parseListen(%q) = %q, %d, %v", c.line, inode, port, ok)
		}
	}
}

func TestService(t *testing.T) {
	s := service(engine.Container{
		Names: []string{"/shop-db-2"}, State: "running", Status: "Up 5 seconds (health: starting)",
		Labels: map[string]string{"com.docker.compose.service": "db", "com.docker.compose.container-number": "2", "com.docker.compose.project": "shop"},
		Ports: []engine.Port{{PublicPort: 5432, PrivatePort: 5432, Type: "tcp"}, {PublicPort: 5432, PrivatePort: 5432, Type: "tcp"},
			{PrivatePort: 9999, Type: "tcp"}, {PublicPort: 53, PrivatePort: 53, Type: "udp"}},
	})
	if s.Name != "db-2" || s.Health != "starting" || s.Container != "shop-db-2" || len(s.Ports) != 1 || s.Ports[0].Port != 5432 {
		t.Errorf("%+v", s)
	}
}

func TestSeekTail(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	for _, c := range []struct {
		text, want string
		n          int
	}{
		{"a\nb\nc\n", "b\nc\n", 2}, {"a\nb\nc", "b\nc", 2}, {"a\nb\n", "a\nb\n", 5}, {"", "", 3}, {"a", "a", 1},
		{"\n\n\n", "\n", 1}, {"a\n" + long + "\nb\n", long + "\nb\n", 2}, {long + "\n" + long, long, 1},
	} {
		path := filepath.Join(t.TempDir(), "log")
		if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := seekTail(f, c.n); err != nil {
			t.Error(err)
		}
		if got, _ := io.ReadAll(f); string(got) != c.want {
			t.Errorf("last %d lines of %d bytes: got %d bytes, want %d", c.n, len(c.text), len(got), len(c.want))
		}
		f.Close()
	}
}

func TestEndGroup(t *testing.T) {
	// The first process ends at once, and its child ignores the polite request.
	cmd := exec.Command("bash", "-c", `bash -c 'trap "" TERM; echo ready; sleep 60' & exit 0`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(out, make([]byte, 6))
	_, _ = cmd.Process.Wait()
	if !groupAlive(cmd.Process.Pid) {
		t.Fatal("the child should still run")
	}
	if err := endGroup(cmd.Process.Pid, syscall.SIGTERM, 200*time.Millisecond); err != nil {
		t.Error(err)
	}
	for range 100 {
		if !groupAlive(cmd.Process.Pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the child survived")
}

func TestDisableAutostart(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "containers", "abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"hostconfig.json": `{"RestartPolicy":{"Name":"always"},"Memory":9007199254740993}`,
		"config.v2.json":  `{"ID":"abc","Config":{"Image":"db","Labels":{"com.docker.compose.config-hash":"1","com.docker.compose.service":"db"}}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := disableAutostart(root); err != nil {
		t.Fatal(err)
	}
	host, _ := os.ReadFile(filepath.Join(dir, "hostconfig.json"))
	if !strings.Contains(string(host), `"Name":"no"`) || !strings.Contains(string(host), "9007199254740993") {
		t.Errorf("%s", host)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, "config.v2.json"))
	if !strings.Contains(string(cfg), `"com.docker.compose.config-hash":"copied"`) || !strings.Contains(string(cfg), `"com.docker.compose.service":"db"`) || !strings.Contains(string(cfg), `"ID":"abc"`) {
		t.Errorf("%s", cfg)
	}
}

func TestShellJoin(t *testing.T) {
	if got := shellJoin([]string{"echo", "it's", "a b"}); got != `echo 'it'\''s' 'a b'` {
		t.Error(got)
	}
	if got := shellJoin([]string{"bash", "-c", "npm ci && npm test"}); got != "npm ci && npm test" {
		t.Error(got)
	}
}
