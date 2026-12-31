package inside

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// The den's own resolver only listens on loopback, which containers inside the
// den cannot reach; Docker would silently fall back to 8.8.8.8 and miss names
// that only the user's network knows. This relay offers the resolver on the
// inner bridge instead (see "dns" in image/daemon.json).
const dnsAddr = "10.89.0.1:53"

func serveDNS() (stop func(), err error) {
	upstream := resolver()
	// The bridge appears only once dockerd runs, but containers may start before
	// anything else happens, so bind the address ahead of time.
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		const ipFreebind = 15
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipFreebind, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	udp, err := lc.ListenPacket(context.Background(), "udp4", dnsAddr)
	if err != nil {
		return nil, err
	}
	tcp, err := lc.Listen(context.Background(), "tcp4", dnsAddr)
	if err != nil {
		udp.Close()
		return nil, err
	}
	go relayUDP(udp, upstream)
	go func() {
		for {
			c, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.DialTimeout("tcp", upstream, 5*time.Second)
				if err != nil {
					c.Close()
					return
				}
				Splice(c, up)
			}()
		}
	}()
	return func() { udp.Close(); tcp.Close() }, nil
}

func relayUDP(conn net.PacketConn, upstream string) {
	buf := make([]byte, 65535)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		query := append([]byte(nil), buf[:n]...)
		go func() {
			up, err := net.DialTimeout("udp", upstream, 5*time.Second)
			if err != nil {
				return
			}
			defer up.Close()
			_ = up.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := up.Write(query); err != nil {
				return
			}
			answer := make([]byte, 65535)
			n, err := up.Read(answer)
			if err != nil {
				return
			}
			_, _ = conn.WriteTo(answer[:n], from)
		}()
	}
}

func resolver() string {
	raw, _ := os.ReadFile("/etc/resolv.conf")
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" {
			return net.JoinHostPort(f[1], "53")
		}
	}
	return "127.0.0.11:53"
}

// Splice copies in both directions until both sides are done, then closes.
func Splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite() // the other direction may still have data to send
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}
