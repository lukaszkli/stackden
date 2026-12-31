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
	listeners []net.Listener
	conns     map[net.Conn]struct{}
	err       string
}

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
func (f *forwarder) assign(den string, port int) int {
	key := strconv.Itoa(port)
	if p := f.saved.Ports[den][key]; p != 0 {
		return p
	}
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
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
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
		p.HostPort = f.assign(d.Name, p.Port)
		if p.HostPort != 0 {
			want[p.HostPort] = target{d.Name, p.Port}
		}
		if d.Name == f.saved.Active {
			want[p.Port] = target{d.Name, p.Port}
		}
	})
	for port, l := range f.open {
		if t, ok := want[port]; !ok || t != l.target {
			l.close()
			delete(f.open, port)
		}
	}
	for port, t := range want {
		if l, ok := f.open[port]; ok && l.err == "" {
			continue
		}
		f.open[port] = f.listen(port, t)
	}
	each(func(d *api.Den, p *api.Port) {
		p.URL = ""
		if l := f.open[p.HostPort]; l != nil && l.err == "" {
			p.URL = address(p.HostPort, p)
		}
		if d.Name != f.saved.Active {
			return
		}
		if l := f.open[p.Port]; l != nil && l.err == "" {
			p.Original, p.URL = true, address(p.Port, p)
		} else if l != nil {
			p.Busy = l.err
		}
	})
}

// notHTTP lists common ports that a browser cannot open.
var notHTTP = map[int]bool{22: true, 25: true, 53: true, 587: true, 1025: true, 1433: true, 1521: true, 2379: true, 3306: true,
	4222: true, 5432: true, 5433: true, 5672: true, 6379: true, 6380: true, 7233: true, 7687: true, 9042: true, 9092: true, 11211: true, 27017: true}

func address(host int, p *api.Port) string {
	if notHTTP[p.Target] || p.Target == 0 && notHTTP[p.Port] {
		return fmt.Sprintf("localhost:%d", host)
	}
	return fmt.Sprintf("http://localhost:%d", host)
}

// listen opens a host port on both loopback addresses.
func (f *forwarder) listen(port int, t target) *listener {
	l := &listener{target: t, conns: map[net.Conn]struct{}{}}
	v4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		l.err = err.Error()
		if errors.Is(err, syscall.EADDRINUSE) {
			l.err = fmt.Sprintf("port %d is used by another program on this machine", port)
		}
		return l
	}
	l.listeners = append(l.listeners, v4)
	if v6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); err == nil {
		l.listeners = append(l.listeners, v6)
	}
	for _, ln := range l.listeners {
		go f.accept(ln, l)
	}
	return l
}

func (l *listener) close() {
	for _, ln := range l.listeners {
		ln.Close()
	}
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

func callDen(ctx context.Context, e endpoint, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(e.ip, strconv.Itoa(api.InsidePort))+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	return http.DefaultClient.Do(req)
}
