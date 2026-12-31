package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/config"
	"github.com/lukaszkli/stackden/internal/dash"
	"github.com/lukaszkli/stackden/internal/den"
)

// view is a den together with what only the whole machine's state tells.
type view struct {
	api.Den
	Active    bool   `json:"active"` // owns the original port numbers
	Dashboard string `json:"dashboard,omitempty"`

	owner    string // the den that owns the original ports, if any
	away     bool   // commands need the den's name, because the user is elsewhere
	replaced bool   // another directory has taken the place of the den's
	remade   bool   // git has made the directory again since the den started
}

// look collects the state of all dens, from the dashboard when it runs and from
// the dens themselves otherwise. The second case has no host addresses.
func (a *app) look() (api.State, string, error) {
	d, _, err := a.findDash()
	if err == nil {
		st, serr := d.state(a.ctx)
		if serr == nil {
			return st, d.url(), nil
		}
		err = serr
	}
	dens, lerr := den.List(a.ctx, a.engine)
	if lerr != nil {
		return api.State{}, "", lerr
	}
	st := api.State{Version: a.version, Dens: make([]api.Den, len(dens))}
	var wg sync.WaitGroup
	for i, d := range dens {
		st.Dens[i] = dash.Describe(d, "")
		if d.State == "running" {
			wg.Go(func() { _ = a.inspect(d, &st.Dens[i].Inside) })
		}
	}
	wg.Wait()
	if len(dens) > 0 && !errors.Is(err, errNoDash) {
		note("warning: %v", err)
	}
	return st, "", nil
}

// inspect asks a den directly, without the dashboard.
func (a *app) inspect(d den.Den, in *api.Inside) error {
	out, err := a.docker("exec", d.ID, "stackden", "_state").Output()
	if err != nil {
		return err
	}
	return json.Unmarshal(out, in)
}

func (a *app) view(name string) (view, error) {
	st, url, err := a.look()
	if err != nil {
		return view{}, err
	}
	for _, d := range st.Dens {
		if d.Name == name {
			h := home(name, d.Dir)
			d.Missing = h.Missing()
			return view{Den: d, Active: st.Active == name, Dashboard: url, owner: st.Active, away: !a.isHere(name), replaced: h.Away(), remade: h.Remade()}, nil
		}
	}
	return view{}, fmt.Errorf("den %q disappeared", name)
}

func missing(dir string) bool {
	_, err := os.Stat(dir)
	return errors.Is(err, os.ErrNotExist)
}

func (a *app) status(args []string) error {
	f := flags("status [DEN] [--json]", "Show what runs in a den, on which URLs, and what to do next.")
	asJSON := f.Bool("json", false, "print JSON")
	pos, err := parse(f, args, 1)
	if err != nil {
		return err
	}
	var v view
	if inDen() {
		v, err = insideView()
	} else {
		var d den.Den
		if d, err = a.find(first(pos)); err == nil {
			v, err = a.view(d.Name)
		}
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(v)
	}
	v.print(os.Stdout)
	return nil
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// insideView is the status as seen by someone who works inside the den.
func insideView() (view, error) {
	v := view{Den: api.Den{Name: os.Getenv(api.EnvName), Dir: os.Getenv(api.EnvDir), State: "running"}}
	out, err := exec.Command("sudo", "--non-interactive", "stackden", "_state").Output()
	if err != nil {
		return v, fmt.Errorf("cannot read the state of this den: %w", err)
	}
	return v, json.Unmarshal(out, &v.Inside)
}

func (v view) print(w io.Writer) {
	head := []string{v.Name, v.State}
	if v.Branch != "" {
		head = append(head, "branch "+v.Branch)
	}
	fmt.Fprintf(w, "%s  %s\n", strings.Join(head, "  "), v.Dir)
	if len(v.Services)+len(v.Processes) > 0 {
		tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "\nSERVICE\tSTATE\tOPEN ON THIS MACHINE\tPORT IN THE DEN")
		for _, s := range v.Services {
			rows(tw, s.Name, serviceState(s), s.Ports)
		}
		for _, p := range v.Processes {
			rows(tw, p.Name, "process", []api.Port{p.Port})
		}
		tw.Flush()
	}
	running := 0
	for _, j := range v.Jobs {
		if j.State == "running" {
			running++
			if running == 1 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "job %s is running: %s\n", j.Name, j.Command)
		}
	}
	if hints := v.hints(); len(hints) > 0 {
		fmt.Fprintln(w)
		for _, h := range hints {
			fmt.Fprintln(w, h)
		}
	}
}

func rows(w io.Writer, name, state string, ports []api.Port) {
	if len(ports) == 0 {
		fmt.Fprintf(w, "%s\t%s\t\t\n", name, state)
	}
	for _, p := range ports {
		url := p.URL
		if url == "" {
			url = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", name, state, url, p.Port)
		name, state = "", ""
	}
}

func serviceState(s api.Service) string {
	switch {
	case s.Health == "starting":
		return "starting"
	case s.Health != "":
		return s.Health
	case s.State == "exited":
		// Docker words it "Exited (1) 5 minutes ago".
		if code, _, ok := strings.Cut(strings.TrimPrefix(s.Status, "Exited ("), ")"); ok && code != s.Status {
			return "exited (" + code + ")"
		}
	}
	return s.State
}

// broken reports whether a service is in a state somebody should look at.
func broken(s api.Service) bool {
	return s.Health == "unhealthy" || s.State == "restarting" || s.State == "dead" ||
		s.State == "exited" && serviceState(s) != "exited (0)"
}

// signalled reports whether a service was ended from outside, as in a shutdown.
// Docker reports 255 after a crash of the den.
func signalled(s api.Service) bool {
	state := serviceState(s)
	return state == "exited (143)" || state == "exited (137)" || state == "exited (255)"
}

// hints says what is wrong or could be done next, most important first.
func (v view) hints() []string {
	var h []string
	add := func(format string, args ...any) { h = append(h, fmt.Sprintf(format, args...)) }
	up, name, of := "stackden up", "", ""
	if v.away {
		up, name, of = "stackden up "+quote(v.Dir), " "+v.Name, " --den "+v.Name
	}
	if v.Missing {
		add("Its directory is gone. If you moved the project, run this in the new place: stackden up --name %s --adopt", v.Name)
		return h
	}
	if v.replaced && !v.DirGone {
		add("Its directory was replaced: the den was made for another one that was here before. Settle that first: %s", up)
		return h
	}
	switch v.State {
	case "stopped":
		add("The den is stopped. Start it and its stack: %s", up)
		return h
	case "stopping":
		add("The den is shutting down.")
		return h
	case "restarting":
		add("The den keeps restarting. Its log: stackden logs --den %s", v.Name)
		return h
	case "starting":
		add("The den is starting. Ask again in a few seconds.")
		return h
	}
	if v.remade || v.DirID != "" && !inDen() && v.DirID != api.DirID(v.Dir) {
		add("Its directory was replaced since the den started, and the den still has the old one. Fix that: %s", up)
	}
	running, total := v.Counts()
	restarting := false
	for _, s := range v.Services {
		// After a restart of the den, all services are down because of a signal. That
		// is no reason to read their logs.
		if broken(s) && (running > 0 || !signalled(s)) {
			add("%s is %s. Its log: stackden logs%s %s", s.Name, serviceState(s), of, s.Name)
			restarting = restarting || s.State == "restarting"
		}
	}
	switch {
	case total == 0 && !v.hasStack():
		add("No compose file in the project directory. If it has another name, set `up` in %s: up = \"docker compose -f FILE up -d\"", config.FileName)
	case total == 0:
		add("No containers yet. Bring the stack up: %s", up)
	case running == 0 && !restarting:
		add("The stack is down. Bring it up: %s", up)
	}
	var shifted, busy []string
	for _, p := range v.ports() {
		if !p.Original {
			shifted = append(shifted, strconv.Itoa(p.Port))
		}
		if p.Busy != "" {
			busy = append(busy, p.Busy)
		}
	}
	switch {
	case inDen():
	case v.Dashboard == "" && len(shifted) > 0:
		add("The dashboard is off, so no port is reachable from this machine. Start it: stackden dash")
	case v.Active && len(busy) > 0:
		add("%s; the address above works.", strings.Join(busy, "; "))
	case !v.Active && len(shifted) > 0:
		owner := "Nobody uses"
		if v.owner != "" {
			owner = fmt.Sprintf("Den %q has", v.owner)
		}
		add("%s the original port numbers. Move them here: stackden use%s", owner, name)
	}
	if v.Outdated {
		add("The den runs an older image. When convenient: stackden upgrade%s", name)
	}
	return h
}

// hasStack reports whether `stackden up` has something to start.
func (v view) hasStack() bool {
	if config.ComposeFile(v.Dir) != "" {
		return true
	}
	cfg, err := config.Load(v.Dir)
	return err != nil || cfg.Up != ""
}

func (v view) ports() []api.Port {
	var out []api.Port
	for _, s := range v.Services {
		out = append(out, s.Ports...)
	}
	for _, p := range v.Processes {
		out = append(out, p.Port)
	}
	return out
}

func (a *app) list(args []string) error {
	f := flags("ls [--json] [--size]", "List all dens on this machine.")
	asJSON := f.Bool("json", false, "print JSON")
	size := f.Bool("size", false, "measure the disk space of running dens (slow)")
	if _, err := parse(f, args, 0); err != nil {
		return err
	}
	st, url, err := a.look()
	if err != nil {
		return err
	}
	dens, err := den.List(a.ctx, a.engine)
	if err != nil {
		return err
	}
	left, err := a.leftovers(dens)
	if err != nil {
		return err
	}
	where := map[string]den.Home{}
	for _, h := range homes(dens, left) {
		where[h.Name] = h
	}
	for i, d := range st.Dens {
		st.Dens[i].Missing = where[d.Name].Missing()
	}
	if *asJSON {
		return printJSON(struct {
			api.State
			Dashboard string         `json:"dashboard,omitempty"`
			Leftovers []den.Leftover `json:"leftovers,omitempty"`
		}{st, url, left})
	}
	if len(st.Dens) == 0 && len(left) == 0 {
		fmt.Println("No dens yet. In a project with a compose file, run: stackden up")
		return nil
	}
	if len(st.Dens) > 0 {
		sizes := map[string]string{}
		if *size {
			sizes = a.sizes(dens)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		head := "DEN\tSTATE\tSERVICES\tMEMORY\tBRANCH\tDIRECTORY"
		if *size {
			head += "\tDISK"
		}
		fmt.Fprintln(tw, head)
		for _, d := range st.Dens {
			name, services, mem, dir := d.Name, "", "", d.Dir
			if d.Name == st.Active {
				name += " *"
			}
			if d.State == "running" {
				up, total := d.Counts()
				services = fmt.Sprintf("%d of %d up", up, total)
				mem = bytesText(uint64(d.Memory))
			}
			if d.Missing {
				dir += " (gone)"
			} else if where[d.Name].Away() {
				dir += " (replaced)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s", name, d.State, services, mem, d.Branch, dir)
			if *size {
				fmt.Fprintf(tw, "\t%s", sizes[d.Name])
			}
			fmt.Fprintln(tw)
		}
		tw.Flush()
		if st.Active != "" {
			fmt.Println("\n* has the original port numbers")
		}
	}
	for _, l := range left {
		again := fmt.Sprintf("stackden up --name %s` there", l.Name)
		switch f := den.Locate(homes(dens, left), l.Dir); {
		case where[l.Name].Missing():
			again = fmt.Sprintf("stackden up --name %s --adopt` in its new place", l.Name)
		case where[l.Name].Away():
			again = fmt.Sprintf("stackden up --name %s --adopt` there", l.Name)
		case f.Name == l.Name && len(f.Rival) == 0:
			again = "stackden up` there"
		}
		fmt.Printf("\nKept data of removed den %q (%s). `%s uses it again; `stackden rm --purge %s` deletes it.\n", l.Name, l.Dir, again, l.Name)
	}
	return nil
}

func (a *app) sizes(dens []den.Den) map[string]string {
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range dens {
		if d.State != "running" {
			continue
		}
		wg.Go(func() {
			raw, err := a.docker("exec", d.ID, "du", "-skxc", "/var/lib/docker", "/home/dev").Output()
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			kb, perr := strconv.ParseUint(first(strings.Fields(lines[len(lines)-1])), 10, 64)
			if err != nil && perr != nil {
				return
			}
			mu.Lock()
			out[d.Name] = bytesText(kb << 10)
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

func bytesText(n uint64) string {
	switch {
	case n == 0:
		return "-"
	case n >= 10<<30:
		return fmt.Sprintf("%d GB", n>>30)
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%d MB", n>>20)
}

// young reports whether a container started so recently that it may be about to
// crash. Without a health check, it counts as running until it does.
func young(s api.Service) bool {
	return s.State == "running" && s.Health == "" && (strings.HasPrefix(s.Status, "Up Less than") || s.Status == "Up 1 second")
}

// settle waits until no service is still running its first health checks or has
// only just started.
func (a *app) settle(name string, limit time.Duration) (view, error) {
	deadline := time.Now().Add(limit)
	for {
		v, err := a.view(name)
		if err != nil || time.Now().After(deadline) {
			return v, err
		}
		waiting := v.State == "starting"
		for _, s := range v.Services {
			waiting = waiting || s.Health == "starting" || s.State == "created" || young(s)
		}
		if !waiting {
			return v, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}
