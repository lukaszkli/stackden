package inside

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/engine"
)

// serveAPI answers the dashboard. The token keeps containers inside the den from
// using the forwarder to reach ports that were published on loopback only.
func serveAPI(e *engine.Client) error {
	token := []byte("Bearer " + os.Getenv(api.EnvToken))
	if len(token) < 20 {
		return fmt.Errorf("%s is not set", api.EnvToken)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) {
		in, err := Look(r.Context(), e)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(in)
	})
	mux.HandleFunc("GET /v1/logs", func(w http.ResponseWriter, r *http.Request) {
		tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
		text, err := e.Logs(r.Context(), r.URL.Query().Get("container"), min(max(tail, 1), 5000), "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(text))
	})
	mux.HandleFunc("PUT /v1/urls", func(w http.ResponseWriter, r *http.Request) {
		var urls map[int]string
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&urls); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(urls)
		if err := os.WriteFile(urlsFile, raw, 0o644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /v1/forward", forward)
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", api.InsidePort))
	if err != nil {
		return err
	}
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), token) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mux.ServeHTTP(w, r)
		}),
	}
	go func() { _ = srv.Serve(l) }()
	return nil
}

// forward turns the HTTP connection into a raw one to a port of this den. It
// connects over loopback, so ports published on 127.0.0.1 only work as well.
func forward(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, "bad port", http.StatusBadRequest)
		return
	}
	up, err := dialLocal(port)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		up.Close()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")); err != nil {
		conn.Close()
		up.Close()
		return
	}
	if n := buf.Reader.Buffered(); n > 0 {
		early, _ := buf.Reader.Peek(n)
		_, _ = up.Write(early)
	}
	Splice(conn, up)
}

func dialLocal(port int) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		if c6, err6 := net.DialTimeout("tcp", fmt.Sprintf("[::1]:%d", port), 5*time.Second); err6 == nil {
			return c6, nil
		}
	}
	return c, err
}

// urlsFile holds the host addresses of this den's ports, as told by the dashboard.
const urlsFile = runDir + "/urls.json"

// AddURLs fills in the host addresses known inside the den.
func AddURLs(in *api.Inside) {
	var urls map[int]string
	raw, err := os.ReadFile(urlsFile)
	if err != nil || json.Unmarshal(raw, &urls) != nil {
		return
	}
	for i := range in.Services {
		for j := range in.Services[i].Ports {
			p := &in.Services[i].Ports[j]
			p.URL = urls[p.Port]
		}
	}
	for i := range in.Processes {
		p := &in.Processes[i].Port
		p.URL = urls[p.Port]
	}
}
