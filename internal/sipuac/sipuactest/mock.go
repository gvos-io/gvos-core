// Package sipuactest holds the loopback SIP test double used by the
// sipuac and originate test suites. It lives in its own package (not in
// sipuac) so the MockServer is never linked into a production binary —
// gvos-originate imports sipuac, and sipuac no longer carries any test
// scaffolding. sipuactest deliberately does not import sipuac: that
// would create an import cycle with sipuac's own in-package tests, so
// the one helper MockServer needs (headerValue) is kept local here.
package sipuactest

import (
	"net"
	"strings"
	"sync"
)

// MockServer is a UDP SIP endpoint for loopback tests — it answers
// INVITEs per a caller-supplied script and records every message it
// sees, so dialer-level tests assert CANCEL/BYE/3PCC sequences at
// packet level.
type MockServer struct {
	conn     *net.UDPConn
	mu       sync.Mutex
	invites  []string // received raw INVITEs
	all      []string // every message (INVITE/ACK/BYE/CANCEL)
	script   func(raw string) []string
	nextPort int
}

// NewMockServer binds a random UDP port and starts answering.
func NewMockServer(script func(raw string) []string) (*MockServer, error) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		return nil, err
	}
	m := &MockServer{conn: conn, script: script}
	go m.loop()
	return m, nil
}

// Addr is the mock's "host:port" (the client's RemoteAddr).
func (m *MockServer) Addr() string { return m.conn.LocalAddr().String() }

// Close releases the socket.
func (m *MockServer) Close() error { return m.conn.Close() }

// NextClientPort returns a free UDP port for a client socket (avoids
// cross-test port collisions on the fixed default).
func (m *MockServer) NextClientPort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextPort++
	return 5090 + m.nextPort
}

// Seen counts received messages starting with prefix.
func (m *MockServer) Seen(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, raw := range m.all {
		if strings.HasPrefix(raw, prefix) {
			n++
		}
	}
	return n
}

// Invites returns the received raw INVITEs.
func (m *MockServer) Invites() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.invites...)
}

// Messages returns every received message starting with prefix (raw,
// line ends normalised to \n) — for packet-level assertions on ACK /
// CANCEL / BYE, which carry per-leg dialog identifiers.
func (m *MockServer) Messages(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, raw := range m.all {
		if strings.HasPrefix(raw, prefix) {
			out = append(out, raw)
		}
	}
	return out
}

// ForCall counts the messages with prefix whose Call-ID is callID.
func (m *MockServer) ForCall(prefix, callID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, raw := range m.all {
		if strings.HasPrefix(raw, prefix) && strings.Contains(raw, "Call-ID: "+callID+"\n") {
			out = append(out, raw)
		}
	}
	return out
}

func (m *MockServer) loop() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := m.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		raw := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n")
		m.mu.Lock()
		m.all = append(m.all, raw)
		if strings.HasPrefix(raw, "INVITE ") {
			m.invites = append(m.invites, raw)
		}
		responds := m.script(raw)
		m.mu.Unlock()
		// Echo the request's real Via branch — the client dispatches
		// responses by it (a mismatch drops the response silently).
		branch := headerValue(raw, "Via", "branch=")
		for _, r := range responds {
			_, _ = m.conn.WriteToUDP([]byte(strings.ReplaceAll(strings.ReplaceAll(r, "\n", "\r\n"), "branch=z9hG4bK", "branch="+branch)), addr)
		}
	}
}

// headerValue returns the parameter value from the first named header
// (e.g. branch= from Via). A local copy of sipuac's unexported helper:
// sipuactest must not import sipuac (import cycle with sipuac's
// in-package tests), and this keeps the test double self-contained.
func headerValue(raw, header, param string) string {
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(strings.ToLower(line), strings.ToLower(header)+":") {
			continue
		}
		if i := strings.Index(line, param); i >= 0 {
			v := line[i+len(param):]
			if j := strings.IndexAny(v, "; \r\n"); j >= 0 {
				v = v[:j]
			}
			return strings.TrimSpace(v)
		}
	}
	return ""
}
