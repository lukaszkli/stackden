// Package dash is the local dashboard. It also owns the host ports that lead
// into the dens, so it runs as a small container next to them.
package dash

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/den"
	"github.com/lukaszkli/stackden/internal/engine"
)

//go:embed ui
var ui embed.FS

const (
	stateDir = "/state"
	// WindowsMount is a folder of the Windows drive, mounted only to read how much
	// space is left there. On WSL the Linux disk is a file on that drive.
	WindowsMount = "/host/windows"
	pollEvery    = 2 * time.Second
)

type server struct {
	engine  *engine.Client
	fw      *forwarder
	version string
	port    int
	uid     int  // the user who started the dashboard
	wsl     bool // connections can come from Windows
	imageID string

	mu      sync.Mutex
	raw     []byte
	changed chan struct{} // closed and replaced on every change
	owners  map[int]bool  // users who have a den

	poll sync.Mutex
	told map[string]string // den -> what it was last told
	last map[string]answer // den -> what it last said
}

// answer is the last state a den reported.
type answer struct {
	id     string // of the container
	inside api.Inside
	missed int // polls without an answer since then
}

// patience is how many polls in a row a den may miss before its ports close. A
// machine under heavy load can take longer than usual to answer.
const patience = 5

// Run serves the dashboard until it fails.
func Run(version string) error {
	port, err := strconv.Atoi(os.Getenv("STACKDEN_PORT"))
	if err != nil {
		return errors.New("STACKDEN_PORT is not set")
	}
	uid, err := strconv.Atoi(os.Getenv("STACKDEN_UID"))
	if err != nil {
		return errors.New("STACKDEN_UID is not set")
	}
	_, noWindows := os.Stat(WindowsMount)
	s := &server{engine: engine.New("/var/run/docker.sock"), fw: newForwarder(filepath.Join(stateDir, "ports.json")),
		version: version, port: port, uid: uid, wsl: noWindows == nil, imageID: os.Getenv("STACKDEN_IMAGE_ID"),
		changed: make(chan struct{}), told: map[string]string{}, last: map[string]answer{}}
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	go func() {
		for {
			s.refresh()
			time.Sleep(pollEvery)
		}
	}()
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, ConnContext: withPeer}
	if v6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); err == nil {
		go func() { _ = srv.Serve(v6) }()
	}
	return srv.Serve(l)
}

// refresh looks at all dens once and publishes the result if it changed.
func (s *server) refresh() {
	s.poll.Lock()
	defer s.poll.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := den.List(ctx, s.engine)
	if err != nil {
		return // keep showing the last known state
	}
	owners := map[int]bool{}
	for _, d := range list {
		owners[d.Spec.UID] = true
	}
	s.mu.Lock()
	s.owners = owners
	s.mu.Unlock()
	dens := make([]api.Den, len(list))
	ends := map[string]endpoint{}
	last := map[string]answer{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, d := range list {
		dens[i] = Describe(d, s.imageID)
		if d.State != "running" || d.IP == "" {
			continue
		}
		wg.Go(func() {
			end := endpoint{d.IP, d.Spec.Token}
			now := answer{id: d.ID}
			state, err := askDen(ctx, end, &now.inside)
			if errors.Is(err, context.DeadlineExceeded) {
				if was := s.last[d.Name]; was.id == d.ID && was.missed < patience {
					now, state = answer{d.ID, was.inside, was.missed + 1}, "running"
				}
			}
			dens[i].State = state
			if state != "running" {
				return
			}
			dens[i].Inside = now.inside.Clone()
			mu.Lock()
			ends[d.Name], last[d.Name] = end, now
			mu.Unlock()
		})
	}
	wg.Wait()
	s.last = last
	// A removed den keeps its host ports for as long as it keeps its data.
	kept := map[string]bool{}
	left, err := den.Leftovers(ctx, s.engine, list)
	if err != nil {
		return
	}
	for _, l := range left {
		kept[l.Name] = true
	}
	s.fw.sync(dens, ends, kept)
	s.tellDens(ctx, dens, ends)
	st := api.State{Version: s.version, Active: s.fw.active(), Dens: dens, Disk: disk()}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes.Equal(raw, s.raw) {
		return
	}
	s.raw = raw
	close(s.changed)
	s.changed = make(chan struct{})
}

// askDen reads what runs in a den and returns the den's own state.
func askDen(ctx context.Context, end endpoint, in *api.Inside) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := callDen(ctx, end, "GET", "/v1/state", nil)
	if err != nil {
		return "starting", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		// The den answers but its Docker daemon does not. The API only starts after
		// the daemon, so this is a den on its way down.
		return "stopping", nil
	}
	if err := json.NewDecoder(res.Body).Decode(in); err != nil {
		return "starting", err
	}
	return "running", nil
}

// tellDens sends each den its host addresses. An agent working inside a den needs
// them to give the user a link that works.
func (s *server) tellDens(ctx context.Context, dens []api.Den, ends map[string]endpoint) {
	for _, d := range dens {
		end, ok := ends[d.Name]
		if !ok {
			delete(s.told, d.Name)
			continue
		}
		urls := map[int]string{}
		for _, svc := range d.Services {
			for _, p := range svc.Ports {
				urls[p.Port] = p.URL
			}
		}
		for _, p := range d.Processes {
			urls[p.Port.Port] = p.Port.URL
		}
		raw, err := json.Marshal(urls)
		if err != nil || s.told[d.Name] == end.ip+string(raw) {
			continue
		}
		res, err := callDen(ctx, end, "PUT", "/v1/urls", bytes.NewReader(raw))
		if err != nil {
			continue
		}
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			s.told[d.Name] = end.ip + string(raw)
		}
	}
}

// Describe converts what Docker knows about a den.
func Describe(d den.Den, imageID string) api.Den {
	out := api.Den{Name: d.Name, Dir: d.Spec.Dir, State: d.State,
		Outdated: d.Spec.Image == "" && imageID != "" && d.ImageID != imageID,
		Inside:   api.Inside{Services: []api.Service{}, Processes: []api.Process{}, Jobs: []api.Job{}}}
	if d.State == "exited" || d.State == "created" || d.State == "dead" {
		out.State = "stopped"
	}
	return out
}

func disk() *api.Disk {
	name, path := "Linux disk", "/"
	if _, err := os.Stat(WindowsMount); err == nil {
		name, path = "Windows drive", WindowsMount
	}
	return DiskAt(name, path)
}

// DiskAt reads the free space of the file system at path, rounded so that small
// changes do not count as news.
func DiskAt(name, path string) *api.Disk {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return nil
	}
	const round = 100 << 20
	size := uint64(st.Bsize)
	return &api.Disk{Name: name, Free: st.Bavail * size / round * round, Total: st.Blocks * size}
}

func (s *server) handler() http.Handler {
	files, _ := fs.Sub(ui, "ui")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(files))
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("fresh") {
			s.refresh()
		}
		s.mu.Lock()
		raw := s.raw
		s.mu.Unlock()
		if raw == nil {
			fail(w, http.StatusServiceUnavailable, errors.New("the dashboard is starting"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/logs", s.logs)
	mux.HandleFunc("POST /api/use", s.action(func(_ context.Context, d den.Den) error {
		s.fw.use(d.Name)
		return nil
	}))
	mux.HandleFunc("POST /api/claim", s.action(func(ctx context.Context, d den.Den) error {
		// The first den that comes up gets the original ports. A den that has them
		// keeps them while it runs.
		if cur := s.fw.active(); cur != "" && cur != d.Name {
			dens, err := den.List(ctx, s.engine)
			if err != nil {
				return err
			}
			if owner, ok := den.ByName(dens, cur); ok && (owner.State == "running" || owner.State == "restarting") {
				return nil
			}
		}
		s.fw.use(d.Name)
		return nil
	}))
	mux.HandleFunc("POST /api/release", func(w http.ResponseWriter, _ *http.Request) {
		s.fw.use("")
		s.refresh()
		ok(w)
	})
	manager := &den.Manager{Engine: s.engine, Version: s.version, Log: func(string, ...any) {}}
	mux.HandleFunc("POST /api/start", s.action(manager.Start))
	mux.HandleFunc("POST /api/stop", s.action(manager.Stop))
	return s.protect(mux)
}

// protect keeps other web pages away from the API. Browsers let any page send
// requests to localhost, and a page can point its own domain at 127.0.0.1, so
// both the Host and the Origin have to be ours.
func (s *server) protect(next http.Handler) http.Handler {
	hosts := map[string]bool{}
	for _, h := range []string{"localhost", "127.0.0.1", "[::1]"} {
		hosts[fmt.Sprintf("%s:%d", h, s.port)] = true
		if s.port == 80 { // browsers leave it out
			hosts[h] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if !s.allowed(r) {
			s.refresh() // a user's first den can be newer than the last look
			if !s.allowed(r) {
				fail(w, http.StatusForbidden, errors.New("this dashboard belongs to another user of this machine"))
				return
			}
		}
		if !hosts[r.Host] {
			fail(w, http.StatusForbidden, errors.New("unexpected Host header"))
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
			fail(w, http.StatusForbidden, errors.New("requests from other pages are not allowed"))
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("Content-Type") != "application/json" {
			fail(w, http.StatusUnsupportedMediaType, errors.New("send application/json"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// action wraps a change to one den named in the request body.
func (s *server) action(do func(context.Context, den.Den) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Den string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, errors.New("the body must be {\"den\": \"NAME\"}"))
			return
		}
		dens, err := den.List(r.Context(), s.engine)
		if err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}
		d, found := den.ByName(dens, body.Den)
		if !found {
			fail(w, http.StatusNotFound, fmt.Errorf("there is no den named %q", body.Den))
			return
		}
		// A page that is closed must not leave a den half stopped.
		if err := do(context.WithoutCancel(r.Context()), d); err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		s.refresh()
		ok(w)
	}
}

func (s *server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.fw.mu.Lock()
	end, found := s.fw.dens[q.Get("den")]
	s.fw.mu.Unlock()
	if !found {
		fail(w, http.StatusNotFound, errors.New("the den is not running"))
		return
	}
	res, err := callDen(r.Context(), end, "GET",
		"/v1/logs?"+url.Values{"container": {q.Get("container")}, "tail": {q.Get("tail")}}.Encode(), nil)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	for {
		s.mu.Lock()
		raw, changed := s.raw, s.changed
		s.mu.Unlock()
		if raw != nil {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		case <-time.After(25 * time.Second): // resend, so dead connections are noticed
		}
	}
}

func ok(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": strings.TrimSpace(err.Error())})
}
