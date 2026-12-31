package dash

import (
	"bufio"
	"context"
	"errors"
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
	s := &server{port: 21000, uid: 1000}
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
		r = r.WithContext(context.WithValue(r.Context(), peerKey{}, 1000))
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

func TestAllowed(t *testing.T) {
	for _, c := range []struct {
		name string
		uid  int
		wsl  bool
		want bool
	}{
		{"the user who started it", 1000, false, true},
		{"root", 0, false, true},
		{"another user with a den", 1001, false, true},
		{"a stranger", 65534, true, false},
		{"a connection that is gone", closedPeer, true, false},
		{"a browser on Windows", unknownPeer, true, true},
		{"unknown on Linux", unknownPeer, false, false},
	} {
		s := &server{uid: 1000, wsl: c.wsl, owners: map[int]bool{1001: true}}
		r := httptest.NewRequest("GET", "/", nil)
		if got := s.allowed(r.WithContext(context.WithValue(r.Context(), peerKey{}, c.uid))); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestFindPeer(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:5208 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 11 1 0 100 0 0 10 0
   1: 0100007F:5208 0100007F:C000 01 00000000:00000000 00:00000000 00000000     0        0 12 1 0 20 4 30 10 -1
   2: 0100007F:C000 0100007F:5208 01 00000000:00000000 00:00000000 00000000  1001        0 13 1 0 20 4 30 10 -1
   3: 0100007F:C001 0100007F:5208 06 00000000:00000000 03:00000000 00000000     0        0 0 3 0
   4: 0100007F:C002 0100007F:5208 05 00000000:00000000 00:00000000 00000000  1001        0 14 1 0
   5: 0000000000000000FFFF00000100007F:C003 0000000000000000FFFF00000100007F:5208 01 00000000:00000000 00:00000000 00000000  1002        0 15 1 0
   6: 00000000000000000000000001000000:C004 00000000000000000000000001000000:5208 01 00000000:00000000 00:00000000 00000000  1003        0 16 1 0
`
	to := func(ip string, port int) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }
	for port, want := range map[int]int{0xC000: 1001, 0xC001: closedPeer, 0xC002: closedPeer, 0xC003: 1002, 0xC005: unknownPeer} {
		if got := findPeer(bufio.NewScanner(strings.NewReader(table)), to("127.0.0.1", port), to("127.0.0.1", 21000)); got != want {
			t.Errorf("port %x: %d, want %d", port, got, want)
		}
	}
	if got := findPeer(bufio.NewScanner(strings.NewReader(table)), to("::1", 0xC004), to("::1", 21000)); got != 1003 {
		t.Errorf("IPv6: %d", got)
	}
}

// TestPeerOfRealConnection makes sure this kernel's table reads as expected.
func TestPeerOfRealConnection(t *testing.T) {
	got := make(chan any, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Context().Value(peerKey{}) }))
	srv.Config.ConnContext = withPeer
	srv.Start()
	defer srv.Close()
	if _, err := http.Get(srv.URL); err != nil {
		t.Fatal(err)
	}
	if uid := <-got; uid != os.Getuid() {
		t.Errorf("uid %v, want %d", uid, os.Getuid())
	}
}

func TestNoProxy(t *testing.T) {
	if denClient.Transport.(*http.Transport).Proxy != nil {
		t.Error("requests to dens carry a token and must not go through a proxy")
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

// TestPortComesBack covers a service that restarts between two looks at its den, and
// a program that stops listening while it serves a connection.
func TestPortComesBack(t *testing.T) {
	f, port := newTestForwarder(t), 23000 // not a random one, see grace
	for !free(port) || !free(port+1) {
		port++
	}
	ends := map[string]endpoint{"a": {"127.0.0.1", "x"}, "b": {"127.0.0.1", "x"}}
	none := api.Den{Name: "a", State: "running"}
	f.use("a")
	f.sync([]api.Den{oneDen("a", port), oneDen("b", port+1)}, ends, nil)
	fixed := f.saved.Ports["a"][strconv.Itoa(port)]
	open := func(port int) bool {
		c, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
		}
		return err == nil
	}

	f.sync([]api.Den{none, oneDen("b", port+1)}, ends, nil)
	if !open(port) || !open(fixed) {
		t.Error("the ports of a service that restarts were closed at once")
	}
	mine, theirs := net.Pipe()
	defer mine.Close()
	f.mu.Lock()
	f.open[fixed].conns[theirs] = struct{}{}
	for _, l := range f.open {
		if !l.unused.IsZero() {
			l.unused = l.unused.Add(-grace)
		}
	}
	f.mu.Unlock()
	f.sync([]api.Den{none, oneDen("b", port+1)}, ends, nil)
	if open(port) || open(fixed) {
		t.Error("a port without a service stays open")
	}
	_ = mine.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := mine.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the connection was closed: %v", err)
	}
	f.sync([]api.Den{oneDen("a", port), oneDen("b", port+1)}, ends, nil)
	f.mu.Lock()
	_, kept := f.open[fixed].conns[theirs]
	f.mu.Unlock()
	if !open(port) || !open(fixed) || !kept {
		t.Error("the port did not come back")
	}

	// Another den gets the original ports. It has no such port, but a must lose it.
	f.use("b")
	f.sync([]api.Den{oneDen("a", port), oneDen("b", port+1)}, ends, nil)
	if open(port) || !open(fixed) {
		t.Error("the old owner keeps an original port")
	}
	f.sync([]api.Den{none}, map[string]endpoint{}, nil)
	if _ = mine.SetReadDeadline(time.Now().Add(time.Second)); len(f.open) != 0 {
		t.Error("a den that stopped still has open ports")
	}
	if _, err := mine.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a connection outlives its den: %v", err)
	}
}

func newTestForwarder(t *testing.T) *forwarder {
	f := newForwarder(filepath.Join(t.TempDir(), "ports.json"))
	t.Cleanup(func() {
		for _, l := range f.open {
			l.close()
		}
	})
	return f
}

// Browsers try ::1 first, so a program that has only that address counts.
func TestPortTakenOnIPv6(t *testing.T) {
	f, port := newTestForwarder(t), freePort(t)
	l, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if err != nil {
		t.Skip("no IPv6 here")
	}
	defer l.Close()
	f.use("a")
	dens := []api.Den{oneDen("a", port)}
	f.sync(dens, map[string]endpoint{"a": {"127.0.0.1", "x"}}, nil)
	if p := dens[0].Services[0].Ports[0]; p.Original || p.Busy == "" || p.URL == "" {
		t.Errorf("%+v", p)
	}
}

// Every container of a test suite can publish another random port. They must not
// use up the addresses, and must not take away those of fixed ports.
func TestRandomPorts(t *testing.T) {
	f := newTestForwarder(t)
	ends := map[string]endpoint{"a": {"127.0.0.1", "x"}, "b": {"127.0.0.1", "x"}}
	fixed := 0
	for i := range 1100 {
		dens := []api.Den{oneDen("a", 32768+i), oneDen("b", 5432)}
		f.sync(dens, ends, nil)
		if p := dens[0].Services[0].Ports[0]; p.HostPort == 0 || p.URL == "" {
			t.Fatalf("port number %d: %+v", i, p)
		}
		if p := dens[1].Services[0].Ports[0]; fixed == 0 {
			fixed = p.HostPort
		} else if p.HostPort != fixed {
			t.Fatalf("the address of b moved from %d to %d", fixed, p.HostPort)
		}
	}
}

func TestOriginalPortInOwnRange(t *testing.T) {
	f := newTestForwarder(t)
	ends := map[string]endpoint{"a": {"127.0.0.1", "x"}, "b": {"127.0.0.1", "x"}}
	f.sync([]api.Den{oneDen("b", 80)}, ends, map[string]bool{"a": true})
	taken := f.saved.Ports["b"]["80"]
	f.use("a")
	dens := []api.Den{oneDen("a", taken), oneDen("b", 80)}
	f.sync(dens, ends, nil)
	a, b := dens[0].Services[0].Ports[0], dens[1].Services[0].Ports[0]
	if f.open[taken].target.den != "b" || b.HostPort != taken || a.Original || a.URL == b.URL || !strings.Contains(a.Busy, "den b") {
		t.Errorf("a %+v\nb %+v", a, b)
	}
}

func TestAddress(t *testing.T) {
	for _, c := range []struct {
		p    api.Port
		want string
	}{
		{api.Port{Port: 3000, Target: 80}, "http://localhost:1"}, {api.Port{Port: 8443, Target: 443}, "https://localhost:1"},
		{api.Port{Port: 8443}, "https://localhost:1"}, {api.Port{Port: 443, Target: 80}, "http://localhost:1"}, {api.Port{Port: 15432, Target: 5432}, "localhost:1"},
	} {
		if got := address(1, &c.p); got != c.want {
			t.Errorf("%+v: %s, want %s", c.p, got, c.want)
		}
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
