package dash

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/inside"
)

// Host ports handed out to dens. The range sits below the ports Linux uses for
// outgoing connections, so nothing takes them by accident.
const (
	firstPort = 21001
	lastPort  = 21999

	// From here on, Docker picks ports for containers that leave the choice to it.
	firstRandom = 32768
)

// saved is what the dashboard remembers between restarts.
type saved struct {
	Active string                    `json:"active"`
	Ports  map[string]map[string]int `json:"ports"` // den -> inner port -> host port
}

// target is where a host port leads.
type target struct {
	den  string
	port int
}

type listener struct {
	target    target
	listeners []net.Listener // none if err is set or the port was closed for lack of use
	conns     map[net.Conn]struct{}
	err       string
	unused    time.Time // since when nothing listens on the port in the den
}

// grace is how long a host port stays open when nothing listens behind it. Services
// that restart are away for a moment, and nobody should have to wait for the next
// look at the den to reach them again. Random ports do not come back.
const grace = 10 * time.Second

// forwarder owns all listening sockets on the host.
type forwarder struct {
	mu    sync.Mutex
	open  map[int]*listener
	saved saved
	file  string
	dens  map[string]endpoint
}

// endpoint is how to reach a running den.
type endpoint struct{ ip, token string }

func newForwarder(file string) *forwarder {
	f := &forwarder{open: map[int]*listener{}, file: file, dens: map[string]endpoint{}}
	if raw, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(raw, &f.saved)
	}
	if f.saved.Ports == nil {
		f.saved.Ports = map[string]map[string]int{}
	}
	return f
}

func (f *forwarder) save() {
	raw, err := json.MarshalIndent(f.saved, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(f.file), 0o755)
	tmp := f.file + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, f.file)
	}
}

// assign returns the fixed host port of a den's port, choosing one the first time.
// want holds the host ports already given out in this round.
func (f *forwarder) assign(den string, port int, want map[int]target) int {
	if p := f.saved.Ports[den][strconv.Itoa(port)]; p != 0 {
		return p
	}
	if p := f.choose(den, port); p != 0 {
		return p
	}
	f.forgetRandom(want)
	return f.choose(den, port)
}

// forgetRandom frees the host ports of containers that let Docker pick a port and
// are gone. Test suites start hundreds of those, each with another number.
func (f *forwarder) forgetRandom(want map[int]target) {
	for _, ports := range f.saved.Ports {
		for key, host := range ports {
			_, now := want[host]
			if port, _ := strconv.Atoi(key); port >= firstRandom && f.open[host] == nil && !now {
				delete(ports, key)
			}
		}
	}
}

func (f *forwarder) choose(den string, port int) int {
	key := strconv.Itoa(port)
	used := map[int]bool{}
	for _, ports := range f.saved.Ports {
		for _, p := range ports {
			used[p] = true
		}
	}
	for p := firstPort; p <= lastPort; p++ {
		if used[p] || !free(p) {
			continue
		}
		if f.saved.Ports[den] == nil {
			f.saved.Ports[den] = map[string]int{}
		}
		f.saved.Ports[den][key] = p
		f.save()
		return p
	}
	return 0
}

func free(port int) bool {
	ls, err := listenBoth(port)
	for _, l := range ls {
		l.Close()
	}
	return err == nil
}

// listenBoth opens a port on both loopback addresses. A program that has only one
// of them counts as well: browsers try ::1 first for localhost and would end up
// there. Machines without IPv6 get by with 127.0.0.1.
func listenBoth(port int) ([]net.Listener, error) {
	v4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	v6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if errors.Is(err, syscall.EADDRINUSE) {
		v4.Close()
		return nil, err
	}
	if err != nil {
		return []net.Listener{v4}, nil
	}
	return []net.Listener{v4, v6}, nil
}

// sync opens and closes host ports so that they match the running dens, and
// fills in the host side of every port. kept names removed dens whose data still
// exists; their ports stay reserved.
func (f *forwarder) sync(dens []api.Den, ends map[string]endpoint, kept map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dens = ends

	known := map[string]bool{}
	want := map[int]target{}
	each := func(fn func(den *api.Den, p *api.Port)) {
		for i := range dens {
			d := &dens[i]
			if _, ok := ends[d.Name]; !ok {
				continue
			}
			for s := range d.Services {
				for p := range d.Services[s].Ports {
					fn(d, &d.Services[s].Ports[p])
				}
			}
			for p := range d.Processes {
				fn(d, &d.Processes[p].Port)
			}
		}
	}
	for _, d := range dens {
		known[d.Name] = true
	}
	changed := false
	for name := range f.saved.Ports {
		if !known[name] && !kept[name] {
			delete(f.saved.Ports, name)
			changed = true
		}
	}
	if a := f.saved.Active; a != "" && !known[a] && !kept[a] {
		f.saved.Active = ""
		changed = true
	}
	if changed {
		f.save()
	}

	each(func(d *api.Den, p *api.Port) {
		if p.HostPort = f.assign(d.Name, p.Port, want); p.HostPort != 0 {
			want[p.HostPort] = target{d.Name, p.Port}
		}
	})
	each(func(d *api.Den, p *api.Port) {
		// An original port can fall into stackden's own range. The fixed address of
		// another den goes first.
		if _, taken := want[p.Port]; d.Name == f.saved.Active && !taken {
			want[p.Port] = target{d.Name, p.Port}
		}
	})
	running := map[string]bool{}
	for _, d := range dens {
		_, running[d.Name] = ends[d.Name]
	}
	for port, l := range f.open {
		t, wanted := want[port]
		// An original port is its den's only until another den gets them.
		still := l.target.port < firstRandom &&
			(f.saved.Ports[l.target.den][strconv.Itoa(l.target.port)] == port || l.target.den == f.saved.Active)
		switch {
		case wanted && t == l.target:
			l.unused = time.Time{}
			continue
		case !wanted && still && running[l.target.den] && l.err == "":
			// Connections are left alone. A program can stop listening while it serves
			// them, as Java does for a debugger.
			if l.unused.IsZero() {
				l.unused = time.Now()
			}
			if time.Since(l.unused) < grace {
				continue
			}
			l.stop()
			if len(l.conns) > 0 {
				continue
			}
		}
		l.close()
		delete(f.open, port)
	}
	for port, t := range want {
		l := f.open[port]
		if l != nil && l.listeners != nil {
			continue
		}
		fresh := f.listen(port, t)
		if l != nil {
			fresh.conns = l.conns
		}
		f.open[port] = fresh
	}
	each(func(d *api.Den, p *api.Port) {
		p.URL = ""
		if l := f.open[p.HostPort]; l != nil && l.err == "" {
			p.URL = address(p.HostPort, p)
		}
		if d.Name != f.saved.Active {
			return
		}
		switch l := f.open[p.Port]; {
		case l == nil:
		case l.err != "":
			p.Busy = l.err
		case l.target != target{d.Name, p.Port}:
			p.Busy = fmt.Sprintf("port %d is the fixed address of den %s", p.Port, l.target.den)
		default:
			p.Original, p.URL = true, address(p.Port, p)
		}
	})
}

// notHTTP lists common ports that a browser cannot open.
var notHTTP = map[int]bool{22: true, 25: true, 53: true, 587: true, 1025: true, 1433: true, 1521: true, 2379: true, 3306: true,
	4222: true, 5432: true, 5433: true, 5672: true, 6379: true, 6380: true, 7233: true, 7687: true, 9042: true, 9092: true, 11211: true, 27017: true}

func address(host int, p *api.Port) string {
	port := p.Target
	if port == 0 {
		port = p.Port
	}
	switch {
	case notHTTP[port]:
		return fmt.Sprintf("localhost:%d", host)
	case port == 443 || port == 8443:
		return fmt.Sprintf("https://localhost:%d", host)
	}
	return fmt.Sprintf("http://localhost:%d", host)
}

// listen opens a host port and passes its connections on.
func (f *forwarder) listen(port int, t target) *listener {
	l := &listener{target: t, conns: map[net.Conn]struct{}{}}
	var err error
	if l.listeners, err = listenBoth(port); err != nil {
		l.err = err.Error()
		if errors.Is(err, syscall.EADDRINUSE) {
			l.err = fmt.Sprintf("port %d is used by another program on this machine", port)
		}
		return l
	}
	for _, ln := range l.listeners {
		go f.accept(ln, l)
	}
	return l
}

// stop refuses new connections.
func (l *listener) stop() {
	for _, ln := range l.listeners {
		ln.Close()
	}
	l.listeners = nil
}

func (l *listener) close() {
	l.stop()
	for c := range l.conns {
		c.Close()
	}
}

func (f *forwarder) accept(ln net.Listener, l *listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		end, ok := f.dens[l.target.den]
		l.conns[c] = struct{}{}
		f.mu.Unlock()
		go func() {
			defer func() {
				c.Close()
				f.mu.Lock()
				delete(l.conns, c)
				f.mu.Unlock()
			}()
			if !ok {
				return
			}
			up, err := dialDen(end, l.target.port)
			if err != nil {
				return
			}
			inside.Splice(c, up)
		}()
	}
}

// bufferedConn first returns bytes that arrived together with the HTTP answer. It
// embeds the interface, not *net.TCPConn: that type's WriteTo would let io.Copy
// read past the buffer.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b bufferedConn) CloseWrite() error { return b.Conn.(*net.TCPConn).CloseWrite() }

func dialDen(e endpoint, port int) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(e.ip, strconv.Itoa(api.InsidePort)), 5*time.Second)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET /v1/forward?port=%d HTTP/1.1\r\nHost: den\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", port, e.token)
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, fmt.Errorf("den answered %s", res.Status)
	}
	_ = c.SetDeadline(time.Time{})
	return bufferedConn{c, r}, nil
}

// use gives a den the original port numbers; an empty name releases them.
func (f *forwarder) use(den string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved.Active = den
	f.save()
}

func (f *forwarder) active() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saved.Active
}

// denClient never uses a proxy. Docker passes the user's proxy settings to every
// container, and a proxy can neither reach a den nor should it see the token.
var denClient = &http.Client{Transport: &http.Transport{}}

func callDen(ctx context.Context, e endpoint, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(e.ip, strconv.Itoa(api.InsidePort))+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	return denClient.Do(req)
}
