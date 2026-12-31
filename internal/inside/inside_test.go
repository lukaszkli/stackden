package inside

import (
	"testing"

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

func TestShellJoin(t *testing.T) {
	if got := shellJoin([]string{"echo", "it's", "a b"}); got != `echo 'it'\''s' 'a b'` {
		t.Error(got)
	}
	if got := shellJoin([]string{"bash", "-c", "npm ci && npm test"}); got != "npm ci && npm test" {
		t.Error(got)
	}
}
