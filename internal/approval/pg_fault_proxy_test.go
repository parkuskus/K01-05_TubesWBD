package approval_test

import (
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// Test-only, loopback, plaintext PostgreSQL transport. It forwards real wire
// messages unchanged; fault hooks only close sockets or hold an actual response.
// No SQL result, commit proof or authentication response is fabricated/logged.
// Message framing: https://www.postgresql.org/docs/16/protocol-message-formats.html
type pgFaultProxy struct {
	listener    net.Listener
	upstream    string
	mu          sync.Mutex
	blocked     bool
	connections map[net.Conn]bool
	hook        func(frontend bool, kind byte, body []byte) bool
	wg          sync.WaitGroup
}

func newPGFaultProxy(t *testing.T, upstream string) *pgFaultProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgFaultProxy{listener: listener, upstream: upstream, connections: make(map[net.Conn]bool)}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() { defer p.wg.Done(); p.serve(client) }()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); p.outage(true); p.wg.Wait() })
	return p
}

func (p *pgFaultProxy) port() int { return p.listener.Addr().(*net.TCPAddr).Port }

func (p *pgFaultProxy) outage(blocked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = blocked
	if blocked {
		for conn := range p.connections {
			_ = conn.Close()
		}
	}
}

func (p *pgFaultProxy) arm(hook func(bool, byte, []byte) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hook = hook
}

func (p *pgFaultProxy) serve(client net.Conn) {
	defer client.Close()
	p.mu.Lock()
	blocked := p.blocked
	p.mu.Unlock()
	if blocked {
		return
	}
	server, err := net.DialTimeout("tcp", p.upstream, 2*time.Second)
	if err != nil {
		return
	}
	defer server.Close()
	p.mu.Lock()
	if p.blocked {
		p.mu.Unlock()
		return
	}
	p.connections[client], p.connections[server] = true, true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.connections, client); delete(p.connections, server); p.mu.Unlock() }()
	// StartupMessage has a length prefix and no message-type byte. SSL is
	// disabled explicitly on these disposable TCP fixture connections.
	var header [4]byte
	if _, err := io.ReadFull(client, header[:]); err != nil {
		return
	}
	size := binary.BigEndian.Uint32(header[:])
	if size < 8 || size > 16<<20 {
		return
	}
	startup := make([]byte, int(size))
	copy(startup, header[:])
	if _, err := io.ReadFull(client, startup[4:]); err != nil {
		return
	}
	if _, err := server.Write(startup); err != nil {
		return
	}
	done := make(chan struct{})
	go func() { p.forward(server, client, false); _ = server.Close(); _ = client.Close(); close(done) }()
	p.forward(client, server, true)
	_ = server.Close()
	_ = client.Close()
	<-done
}

func (p *pgFaultProxy) forward(from, to net.Conn, frontend bool) {
	for {
		var header [5]byte
		if _, err := io.ReadFull(from, header[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[1:])
		if size < 4 || size > 16<<20 {
			return
		}
		body := make([]byte, int(size)-4)
		if _, err := io.ReadFull(from, body); err != nil {
			return
		}
		p.mu.Lock()
		hook := p.hook
		p.mu.Unlock()
		if hook != nil && !hook(frontend, header[0], body) {
			return
		}
		if _, err := to.Write(header[:]); err != nil {
			return
		}
		if _, err := to.Write(body); err != nil {
			return
		}
	}
}
