package dash

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
)

func TestProtect(t *testing.T) {
	s := &server{port: 21000}
	h := s.protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for _, c := range []struct {
		name, method, host, origin, ctype string
		want                              int
	}{
		{"browser", "GET", "localhost:21000", "", "", 200},
		{"own page", "POST", "localhost:21000", "http://localhost:21000", "application/json", 200},
		{"cli", "POST", "127.0.0.1:21000", "", "application/json", 200},
		{"rebound domain", "GET", "evil.example:21000", "", "", 403},
		{"other page", "POST", "localhost:21000", "https://evil.example", "application/json", 403},
		{"a den's own page", "POST", "localhost:21000", "http://localhost:21001", "application/json", 403},
		{"sandboxed page", "POST", "localhost:21000", "null", "application/json", 403},
		{"plain form", "POST", "localhost:21000", "", "text/plain", 415},
	} {
		r := httptest.NewRequest(c.method, "/", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.ctype != "" {
			r.Header.Set("Content-Type", c.ctype)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func oneDen(name string, port int) api.Den {
	return api.Den{Name: name, State: "running", Inside: api.Inside{Services: []api.Service{
		{Name: "web", Ports: []api.Port{{Port: port, Target: 3000}}}}}}
}

func TestForwarder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ports.json")
	f := newForwarder(file)
	defer func() {
		for _, l := range f.open {
			l.close()
		}
	}()
	port := freePort(t)
	ends := map[string]endpoint{"a": {"127.0.0.1", "x"}, "b": {"127.0.0.1", "x"}}
	look := func(kept map[string]bool, names ...string) []api.Port {
		var dens []api.Den
		for _, n := range names {
			dens = append(dens, oneDen(n, port))
		}
		f.sync(dens, ends, kept)
		var out []api.Port
		for _, d := range dens {
			out = append(out, d.Services[0].Ports[0])
		}
		return out
	}

	p := look(nil, "a", "b")
	if p[0].HostPort == 0 || p[0].HostPort == p[1].HostPort || p[0].Original || p[0].URL != fmt.Sprintf("http://localhost:%d", p[0].HostPort) {
		t.Fatalf("first look: %+v", p)
	}
	before := p[1].HostPort

	f.use("a")
	if p = look(nil, "a", "b"); !p[0].Original || p[1].Original || p[0].URL != fmt.Sprintf("http://localhost:%d", port) {
		t.Errorf("after use a: %+v", p)
	}
	f.use("b")
	if p = look(nil, "a", "b"); p[0].Original || !p[1].Original {
		t.Errorf("after use b: %+v", p)
	}

	// A removed den whose data is kept gets the same ports again, also after the
	// dashboard was restarted. One that was purged does not hold on to anything.
	look(map[string]bool{"b": true}, "a")
	if got := newForwarder(file).saved.Ports["b"][strconv.Itoa(port)]; got != before {
		t.Errorf("port of b = %d, want %d", got, before)
	}
	look(nil, "a")
	if _, ok := f.saved.Ports["b"]; ok || f.active() != "" {
		t.Error("a purged den is still remembered")
	}

	// A port taken by another program is reported, and picked up once it is free.
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	f.use("a")
	if p = look(nil, "a"); p[0].Original || !strings.Contains(p[0].Busy, "used by another program") || p[0].URL == "" {
		t.Errorf("busy port: %+v", p)
	}
	l.Close()
	if p = look(nil, "a"); !p[0].Original || p[0].Busy != "" {
		t.Errorf("port is free again: %+v", p)
	}
}

// TestForwardKeepsEarlyBytes sends data in the same packet as the answer that
// opens the tunnel, as databases that greet first can do.
func TestForwardKeepsEarlyBytes(t *testing.T) {
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", api.InsidePort))
	if err != nil {
		t.Skip("the port of the den API is taken on this machine")
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4096)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\nhello "))
		time.Sleep(50 * time.Millisecond)
		_, _ = c.Write([]byte("world"))
	}()
	c, err := dialDen(endpoint{"127.0.0.1", "x"}, 5432)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// io.Copy must not bypass the buffer through a WriteTo of the raw connection.
	r, w, _ := os.Pipe()
	go func() { _, _ = io.Copy(w, c); w.Close() }()
	if got, _ := io.ReadAll(r); string(got) != "hello world" {
		t.Errorf("got %q", got)
	}
}
