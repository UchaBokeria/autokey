// Package socksfwd is a loopback SOCKS5 forwarder with upstream auth.
//
// Problem: Chrome's SOCKS5 greeting offers no-auth ONLY (verified on the
// wire: 05 01 00). An auth-required proxy kills the connection, and the
// Login-dialog auth flow doesn't surface over CDP in headless. So Chrome
// gets a no-auth loopback proxy here; this forwarder performs the
// user/pass handshake upstream (raw socket, verified working).
//
// stdlib only. Listens on 127.0.0.1:0 (caller reads Addr()). One goroutine
// per connection; Close() stops the listener (in-flight relays drain).
package socksfwd

import (
	"io"
	"net"
	"sync"
)

// Forwarder relays loopback SOCKS5 (no auth) to an upstream SOCKS5 with
// username/password authentication.
type Forwarder struct {
	Upstream string // host:port of the real proxy
	Username string
	Password string

	mu sync.Mutex
	ln net.Listener
}

// Addr returns the loopback address to point Chrome at (socks5://127.0.0.1:port).
func (f *Forwarder) Addr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln == nil {
		return ""
	}
	return "socks5://" + f.ln.Addr().String()
}

// Start begins listening on 127.0.0.1:0.
func (f *Forwarder) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.ln = ln
	f.mu.Unlock()
	go f.serve(ln)
	return nil
}

// Close stops listening.
func (f *Forwarder) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln == nil {
		return nil
	}
	err := f.ln.Close()
	f.ln = nil
	return err
}

func (f *Forwarder) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

// handle serves one downstream connection: no-auth handshake locally,
// then upstream handshake with credentials, then CONNECT relay.
func (f *Forwarder) handle(down net.Conn) {
	defer down.Close()
	buf := make([]byte, 262)
	// Downstream greeting: VER NMETHODS METHODS — accept, reply no-auth.
	n, err := readN(down, buf, 2)
	if err != nil || n < 2 || buf[0] != 5 {
		return
	}
	nmethods := int(buf[1])
	if _, err := readN(down, buf, nmethods); err != nil {
		return
	}
	if _, err := down.Write([]byte{5, 0}); err != nil {
		return
	}
	// Downstream request: VER CMD RSV ATYP ADDR PORT.
	n, err = readN(down, buf, 4)
	if err != nil || n < 4 || buf[0] != 5 || buf[1] != 1 {
		return
	}
	atyp := buf[3]
	var addr []byte
	var port [2]byte
	switch atyp {
	case 1: // IPv4
		addr = make([]byte, 4)
		if _, err := readN(down, addr, 4); err != nil {
			return
		}
	case 3: // domain
		if _, err := readN(down, buf[:1], 1); err != nil {
			return
		}
		addr = make([]byte, 1+int(buf[0]))
		addr[0] = buf[0]
		if _, err := readN(down, addr[1:], len(addr)-1); err != nil {
			return
		}
	case 4: // IPv6
		addr = make([]byte, 16)
		if _, err := readN(down, addr, 16); err != nil {
			return
		}
	default:
		return
	}
	if _, err := readN(down, port[:], 2); err != nil {
		return
	}
	// Upstream: handshake WITH auth.
	up, err := net.Dial("tcp", f.Upstream)
	if err != nil {
		return
	}
	defer up.Close()
	if _, err := up.Write([]byte{5, 2, 0, 2}); err != nil {
		return
	}
	mr := make([]byte, 2)
	if _, err := readN(up, mr, 2); err != nil || mr[0] != 5 || mr[1] != 2 {
		return
	}
	ub := []byte{1, byte(len(f.Username))}
	ub = append(ub, []byte(f.Username)...)
	ub = append(ub, byte(len(f.Password)))
	ub = append(ub, []byte(f.Password)...)
	if _, err := up.Write(ub); err != nil {
		return
	}
	ar := make([]byte, 2)
	if _, err := readN(up, ar, 2); err != nil || ar[0] != 1 || ar[1] != 0 {
		return
	}
	req := []byte{5, 1, 0, atyp}
	req = append(req, addr...)
	req = append(req, port[0], port[1])
	if _, err := up.Write(req); err != nil {
		return
	}
	rep := make([]byte, 10)
	if _, err := readN(up, rep, 4); err != nil || rep[1] != 0 {
		down.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	// Consume bind addr per ATYP then reply success.
	var extra int
	switch rep[3] {
	case 1:
		extra = 4 + 2
	case 3:
		lb := make([]byte, 1)
		if _, err := readN(up, lb, 1); err != nil {
			return
		}
		extra = int(lb[0]) + 2
	case 4:
		extra = 16 + 2
	default:
		return
	}
	if _, err := readN(up, make([]byte, extra), extra); err != nil {
		return
	}
	if _, err := down.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	go io.Copy(up, down)
	io.Copy(down, up)
}

func readN(c net.Conn, buf []byte, n int) (int, error) {
	got := 0
	for got < n {
		m, err := c.Read(buf[got:n])
		if err != nil {
			return got, err
		}
		got += m
	}
	return got, nil
}
