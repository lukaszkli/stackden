// Package engine is a small client for the Docker Engine API over a unix
// socket. Reads and lifecycle calls go through it because they are fast enough
// for hooks and polling; anything interactive uses the docker CLI instead.
package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const defaultSocket = "/var/run/docker.sock"

// ErrNotFound is returned when the requested object does not exist.
var ErrNotFound = errors.New("not found")

// Client talks to one Docker daemon.
type Client struct {
	Socket string
	http   *http.Client
}

// New returns a client for the given socket path.
func New(socket string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return &Client{Socket: socket, http: &http.Client{Transport: &http.Transport{DialContext: dial}}}
}

// FromEnv finds the daemon the docker CLI would use: DOCKER_HOST first, then the
// current docker context, then the default socket.
func FromEnv() (*Client, error) {
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		if name := currentContext(); name != "" && name != "default" {
			out, err := exec.Command("docker", "context", "inspect", name, "--format", "{{.Endpoints.docker.Host}}").Output()
			if err != nil {
				return nil, fmt.Errorf("cannot read docker context %q", name)
			}
			host = strings.TrimSpace(string(out))
		}
	}
	if host == "" {
		return New(defaultSocket), nil
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return nil, fmt.Errorf("the Docker daemon at %s is remote; stackden needs a local one", host)
	}
	return New(path), nil
}

func currentContext() string {
	if v := os.Getenv("DOCKER_CONTEXT"); v != "" {
		return v
	}
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".docker")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		CurrentContext string `json:"currentContext"`
	}
	_ = json.Unmarshal(raw, &cfg)
	return cfg.CurrentContext
}

// Do sends a request and decodes a JSON answer into out when out is not nil.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	res, err := c.raw(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (c *Client) raw(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://docker" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 400 {
		return res, nil
	}
	defer res.Body.Close()
	var e struct{ Message string }
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&e)
	if res.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, e.Message)
	}
	return nil, fmt.Errorf("docker: %s", e.Message)
}

// Ping reports whether the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.Do(ctx, "GET", "/_ping", nil, nil, nil)
}

// Info is the part of `docker info` that stackden reads.
type Info struct {
	ServerVersion   string
	OperatingSystem string
	CgroupVersion   string
	DockerRootDir   string
	SecurityOptions []string
}

func (c *Client) Info(ctx context.Context) (Info, error) {
	var i Info
	err := c.Do(ctx, "GET", "/info", nil, nil, &i)
	return i, err
}

// Port is one published port of a container.
type Port struct {
	IP          string
	PrivatePort int
	PublicPort  int
	Type        string
}

// Container is one row of the container list.
type Container struct {
	ID              string `json:"Id"`
	Names           []string
	Image           string
	ImageID         string
	Labels          map[string]string
	State           string
	Status          string
	Created         int64 // unix time
	Ports           []Port
	Mounts          []struct{ Type, Source string }
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
}

// Name returns the container name without the leading slash.
func (c Container) Name() string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

func labelFilter(labels []string) url.Values {
	if len(labels) == 0 {
		return url.Values{}
	}
	f, _ := json.Marshal(map[string][]string{"label": labels})
	return url.Values{"filters": {string(f)}}
}

// Containers lists containers in every state that carry all the given labels.
func (c *Client) Containers(ctx context.Context, labels ...string) ([]Container, error) {
	q := labelFilter(labels)
	q.Set("all", "1")
	var out []Container
	err := c.Do(ctx, "GET", "/containers/json", q, nil, &out)
	return out, err
}

// Created calls f with the labels of every container that is made from now on and
// carries the given one. It returns when the connection ends.
func (c *Client) Created(ctx context.Context, label string, f func(labels map[string]string)) error {
	filters, _ := json.Marshal(map[string][]string{"type": {"container"}, "event": {"create"}, "label": {label}})
	res, err := c.raw(ctx, "GET", "/events", url.Values{"filters": {string(filters)}}, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	for events := json.NewDecoder(res.Body); ; {
		var e struct {
			Actor struct{ Attributes map[string]string }
		}
		if err := events.Decode(&e); err != nil {
			return err
		}
		f(e.Actor.Attributes)
	}
}

// Volume is a named volume.
type Volume struct {
	Name   string
	Labels map[string]string
}

func (c *Client) Volumes(ctx context.Context, labels ...string) ([]Volume, error) {
	var out struct{ Volumes []Volume }
	err := c.Do(ctx, "GET", "/volumes", labelFilter(labels), nil, &out)
	return out.Volumes, err
}

func (c *Client) Volume(ctx context.Context, name string) (Volume, error) {
	var v Volume
	err := c.Do(ctx, "GET", "/volumes/"+url.PathEscape(name), nil, nil, &v)
	return v, err
}

func (c *Client) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	return c.Do(ctx, "POST", "/volumes/create", nil, map[string]any{"Name": name, "Labels": labels}, nil)
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return c.Do(ctx, "DELETE", "/volumes/"+url.PathEscape(name), nil, nil, nil)
}

func (c *Client) Start(ctx context.Context, id string) error {
	return c.Do(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
}

// Rename gives a container another name.
func (c *Client) Rename(ctx context.Context, id, name string) error {
	return c.Do(ctx, "POST", "/containers/"+id+"/rename", url.Values{"name": {name}}, nil, nil)
}

// Stop asks the container to stop and waits up to grace before it is killed.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"t": {fmt.Sprint(int(grace.Seconds()))}}
	return c.Do(ctx, "POST", "/containers/"+id+"/stop", q, nil, nil)
}

func (c *Client) Remove(ctx context.Context, id string) error {
	return c.Do(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
}

// Label returns one label of a container, or ErrNotFound without the container.
func (c *Client) Label(ctx context.Context, id, label string) (string, error) {
	var out struct {
		Config struct{ Labels map[string]string }
	}
	err := c.Do(ctx, "GET", "/containers/"+id+"/json", nil, nil, &out)
	return out.Config.Labels[label], err
}

// State is the runtime state of one container.
type State struct {
	Status    string
	Running   bool
	ExitCode  int
	StartedAt string
}

func (c *Client) State(ctx context.Context, id string) (State, int, error) {
	var out struct {
		State        State
		RestartCount int
	}
	err := c.Do(ctx, "GET", "/containers/"+id+"/json", nil, nil, &out)
	return out.State, out.RestartCount, err
}

// ImageID resolves an image reference to its ID, or ErrNotFound.
func (c *Client) ImageID(ctx context.Context, ref string) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.Do(ctx, "GET", "/images/"+ref+"/json", nil, nil, &out)
	return out.ID, err
}

// Logs returns recent output of a container, both streams interleaved.
// since is a unix timestamp or an RFC 3339 time; empty means no limit.
func (c *Client) Logs(ctx context.Context, id string, tail int, since string) (string, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {fmt.Sprint(tail)}}
	if since != "" {
		q.Set("since", since)
	}
	// The name can come from a web request, so it must stay one path segment.
	res, err := c.raw(ctx, "GET", "/containers/"+url.PathEscape(id)+"/logs", q, nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if strings.Contains(res.Header.Get("Content-Type"), "raw-stream") {
		return string(data), nil
	}
	return demux(data), nil
}

// demux strips the 8-byte frame headers Docker puts around non-TTY log output.
func demux(data []byte) string {
	var out strings.Builder
	for len(data) >= 8 && data[0] <= 2 && data[1] == 0 && data[2] == 0 && data[3] == 0 {
		n := int(binary.BigEndian.Uint32(data[4:8]))
		data = data[8:]
		if n > len(data) {
			n = len(data)
		}
		out.Write(data[:n])
		data = data[n:]
	}
	out.Write(data)
	return out.String()
}
