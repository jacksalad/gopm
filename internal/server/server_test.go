package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"gopm/internal/protocol"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// newTestServer starts a server on a free control port, returning it with
// the address clients dial. The server is stopped when the test ends.
func newTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	cfg.ControlPort = freePort(t)
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		s.Run()
		close(done)
	}()
	t.Cleanup(func() {
		s.Shutdown()
		<-done
	})
	return s, fmt.Sprintf("127.0.0.1:%d", cfg.ControlPort)
}

type reply struct {
	msgType string
	errText string
}

// rawRegister performs a handshake over a fresh connection (register or
// join, depending on req) and returns the connection with its reader and
// the server's reply.
func rawHandshake(t *testing.T, addr string, req any) (net.Conn, *bufio.Reader, reply) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	w := bufio.NewWriter(conn)
	if err := protocol.WriteMessage(w, req); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, data, err := protocol.ReadMessage(r)
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	var msg struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	return conn, r, reply{msgType: msgType, errText: msg.Error}
}

func registerReq(port int, clientID string) protocol.RegisterReq {
	return protocol.RegisterReq{Type: protocol.TypeRegister, MapPort: port, ClientID: clientID}
}

// expectClosed fails unless the server closes conn.
func expectClosed(t *testing.T, conn net.Conn, r *bufio.Reader, what string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := protocol.ReadMessage(r); err == nil {
		t.Fatalf("%s should have been closed by the server", what)
	}
}

func mappingCount(s *Server) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.mappings)
}

// waitMappingCount polls until the server holds exactly n mappings.
func waitMappingCount(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for mappingCount(s) != n {
		if time.Now().After(deadline) {
			t.Fatalf("mapping count = %d, want %d", mappingCount(s), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServerBansBruteForce verifies that repeated bad-token register
// attempts from one source IP get banned at the accept layer.
func TestServerBansBruteForce(t *testing.T) {
	_, addr := newTestServer(t, Config{
		Token:        "correct-token-value",
		MaxAuthFails: 3,
		BanDuration:  time.Minute,
	})

	badReg := protocol.RegisterReq{Type: protocol.TypeRegister, MapPort: 18080, Token: "wrong"}

	// Burn through the failure budget; each attempt still gets a normal
	// register_error reply.
	for i := 0; i < 3; i++ {
		conn, r, rep := rawHandshake(t, addr, badReg)
		if rep.msgType != protocol.TypeRegisterErr || rep.errText != "unauthorized" {
			t.Fatalf("attempt %d: reply = %+v, want unauthorized", i, rep)
		}
		expectClosed(t, conn, r, "rejected connection")
	}

	// The next connection from this IP must be dropped without a reply.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	protocol.WriteMessage(bufio.NewWriter(conn), &badReg)
	expectClosed(t, conn, bufio.NewReader(conn), "banned source")
}

func TestRegisterRejectsBadRequests(t *testing.T) {
	s, addr := newTestServer(t, Config{Token: "secret"})

	// The token is checked first, so send the right one.
	for _, port := range []int{0, -1, 65536} {
		bad := registerReq(port, "")
		bad.Token = "secret"
		conn, r, rep := rawHandshake(t, addr, bad)
		if rep.msgType != protocol.TypeRegisterErr || rep.errText != "invalid_map_port" {
			t.Errorf("map_port %d: reply = %+v, want invalid_map_port", port, rep)
		}
		expectClosed(t, conn, r, "connection with invalid map port")
	}

	conn, r, rep := rawHandshake(t, addr, protocol.RegisterReq{Type: protocol.TypeRegister, MapPort: freePort(t), Token: "wrong"})
	if rep.msgType != protocol.TypeRegisterErr || rep.errText != "unauthorized" {
		t.Errorf("bad token: reply = %+v, want unauthorized", rep)
	}
	expectClosed(t, conn, r, "connection with bad token")

	if n := mappingCount(s); n != 0 {
		t.Errorf("%d mappings registered by rejected requests", n)
	}
}

func TestRegisterTakeoverBySameClient(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	port := freePort(t)

	// A client registers, then loses its control connection without the
	// server noticing (network blip) and reconnects within seconds.
	first, firstR, rep := rawHandshake(t, addr, registerReq(port, "instance-a"))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("first register: %+v", rep)
	}
	second, _, rep := rawHandshake(t, addr, registerReq(port, "instance-a"))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("reconnect of the same client must take over its stale mapping, got %+v", rep)
	}

	// The stale control connection is closed, and its delayed cleanup must
	// not tear down the mapping that replaced it.
	expectClosed(t, first, firstR, "stale control connection")
	waitMappingCount(t, s, 1)
	s.mu.RLock()
	m := s.mappings[port]
	s.mu.RUnlock()
	// The mapping is held by the server end of the second connection: that
	// end's peer address is the client's local address.
	if m == nil || m.ClientID != "instance-a" || m.ControlConn.RemoteAddr().String() != second.LocalAddr().String() {
		t.Fatal("the port is not served by the new registration")
	}

	// Anyone else is still rejected, including legacy clients without an ID.
	for _, id := range []string{"instance-b", ""} {
		_, _, rep := rawHandshake(t, addr, registerReq(port, id))
		if rep.msgType != protocol.TypeRegisterErr || !strings.Contains(rep.errText, "already in use") {
			t.Errorf("client %q: reply = %+v, want already in use", id, rep)
		}
	}
	if n := mappingCount(s); n != 1 {
		t.Errorf("mapping count = %d, want 1", n)
	}
}

// Without a client ID a reconnect while the old mapping is still around is
// rejected, exactly as before client IDs existed.
func TestRegisterTakeoverRequiresClientID(t *testing.T) {
	_, addr := newTestServer(t, Config{})
	port := freePort(t)

	if _, _, rep := rawHandshake(t, addr, registerReq(port, "")); rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("first register: %+v", rep)
	}
	_, _, rep := rawHandshake(t, addr, registerReq(port, ""))
	if rep.msgType != protocol.TypeRegisterErr || !strings.Contains(rep.errText, "already in use") {
		t.Fatalf("legacy reconnect: reply = %+v, want already in use", rep)
	}
}

// freePortRun returns the lowest of n consecutive free TCP ports, searched
// from well below the ephemeral range. The ports have to stay free across
// several connections, and on Windows an outbound connection takes the
// very ports a probe has just released (seen with a run taken from the
// ephemeral range: the first register's dial landed on its last port).
func freePortRun(t *testing.T, n int) int {
	t.Helper()
	for base := 20000; base < 40000; base++ {
		if runIsFree(base, n) {
			return base
		}
	}
	t.Fatalf("no run of %d free ports found below 40000", n)
	return 0
}

// runIsFree reports whether base..base+n-1 can all be bound the way the
// server binds its ports.
func runIsFree(base, n int) bool {
	var held []net.Listener
	for i := 0; i < n; i++ {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", base+i))
		if err != nil {
			for _, l := range held {
				l.Close()
			}
			return false
		}
		held = append(held, l)
	}
	for _, l := range held {
		l.Close()
	}
	return true
}

func TestRegisterAllowPorts(t *testing.T) {
	// Free ports rather than fixed ones: the allowed ports get bound, so
	// the test must not depend on 8000 or 9000 being unused on its machine
	// (the cloud test host runs a gopm server on exactly those).
	// Allowed: a run of three plus one beyond a gap; the gap and the
	// neighbours are not allowed.
	base := freePortRun(t, 5)
	s, addr := newTestServer(t, Config{AllowPorts: fmt.Sprintf("%d-%d, %d", base, base+2, base+4)})

	for _, port := range []int{base, base + 1, base + 2, base + 4} {
		if _, _, rep := rawHandshake(t, addr, registerReq(port, "")); rep.msgType != protocol.TypeRegisterOK {
			t.Errorf("port %d: reply = %+v, want ok", port, rep)
		}
	}
	for _, port := range []int{base - 1, base + 3, base + 5} {
		conn, r, rep := rawHandshake(t, addr, registerReq(port, ""))
		if rep.msgType != protocol.TypeRegisterErr || rep.errText != fmt.Sprintf("map port %d not allowed", port) {
			t.Errorf("port %d: reply = %+v, want not allowed", port, rep)
		}
		expectClosed(t, conn, r, "connection with a disallowed port")
	}
	if n := mappingCount(s); n != 4 {
		t.Errorf("mapping count = %d, want 4", n)
	}
}

func TestRegisterFailureKeepsServerConsistent(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	port := freePort(t)

	// Occupy the map port so the server cannot listen on it.
	blocker, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()

	conn, r, rep := rawHandshake(t, addr, registerReq(port, ""))
	if rep.msgType != protocol.TypeRegisterErr || !strings.HasPrefix(rep.errText, "listen failed") {
		t.Fatalf("reply = %+v, want listen failed", rep)
	}
	expectClosed(t, conn, r, "control connection")
	if n := mappingCount(s); n != 0 {
		t.Errorf("mapping count = %d, want 0", n)
	}
}

// The name and local address come from the client; they must not be able to
// forge log lines (e.g. a fail2ban trigger for some other IP).
func TestRegisterLogIsSanitized(t *testing.T) {
	var buf syncBuffer
	log.SetOutput(io.MultiWriter(os.Stderr, &buf))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	_, addr := newTestServer(t, Config{})
	_, _, rep := rawHandshake(t, addr, protocol.RegisterReq{
		Type:      protocol.TypeRegister,
		MapPort:   freePort(t),
		LocalAddr: "127.0.0.1:1\n2026/01/01 00:00:00 [WARN] auth failed: bad token src=8.8.8.8",
		Name:      "evil\n2026/01/01 00:00:00 [WARN] auth failed: bad token src=1.2.3.4",
	})
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(buf.String(), "client registered") {
		if time.Now().After(deadline) {
			t.Fatalf("register was not logged; output:\n%s", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Control characters are replaced, so the name cannot break out into
	// its own line.
	if !strings.Contains(buf.String(), "name=evil_2026/01/01 00:00:00 [WARN] auth failed: bad token src=1.2.3.4 map=") {
		t.Fatalf("name was not sanitized; output:\n%s", buf.String())
	}
	// What remains of the forged text sits inside an INFO line. The
	// fail2ban filter documented in doc.md is anchored to the line start
	// (after the timestamp) and to the WARN level, so only gopm's own
	// lines can match it.
	genuine := regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} \[WARN\] auth failed: bad token src=`)
	for _, line := range strings.Split(buf.String(), "\n") {
		if genuine.MatchString(line) {
			t.Fatalf("client-supplied text matched the documented fail2ban filter: %q", line)
		}
	}
}

func TestShutdownNotifiesClients(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	conn, r, rep := rawHandshake(t, addr, registerReq(freePort(t), ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	s.Shutdown()

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, data, err := protocol.ReadMessage(r)
	if err != nil {
		t.Fatalf("expected a shutdown notice, got %v", err)
	}
	var msg protocol.ShutdownMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if msgType != protocol.TypeShutdown || msg.Reason == "" {
		t.Fatalf("got %q %q, want a shutdown notice with a reason", msgType, msg.Reason)
	}
}

// A signal can arrive between NewServer and Run; Shutdown must still be
// able to stop the server.
func TestShutdownBeforeRun(t *testing.T) {
	s, err := NewServer(Config{ControlPort: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	s.Shutdown()

	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after Shutdown")
	}
}

func TestShutdownReleasesMapPort(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	port := freePort(t)
	conn, r, rep := rawHandshake(t, addr, registerReq(port, ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	s.Shutdown()

	// The shutdown notice comes first, then the close.
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if msgType, _, err := protocol.ReadMessage(r); err != nil || msgType != protocol.TypeShutdown {
		t.Fatalf("expected a shutdown notice, got %q, %v", msgType, err)
	}
	expectClosed(t, conn, r, "control connection")
	if n := mappingCount(s); n != 0 {
		t.Errorf("mapping count after shutdown = %d, want 0", n)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("map port %d is still held after shutdown: %v", port, err)
	}
	ln.Close()
}

func TestJoinErrors(t *testing.T) {
	_, addr := newTestServer(t, Config{Token: "secret"})

	// Wrong token.
	_, _, rep := rawHandshake(t, addr, protocol.JoinReq{Type: protocol.TypeJoin, ConnID: "c_1", Token: "wrong"})
	if rep.msgType != protocol.TypeJoinErr || rep.errText != "unauthorized" {
		t.Errorf("bad token: reply = %+v, want unauthorized", rep)
	}

	// Good token, but nobody is waiting for that conn_id.
	conn, r, rep := rawHandshake(t, addr, protocol.JoinReq{Type: protocol.TypeJoin, ConnID: "c_1", Token: "secret"})
	if rep.msgType != protocol.TypeJoinErr || rep.errText != "conn_id not found" {
		t.Errorf("unknown conn_id: reply = %+v, want conn_id not found", rep)
	}
	expectClosed(t, conn, r, "rejected data connection")
}

// scriptedListener returns queued errors before delegating to a real one.
type scriptedListener struct {
	net.Listener
	mu   sync.Mutex
	errs []error
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		l.mu.Unlock()
		return nil, err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

type tempError struct{}

func (tempError) Error() string   { return "accept: too many open files" }
func (tempError) Timeout() bool   { return false }
func (tempError) Temporary() bool { return true }

// useScriptedMapListener makes every map port listener return the given
// errors from Accept before working normally.
func useScriptedMapListener(errs ...error) func(network, address string) (net.Listener, error) {
	return func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}
		return &scriptedListener{Listener: ln, errs: errs}, nil
	}
}

// A transient accept error (e.g. out of file descriptors) must not leave
// the mapping registered but no longer accepting visitors.
func TestMapAcceptTemporaryErrorKeepsMapping(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	s.listen = useScriptedMapListener(tempError{}, tempError{})
	port := freePort(t)
	if _, _, rep := rawHandshake(t, addr, registerReq(port, "")); rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	visitor, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer visitor.Close()

	// The visitor is picked up once the accept loop recovers.
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.RLock()
		pending := len(s.pending)
		s.mu.RUnlock()
		if pending == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("visitor was never accepted after temporary accept errors (pending=%d)", pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := mappingCount(s); n != 1 {
		t.Errorf("mapping count = %d, want 1", n)
	}
}

// A permanent accept error leaves the port unusable; the mapping is dropped
// so the client notices (its control connection closes) instead of
// silently serving nothing.
func TestMapAcceptFatalErrorRemovesMapping(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	s.listen = useScriptedMapListener(errors.New("listener broken"))
	port := freePort(t)
	conn, r, rep := rawHandshake(t, addr, registerReq(port, ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	expectClosed(t, conn, r, "control connection")
	waitMappingCount(t, s, 0)
}

// A delayed cleanup for a mapping that was already replaced must be a no-op.
func TestRemoveMappingIsIdentityBased(t *testing.T) {
	s, addr := newTestServer(t, Config{})
	port := freePort(t)
	if _, _, rep := rawHandshake(t, addr, registerReq(port, "")); rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("register: %+v", rep)
	}

	s.mu.RLock()
	current := s.mappings[port]
	s.mu.RUnlock()
	stale := &Mapping{MapPort: port, done: make(chan struct{})}

	s.removeMapping(stale)
	if n := mappingCount(s); n != 1 {
		t.Fatalf("removing a stale mapping removed the live one (count=%d)", n)
	}
	s.mu.RLock()
	same := s.mappings[port] == current
	s.mu.RUnlock()
	if !same {
		t.Fatal("live mapping was replaced or lost")
	}

	// Removing the live one twice is harmless.
	s.removeMapping(current)
	s.removeMapping(current)
	if n := mappingCount(s); n != 0 {
		t.Errorf("mapping count = %d, want 0", n)
	}
}

// syncBuffer is a concurrency-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
