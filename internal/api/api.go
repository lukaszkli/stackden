// Package api holds the data types shared by the CLI, the dashboard and the
// process running inside each den.
package api

import (
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Labels and names. Every Docker object stackden creates carries LabelDen or
// LabelRole, and nothing without them is ever modified.
const (
	LabelDen     = "stackden.den"
	LabelDir     = "stackden.dir"
	LabelSpec    = "stackden.spec"
	LabelVersion = "stackden.version"
	LabelRole    = "stackden.role"
	LabelKind    = "stackden.kind"    // on volumes: data or home
	LabelCopying = "stackden.copying" // on a copy container: the source den

	Network    = "stackden"
	Dashboard  = "stackden-dash"
	InsidePort = 7717 // the den's own API, on the stackden network

	EnvName    = "STACKDEN_NAME"
	EnvDir     = "STACKDEN_DIR"
	EnvToken   = "STACKDEN_TOKEN"
	EnvProject = "STACKDEN_PROJECT" // see inside.Compose

	// ReadyLine is what the den prints once its Docker daemon is usable.
	ReadyLine = "den ready"
)

// Port is one TCP port reachable inside a den.
type Port struct {
	Port     int    `json:"port"`                // port number inside the den
	Target   int    `json:"target,omitempty"`    // port inside the service's container
	HostPort int    `json:"host_port,omitempty"` // fixed host port
	Original bool   `json:"original"`            // also reachable on the host under Port
	Busy     string `json:"busy,omitempty"`      // why the original port is not available
	URL      string `json:"url,omitempty"`
}

// Service is a container of the stack inside a den.
type Service struct {
	Name      string `json:"name"`
	Project   string `json:"project,omitempty"`
	Container string `json:"container"`
	Image     string `json:"image"`
	State     string `json:"state"`            // running, exited, restarting, ...
	Health    string `json:"health,omitempty"` // healthy, unhealthy, starting
	Status    string `json:"status"`           // Docker's own wording
	Ports     []Port `json:"ports,omitempty"`
}

// Process is something listening in the den without being a container.
type Process struct {
	Name string `json:"name"`
	Port Port   `json:"port"`
}

// Job is a detached command.
type Job struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	State    string `json:"state"` // running, done, failed, stopped, lost
	ExitCode *int   `json:"exit_code,omitempty"`
	Started  string `json:"started"`
	Ended    string `json:"ended,omitempty"`
}

// Inside is what a running den reports about itself.
type Inside struct {
	Services  []Service `json:"services"`
	Processes []Process `json:"processes"`
	Jobs      []Job     `json:"jobs"`
	Memory    int64     `json:"memory"` // bytes in use, page cache excluded
	Branch    string    `json:"branch,omitempty"`
	DirID     string    `json:"dir_id,omitempty"`   // see DirID
	DirGone   bool      `json:"dir_gone,omitempty"` // the directory was deleted, not just moved
}

// Clone copies the parts the dashboard fills in.
func (i Inside) Clone() Inside {
	i.Processes = slices.Clone(i.Processes)
	i.Services = slices.Clone(i.Services)
	for n := range i.Services {
		i.Services[n].Ports = slices.Clone(i.Services[n].Ports)
	}
	return i
}

// DirID identifies a directory itself rather than its path. A running den keeps
// the directory it was started with, also when another one takes its place, and a
// directory that is moved keeps its id.
func DirID(dir string) string {
	var st unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, dir, 0, unix.STATX_INO|unix.STATX_BTIME, &st) != nil {
		return ""
	}
	if st.Mask&unix.STATX_BTIME == 0 {
		return fmt.Sprintf("%d:%d:%d", st.Dev_major, st.Dev_minor, st.Ino)
	}
	return fmt.Sprintf("%d@%d.%09d", st.Ino, st.Btime.Sec, st.Btime.Nsec)
}

// LastingID is the DirID if it can still be trusted much later. Inode numbers are
// used again and devices get other numbers when the machine starts, so that takes a
// file system which knows when a directory was made. Otherwise it is empty.
func LastingID(dir string) string {
	if id := DirID(dir); strings.Contains(id, "@") {
		return id
	}
	return ""
}

// Den is one den as shown to people and agents.
type Den struct {
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	State    string `json:"state"`              // running, starting, stopping, stopped, restarting
	Outdated bool   `json:"outdated,omitempty"` // runs an older image than the current one
	Missing  bool   `json:"missing,omitempty"`  // its directory is gone
	Error    string `json:"error,omitempty"`
	Inside
}

// Counts returns how many services run and how many exist.
func (i Inside) Counts() (running, total int) {
	for _, s := range i.Services {
		total++
		if s.State == "running" {
			running++
		}
	}
	return running, total
}

// Disk is the free space of the disk that fills up first.
type Disk struct {
	Name  string `json:"name"`
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
}

// State is everything the dashboard knows.
type State struct {
	Version string `json:"version"`
	Active  string `json:"active"` // the den that owns the original ports
	Dens    []Den  `json:"dens"`
	Disk    *Disk  `json:"disk,omitempty"`
}
