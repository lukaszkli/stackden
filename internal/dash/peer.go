package dash

import (
	"bufio"
	"context"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
)

// The dashboard can stop dens and read logs, and every user and service on the
// machine can connect to localhost. The kernel lists each local connection with
// the user who owns it, so the dashboard serves the people who have dens here and
// nobody else, without a password.

// unknownPeer means the connection does not belong to a process of this machine.
// In WSL's mirrored network mode, that is a browser on the Windows side.
const unknownPeer = -1

type peerKey struct{}

// withPeer remembers who opened a connection.
func withPeer(ctx context.Context, c net.Conn) context.Context {
	uid := unknownPeer
	from, ok1 := c.RemoteAddr().(*net.TCPAddr)
	to, ok2 := c.LocalAddr().(*net.TCPAddr)
	if ok1 && ok2 {
		uid = peerUID(from, to)
	}
	return context.WithValue(ctx, peerKey{}, uid)
}

// closedPeer is a connection whose other end is gone or half closed. Its owner can
// no longer be told, so it gets nothing.
const closedPeer = -2

func peerUID(from, to *net.TCPAddr) int {
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		uid := findPeer(bufio.NewScanner(f), from, to)
		f.Close()
		if uid != unknownPeer {
			return uid
		}
	}
	return unknownPeer
}

// findPeer looks for the client's end of a connection in a /proc/net/tcp table.
func findPeer(table *bufio.Scanner, from, to *net.TCPAddr) int {
	const established = "01"
	for table.Scan() {
		f := strings.Fields(table.Text())
		if len(f) < 10 || !sameAddr(f[1], from) || !sameAddr(f[2], to) {
			continue
		}
		uid, err := strconv.Atoi(f[7])
		// Without an inode no process owns the socket any more, and the uid column
		// says 0, which must not pass for root.
		if err != nil || f[3] != established || f[9] == "0" {
			return closedPeer
		}
		return uid
	}
	return unknownPeer
}

// sameAddr compares an address with its form in /proc: 32-bit words in host byte
// order, then the port.
func sameAddr(field string, a *net.TCPAddr) bool {
	host, port, ok := strings.Cut(field, ":")
	raw, err := hex.DecodeString(host)
	n, perr := strconv.ParseUint(port, 16, 16)
	if !ok || err != nil || perr != nil || len(raw)%4 != 0 || int(n) != a.Port {
		return false
	}
	for word := range slices.Chunk(raw, 4) {
		slices.Reverse(word)
	}
	return net.IP(raw).Equal(a.IP)
}

// allowed reports whether a request comes from someone who may use the dashboard.
func (s *server) allowed(r *http.Request) bool {
	uid, ok := r.Context().Value(peerKey{}).(int)
	switch {
	case !ok || uid == closedPeer:
		return false
	case uid == unknownPeer:
		return s.wsl
	case uid == 0 || uid == s.uid:
		return true
	}
	return s.hasDen(uid)
}

func (s *server) hasDen(uid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owners[uid]
}
