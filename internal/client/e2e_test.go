package client_test

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gopm/internal/client"
	"gopm/internal/protocol"
	"gopm/internal/server"
)

// The tests in this file run a real server and real clients against each
// other.

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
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

func (s *syncBuffer) count(substr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(s.b.String(), substr)
}

// tapLog copies the global log into a buffer (still printing it) so tests
// can wait for specific events.
func tapLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	log.SetOutput(io.MultiWriter(os.Stderr, buf))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

// waitLogCount blocks until the tapped log contains substr n times.
func waitLogCount(t *testing.T, buf *syncBuffer, substr string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for buf.count(substr) < n {
		if time.Now().After(deadline) {
			t.Fatalf("log contains %q only %d time(s), want %d", substr, buf.count(substr), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitLog(t *testing.T, buf *syncBuffer, substr string) {
	t.Helper()
	waitLogCount(t, buf, substr, 1)
}

// startServer runs a server on a free control port until the test ends,
// returning it with the address clients dial.
func startServer(t *testing.T, cfg server.Config) (*server.Server, string) {
	t.Helper()
	cfg.ControlPort = freePort(t)
	s, err := server.NewServer(cfg)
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

func startClient(t *testing.T, cfg client.ClientConfig) (*client.Client, <-chan error) {
	t.Helper()
	c := client.NewClient(cfg)
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- c.Run()
		close(done)
	}()
	t.Cleanup(func() {
		c.Stop()
		<-done
	})
	return c, errCh
}

func startMulti(t *testing.T, cfg *client.FileConfig) (*client.Multi, <-chan error) {
	t.Helper()
	m := client.NewMulti(cfg)
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- m.Run()
		close(done)
	}()
	t.Cleanup(func() {
		m.Stop()
		<-done
	})
	return m, errCh
}

// relayPair copies bytes in both directions between the two ends of a
// proxied connection. A clean EOF is forwarded as a half-close; an error
// (e.g. one end was closed abruptly) is not, so the other end sees silence.
func relayPair(c, s net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	relay := func(dst, src net.Conn) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err == nil {
			dst.(*net.TCPConn).CloseWrite()
		}
	}
	go relay(s, c)
	go relay(c, s)
	wg.Wait()
	c.Close()
	s.Close()
}

// startService runs a local service; handle serves one connection at a time
// per goroutine.
func startService(t *testing.T, handle func(conn net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(conn)
		}
	}()
	return ln.Addr().String()
}

// echo streams every byte straight back.
func echo(conn net.Conn) {
	defer conn.Close()
	io.Copy(conn, conn)
}

// pong reads the whole request (until EOF) and only then answers. The
// answer can only come back if EOF travels through the tunnel as a
// half-close while the reverse direction stays open.
func pong(conn net.Conn) {
	defer conn.Close()
	io.Copy(io.Discard, conn)
	conn.Write([]byte("PONG"))
}

func dialMap(t *testing.T, port int) *net.TCPConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn.(*net.TCPConn)
}

// tunnelTo starts a server and a client mapping mapPort to the local
// service, waits until the mapping is up and returns the server.
func tunnelTo(t *testing.T, buf *syncBuffer, local string, mapPort int) *server.Server {
	t.Helper()
	s, addr := startServer(t, server.Config{})
	startClient(t, client.ClientConfig{
		ServerAddr: addr,
		LocalAddr:  local,
		MapPort:    mapPort,
		Name:       "e2e",
		Retry:      true,
	})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", mapPort))
	return s
}

// ask sends a request, half-closes and returns the answer.
func ask(conn *net.TCPConn, request string) ([]byte, error) {
	if _, err := conn.Write([]byte(request)); err != nil {
		return nil, err
	}
	if err := conn.CloseWrite(); err != nil {
		return nil, err
	}
	return io.ReadAll(conn)
}

func TestTunnelCarriesBulkDataBothWays(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)
	tunnelTo(t, buf, startService(t, echo), mapPort)

	const size = 1 << 20 // 1 MiB
	want := make([]byte, size)
	if _, err := rand.Read(want); err != nil {
		t.Fatal(err)
	}

	visitor := dialMap(t, mapPort)
	go func() {
		rest := want
		for len(rest) > 0 {
			n, err := visitor.Write(rest)
			if err != nil {
				return
			}
			rest = rest[n:]
		}
	}()

	got := make([]byte, size)
	if _, err := io.ReadFull(visitor, got); err != nil {
		t.Fatalf("reading the echo back: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the echoed data differs from what was sent")
	}
}

func TestTunnelPropagatesHalfClose(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)
	tunnelTo(t, buf, startService(t, pong), mapPort)

	got, err := ask(dialMap(t, mapPort), "PING")
	if err != nil || string(got) != "PONG" {
		t.Fatalf("visitor read %q, %v; want PONG", got, err)
	}
}

func TestTunnelServesConcurrentVisitors(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)
	tunnelTo(t, buf, startService(t, echo), mapPort)

	const visitors = 20
	var wg sync.WaitGroup
	errs := make(chan error, visitors)
	for i := 0; i < visitors; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", mapPort), 3*time.Second)
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			msg := fmt.Sprintf("hello from visitor %02d", i)
			got, err := ask(conn.(*net.TCPConn), msg)
			if err != nil {
				errs <- fmt.Errorf("visitor %d: %w", i, err)
				return
			}
			if string(got) != msg {
				errs <- fmt.Errorf("visitor %d: echo mismatch %q", i, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// If the local service is down, the visitor's connection is closed promptly
// instead of hanging until the pending timeout.
func TestTunnelLocalServiceDown(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)

	// A local port with nothing listening on it.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedLocal := probe.Addr().String()
	probe.Close()

	tunnelTo(t, buf, closedLocal, mapPort)

	visitor := dialMap(t, mapPort)
	start := time.Now()
	if _, err := visitor.Read(make([]byte, 1)); err == nil {
		t.Fatal("visitor should not get data from a dead local service")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("visitor hung for %s", d)
	}
	waitLog(t, buf, "dial local "+closedLocal+" failed")
}

// A client that loses its control connection without the server noticing
// (network blip) must get its mapping back on reconnect.
func TestReconnectTakesOverStaleMapping(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)
	_, addr := startServer(t, server.Config{})

	// Put a proxy between client and server. Closing its client side while
	// keeping the server side open leaves the server unaware that the
	// control connection is gone. The proxy forwards half-closes like a
	// real TCP path would; only an abrupt close of one side (the simulated
	// blip) is swallowed.
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proxy.Close() })
	pairs := make(chan [2]net.Conn, 64)
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", addr)
			if err != nil {
				c.Close()
				return
			}
			go relayPair(c, s)
			pairs <- [2]net.Conn{c, s}
		}
	}()

	startClient(t, client.ClientConfig{
		ServerAddr: proxy.Addr().String(),
		LocalAddr:  startService(t, pong),
		MapPort:    mapPort,
		Retry:      true,
	})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", mapPort))
	controlPair := <-pairs // the first connection through the proxy is the control connection

	controlPair[0].Close() // the client sees EOF, the server sees nothing

	// The client reconnects and takes over its own stale mapping; wait for
	// the second registration so the new listener is known to be up.
	waitLogCount(t, buf, fmt.Sprintf("register success map=%d", mapPort), 2)
	waitLog(t, buf, fmt.Sprintf("replacing stale mapping on :%d", mapPort))

	got, err := ask(dialMap(t, mapPort), "PING")
	if err != nil || string(got) != "PONG" {
		t.Fatalf("after the reconnect the visitor read %q, %v; want PONG", got, err)
	}
}

func TestServerShutdownEndsClientSession(t *testing.T) {
	buf := tapLog(t)
	s, addr := startServer(t, server.Config{})
	mapPort := freePort(t)
	_, errCh := startClient(t, client.ClientConfig{
		ServerAddr: addr,
		LocalAddr:  startService(t, echo),
		MapPort:    mapPort,
	})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", mapPort))

	s.Shutdown()

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "server shutdown") {
			t.Fatalf("client ended with %v, want a server shutdown error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client did not notice the server shutdown")
	}
	waitLog(t, buf, "server shutdown: server shutting down")
}

func TestMultiMappings(t *testing.T) {
	buf := tapLog(t)
	_, addr := startServer(t, server.Config{})
	p1, p2 := freePort(t), freePort(t)

	startMulti(t, &client.FileConfig{
		Server: addr,
		Retry:  true,
		Mappings: []client.MapEntry{
			{Name: "pong", Local: startService(t, pong), Map: p1},
			{Name: "echo", Local: startService(t, echo), Map: p2},
		},
	})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", p1))
	waitLog(t, buf, fmt.Sprintf("register success map=%d", p2))

	if got, err := ask(dialMap(t, p1), "PING"); err != nil || string(got) != "PONG" {
		t.Errorf("mapping 1 answered %q, %v", got, err)
	}
	if got, err := ask(dialMap(t, p2), "hello"); err != nil || string(got) != "hello" {
		t.Errorf("mapping 2 answered %q, %v", got, err)
	}
}

// startBreakingProxy puts a proxy in front of addr that closes the first
// breakPerConn data connections of every visitor (first message "join")
// without forwarding anything, which is what a connection that died on its
// way looks like to the server. Every other connection is relayed.
func startBreakingProxy(t *testing.T, addr string, breakPerConn int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	var mu sync.Mutex
	joins := map[string]int{} // joins seen per conn_id
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				r := bufio.NewReader(conn)
				msgType, first, err := protocol.ReadMessage(r)
				if err != nil {
					conn.Close()
					return
				}
				if msgType == protocol.TypeJoin {
					var req protocol.JoinReq
					json.Unmarshal(first, &req)
					mu.Lock()
					joins[req.ConnID]++
					breakIt := joins[req.ConnID] <= breakPerConn
					mu.Unlock()
					if breakIt {
						conn.Close()
						return
					}
				}
				serverConn, err := net.DialTimeout("tcp", addr, 3*time.Second)
				if err != nil {
					conn.Close()
					return
				}
				// Replay the consumed first message, then relay the rest.
				if _, err := serverConn.Write(first); err == nil && r.Buffered() > 0 {
					io.CopyN(serverConn, r, int64(r.Buffered()))
				}
				relayPair(conn, serverConn)
			}()
		}
	}()
	return ln.Addr().String()
}

// A data connection can break before the server answers the join while the
// visitor is still waiting there. The client joins again on a new
// connection and the visitor gets its answer.
func TestTunnelSurvivesBrokenDataConns(t *testing.T) {
	buf := tapLog(t)
	mapPort := freePort(t)
	_, addr := startServer(t, server.Config{})
	proxy := startBreakingProxy(t, addr, 2) // every visitor loses its first two data connections

	startClient(t, client.ClientConfig{
		ServerAddr: proxy,
		LocalAddr:  startService(t, pong),
		MapPort:    mapPort,
		Retry:      true,
	})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", mapPort))

	for i := 0; i < 3; i++ {
		got, err := ask(dialMap(t, mapPort), "PING")
		if err != nil || string(got) != "PONG" {
			t.Fatalf("visitor %d read %q, %v; want PONG", i, got, err)
		}
	}
	waitLogCount(t, buf, "retrying", 6)
	if n := buf.count("pending timeout"); n != 0 {
		t.Errorf("%d visitors timed out on the server", n)
	}
}

// One mapping being rejected (its port is taken by somebody else) must not
// take the others down.
func TestMultiRejectedMappingKeepsOthersRunning(t *testing.T) {
	buf := tapLog(t)
	_, addr := startServer(t, server.Config{})
	taken, free := freePort(t), freePort(t)

	// Somebody else already holds the "taken" port.
	startClient(t, client.ClientConfig{ServerAddr: addr, LocalAddr: "127.0.0.1:9", MapPort: taken, Name: "other"})
	waitLog(t, buf, fmt.Sprintf("register success map=%d", taken))

	startMulti(t, &client.FileConfig{
		Server: addr,
		Mappings: []client.MapEntry{
			{Local: startService(t, pong), Map: taken},
			{Local: startService(t, pong), Map: free},
		},
	})
	waitLog(t, buf, fmt.Sprintf("mapping %d stopped", taken))
	waitLog(t, buf, fmt.Sprintf("register success map=%d", free))

	got, err := ask(dialMap(t, free), "PING")
	if err != nil || string(got) != "PONG" {
		t.Fatalf("the healthy mapping does not work: %q, %v", got, err)
	}
}
