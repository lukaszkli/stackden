package inside

import (
	"bufio"
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/engine"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

// Look collects what runs in this den.
func Look(ctx context.Context, e *engine.Client) (api.Inside, error) {
	in := api.Inside{Services: []api.Service{}, Processes: []api.Process{}, Jobs: Jobs(), Memory: memory(),
		DirID: api.DirID(os.Getenv(api.EnvDir))}
	var st syscall.Stat_t
	in.DirGone = syscall.Stat(os.Getenv(api.EnvDir), &st) != nil || st.Nlink == 0
	if r, ok := gitinfo.Find(os.Getenv(api.EnvDir)); ok {
		in.Branch = r.Branch()
	}
	cs, err := e.Containers(ctx)
	if err != nil {
		return in, err
	}
	taken := map[int]bool{api.InsidePort: true}
	for _, c := range cs {
		s := service(c)
		for _, p := range s.Ports {
			taken[p.Port] = true
		}
		in.Services = append(in.Services, s)
	}
	sort.Slice(in.Services, func(i, j int) bool { return in.Services[i].Name < in.Services[j].Name })
	in.Processes = append(in.Processes, processes(taken)...)
	return in, nil
}

func service(c engine.Container) api.Service {
	s := api.Service{Name: c.Name(), Container: c.Name(), Image: c.Image, State: c.State, Status: c.Status,
		Project: c.Labels["com.docker.compose.project"]}
	if n := c.Labels["com.docker.compose.service"]; n != "" && !strings.EqualFold(c.Labels["com.docker.compose.oneoff"], "true") {
		s.Name = n
		if num := c.Labels["com.docker.compose.container-number"]; num != "" && num != "1" {
			s.Name += "-" + num
		}
	}
	for text, health := range map[string]string{"(healthy)": "healthy", "(unhealthy)": "unhealthy", "(health: starting)": "starting"} {
		if strings.Contains(c.Status, text) {
			s.Health = health
		}
	}
	seen := map[int]bool{}
	for _, p := range c.Ports {
		if c.State != "running" && c.State != "paused" {
			break // after a crash, Docker still lists the ports of dead containers
		}
		if p.PublicPort != 0 && p.Type == "tcp" && !seen[p.PublicPort] {
			seen[p.PublicPort] = true
			s.Ports = append(s.Ports, api.Port{Port: p.PublicPort, Target: p.PrivatePort})
		}
	}
	sort.Slice(s.Ports, func(i, j int) bool { return s.Ports[i].Port < s.Ports[j].Port })
	return s
}

// firstEphemeral is where the kernel starts handing out temporary ports. What
// listens above it (editor servers, debuggers) is not something to open.
const firstEphemeral = 32768

// processes lists programs that listen without being containers, such as a dev
// server started directly in the den.
func processes(taken map[int]bool) []api.Process {
	inodes := map[string]int{}
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		for inode, port := range listening(f) {
			if port < firstEphemeral && !taken[port] {
				inodes[inode] = port
			}
		}
	}
	if len(inodes) == 0 {
		return nil
	}
	names := map[int]string{}
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/[0-9]*")
	for _, fd := range fds {
		link, err := os.Readlink(fd)
		if err != nil {
			continue
		}
		inode, ok := strings.CutPrefix(link, "socket:[")
		if !ok {
			continue
		}
		if port, ok := inodes[strings.TrimSuffix(inode, "]")]; ok && names[port] == "" {
			comm, _ := os.ReadFile("/proc/" + strings.Split(fd, "/")[2] + "/comm")
			names[port] = strings.TrimSpace(string(comm))
		}
	}
	var out []api.Process
	for port, name := range names {
		switch name {
		case "docker-proxy", "dockerd", "containerd", "stackden":
			continue
		}
		out = append(out, api.Process{Name: name, Port: api.Port{Port: port}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port.Port < out[j].Port.Port })
	return out
}

// listening parses a /proc/net/tcp table into socket inode -> port.
func listening(path string) map[string]int {
	out := map[string]int{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if inode, port, ok := parseListen(sc.Text()); ok {
			out[inode] = port
		}
	}
	return out
}

func parseListen(line string) (inode string, port int, ok bool) {
	const stateListen = "0A"
	f := strings.Fields(line)
	if len(f) < 10 || f[3] != stateListen {
		return "", 0, false
	}
	_, hexPort, found := strings.Cut(f[1], ":")
	raw, err := hex.DecodeString(hexPort)
	if !found || err != nil || len(raw) != 2 {
		return "", 0, false
	}
	return f[9], int(raw[0])<<8 | int(raw[1]), true
}

// memory is what the whole den uses, without page cache the kernel can drop.
func memory() int64 {
	raw, err := os.ReadFile("/sys/fs/cgroup/memory.current")
	if err != nil {
		return 0
	}
	used, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	stat, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	for line := range strings.Lines(string(stat)) {
		if f := strings.Fields(line); len(f) == 2 && (f[0] == "inactive_file" || f[0] == "active_file") {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			used -= n
		}
	}
	const round = 10 << 20 // small changes are not news
	return max(used, 0) / round * round
}
