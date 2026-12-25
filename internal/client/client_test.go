package client

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopm/internal/protocol"
)

// controlBehavior runs the control session of a fake server after it
// answered the register.
type controlBehavior func(conn net.Conn, r *bufio.Reader, w *bufio.Writer)

type fakeReply int

const (
	replyOK     fakeReply = iota // register_ok
	replyReject                  // register_error "map port already in use"
	holdReply                    // keep the connection open but never answer
)

// startFakeControl starts a minimal control server. It records every
// register on the returned channel and answers it as asked, then hands the
// session to behavior (nil closes the connection).
func startFakeControl(t *testing.T, reply fakeReply, behavior controlBehavior) (addr string, registers <-chan protocol.RegisterReq) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	ch := make(chan protocol.RegisterReq, 256)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				_, data, err := protocol.ReadMessage(r)
				if err != nil {
					conn.Close()
					return
				}
				var req protocol.RegisterReq
				if json.Unmarshal(data, &req) != nil {
					conn.Close()
					return
				}
				ch <- req

				switch reply {
				case holdReply:
					io.Copy(io.Discard, r) // swallow everything, answer nothing
					conn.Close()
					return
				case replyReject:
					err = protocol.WriteMessage(w, &protocol.RegisterError{
						Type:  protocol.TypeRegisterErr,
						Error: "map port 8080 already in use",
					})
				default:
					err = protocol.WriteMessage(w, &protocol.RegisterOK{
						Type:    protocol.TypeRegisterOK,
						MapPort: req.MapPort,
						Message: "ok",
					})
				}
				if err != nil {
					conn.Close()
					return
				}
				if behavior == nil {
					conn.Close()
					return
				}
				behavior(conn, r, w)
			}()
		}
	}()
	return ln.Addr().String(), ch
}

// swallow reads everything and never answers, like a connection whose
// other end died without the socket noticing.
func swallow(conn net.Conn, r *bufio.Reader, _ *bufio.Writer) {
	io.Copy(io.Discard, r)
	conn.Close()
}

// answerPings replies to pings until the connection closes, calling onPing
// for each one.
func answerPings(onPing func()) controlBehavior {
	return func(conn net.Conn, r *bufio.Reader, w *bufio.Writer) {
		defer conn.Close()
		for {
			msgType, data, err := protocol.ReadMessage(r)
			if err != nil {
				return
			}
			if msgType != protocol.TypePing {
				continue
			}
			var ping protocol.PingMsg
			if json.Unmarshal(data, &ping) != nil {
				return
			}
			if protocol.WriteMessage(w, &protocol.PongMsg{Type: protocol.TypePong, Ts: ping.Ts}) != nil {
				return
			}
			if onPing != nil {
				onPing()
			}
		}
	}
}

func runClient(t *testing.T, cfg ClientConfig) (*Client, <-chan error) {
	t.Helper()
	c := NewClient(cfg)
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- c.Run()
		close(done)
	}()
	// Stop the client and wait for Run to return before the test ends, so
	// no goroutine of this test outlives it (it would race with the timing
	// overrides of the next test).
	t.Cleanup(func() {
		c.Stop()
		<-done
	})
	return c, errCh
}

// waitErr fails the test unless Run returns within timeout.
func waitErr(t *testing.T, errCh <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(timeout):
		t.Fatalf("Run did not return within %s", timeout)
		return nil
	}
}

// testConfig returns a client config against addr. Non-zero fields of tm
// override the default timings (the other fields keep their defaults).
func testConfig(addr string, retry bool, tm timings) ClientConfig {
	return ClientConfig{
		ServerAddr: addr,
		LocalAddr:  "127.0.0.1:8080",
		MapPort:    8080,
		Token:      "secret",
		Name:       "dev",
		Retry:      retry,
		timings:    tm,
	}
}

func defaultConfig(addr string, retry bool) ClientConfig {
	return testConfig(addr, retry, timings{})
}

func quietLog(t *testing.T) {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func TestClientSendsClientIDAndPings(t *testing.T) {
	quietLog(t)
	pings := make(chan struct{}, 1024)
	addr, registers := startFakeControl(t, replyOK, answerPings(func() { pings <- struct{}{} }))
	_, errCh := runClient(t, testConfig(addr, false, timings{ping: 20 * time.Millisecond}))

	select {
	case req := <-registers:
		if req.ClientID == "" {
			t.Fatal("register must carry a client ID")
		}
		if req.Type != protocol.TypeRegister || req.MapPort != 8080 || req.Token != "secret" || req.Name != "dev" {
			t.Errorf("register = %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no register arrived")
	}

	// Heartbeats flow in both directions and the session stays up.
	for i := 0; i < 3; i++ {
		select {
		case <-pings:
		case <-time.After(3 * time.Second):
			t.Fatal("client stopped sending pings")
		}
	}
	select {
	case err := <-errCh:
		t.Fatalf("session ended by itself: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

// A control connection can die without the socket reporting an error. The
// client must notice the missing pongs and reconnect, presenting the same
// client ID so the server lets it replace its stale mapping.
func TestClientReconnectsWhenPongsStop(t *testing.T) {
	quietLog(t)
	fast := timings{
		ping:    20 * time.Millisecond,
		pong:    60 * time.Millisecond,
		retries: []time.Duration{10 * time.Millisecond},
	}

	addr, registers := startFakeControl(t, replyOK, swallow)
	c, errCh := runClient(t, testConfig(addr, true, fast))

	var id string
	for i := 0; i < 3; i++ {
		select {
		case req := <-registers:
			if i == 0 {
				id = req.ClientID
			} else if req.ClientID != id {
				t.Fatal("client ID changed between reconnects")
			}
		case err := <-errCh:
			t.Fatalf("client gave up instead of reconnecting: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d registers arrived; the client did not reconnect on pong timeout", i)
		}
	}

	c.Stop()
	if err := waitErr(t, errCh, 2*time.Second); err != nil {
		t.Fatalf("after Stop Run returned %v, want nil", err)
	}
}

// Without -retry the dead connection is reported instead.
func TestClientPongTimeoutWithoutRetry(t *testing.T) {
	quietLog(t)
	addr, _ := startFakeControl(t, replyOK, swallow)
	_, errCh := runClient(t, testConfig(addr, false, timings{ping: 20 * time.Millisecond, pong: 60 * time.Millisecond}))

	err := waitErr(t, errCh, 3*time.Second)
	if err == nil || !strings.Contains(err.Error(), "read error") {
		t.Fatalf("Run returned %v, want a read error after the pong timeout", err)
	}
}

// A pong that keeps arriving keeps the session alive, however old the
// register_ok is.
func TestClientSessionTracksPongs(t *testing.T) {
	quietLog(t)
	addr, registers := startFakeControl(t, replyOK, answerPings(nil))
	_, errCh := runClient(t, testConfig(addr, true, timings{ping: 20 * time.Millisecond, pong: 100 * time.Millisecond}))
	<-registers

	select {
	case req := <-registers:
		t.Fatalf("client reconnected although pongs arrived (%+v)", req)
	case err := <-errCh:
		t.Fatalf("session ended although pongs arrived: %v", err)
	case <-time.After(500 * time.Millisecond): // several pong timeouts' worth
	}
}

// A peer that accepts the connection but never answers cannot hang the
// client.
func TestClientRegisterReplyTimeout(t *testing.T) {
	quietLog(t)
	addr, registers := startFakeControl(t, holdReply, nil)
	_, errCh := runClient(t, testConfig(addr, false, timings{handshake: 50 * time.Millisecond}))
	<-registers

	err := waitErr(t, errCh, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "read register response") {
		t.Fatalf("Run returned %v, want a register response timeout", err)
	}
}

func TestClientStopDuringHandshake(t *testing.T) {
	quietLog(t)
	// The reply would time out on its own after 10s; Stop must not wait.
	addr, registers := startFakeControl(t, holdReply, nil)
	c, errCh := runClient(t, testConfig(addr, false, timings{handshake: 10 * time.Second}))
	<-registers // the client is now waiting for a reply that never comes

	c.Stop()
	if err := waitErr(t, errCh, time.Second); err != nil {
		t.Fatalf("after Stop Run returned %v, want nil", err)
	}
}

func TestClientStopEndsSessionCleanly(t *testing.T) {
	quietLog(t)
	addr, _ := startFakeControl(t, replyOK, answerPings(nil))
	c, errCh := runClient(t, defaultConfig(addr, true))

	c.Stop()
	if err := waitErr(t, errCh, 2*time.Second); err != nil {
		t.Fatalf("after Stop Run returned %v, want nil", err)
	}
	c.Stop() // idempotent
}

// logBuffer is a concurrency-safe log sink for tests that assert on log
// lines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) contains(substr string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.buf.String(), substr)
}

// waitLogged blocks until the log contains substr.
func waitLogged(t *testing.T, b *logBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !b.contains(substr) {
		if time.Now().After(deadline) {
			t.Fatalf("log does not mention %q", substr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tapLog captures the global log for the test.
func tapLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return b
}

// In -retry mode a failed attempt must say why, and when the next one
// comes: an operator has to tell a server that cannot be reached from one
// that rejects the handshake, without waiting for the retry to succeed or
// fail.
func TestClientRetryLogsConnectFailure(t *testing.T) {
	buf := tapLog(t)
	fast := timings{handshake: 50 * time.Millisecond, retries: []time.Duration{20 * time.Millisecond}}
	addr, registers := startFakeControl(t, holdReply, nil) // accepts the connection, never answers
	runClient(t, testConfig(addr, true, fast))
	<-registers

	waitLogged(t, buf, "read register response") // the reason ...
	waitLogged(t, buf, "retrying in 20ms")       // ... and the delay
	if buf.contains("control connection lost") {
		t.Error("a failed connect is logged as a lost control connection")
	}
}

// A lost session is reported as such, with its cause.
func TestClientRetryLogsSessionLoss(t *testing.T) {
	buf := tapLog(t)
	fast := timings{retries: []time.Duration{20 * time.Millisecond}}
	addr, registers := startFakeControl(t, replyOK, func(conn net.Conn, _ *bufio.Reader, _ *bufio.Writer) {
		conn.Close() // the session dies right after it was established
	})
	runClient(t, testConfig(addr, true, fast))
	<-registers

	waitLogged(t, buf, "control connection lost: read error: EOF; reconnecting in 20ms")
}

// A server rejection is final: no reconnect, the reason is reported.
func TestClientRejectionIsNotRetried(t *testing.T) {
	quietLog(t)
	addr, registers := startFakeControl(t, replyReject, nil)
	_, errCh := runClient(t, testConfig(addr, true, timings{retries: []time.Duration{10 * time.Millisecond}}))
	select {
	case <-registers:
	case <-time.After(3 * time.Second):
		t.Fatal("no register arrived")
	}

	err := waitErr(t, errCh, 3*time.Second)
	if !errors.Is(err, errRegisterRejected) {
		t.Fatalf("Run returned %v, want errRegisterRejected", err)
	}
	if !strings.Contains(err.Error(), "already in use") {
		t.Errorf("error %q does not carry the server's reason", err)
	}
	select {
	case req := <-registers:
		t.Fatalf("client retried a rejected register (%+v)", req)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestClientServerShutdownMessage(t *testing.T) {
	quietLog(t)
	addr, _ := startFakeControl(t, replyOK, func(conn net.Conn, r *bufio.Reader, w *bufio.Writer) {
		protocol.WriteMessage(w, &protocol.ShutdownMsg{Type: protocol.TypeShutdown, Reason: "server shutting down"})
		conn.Close()
	})
	_, errCh := runClient(t, defaultConfig(addr, false))

	err := waitErr(t, errCh, 3*time.Second)
	if err == nil || !strings.Contains(err.Error(), "server shutdown") {
		t.Fatalf("Run returned %v, want a server shutdown error", err)
	}
}

// Stop can land at any point of the connect/register/session cycle. Run it
// against an erratic server under the race detector.
func TestClientStopRace(t *testing.T) {
	quietLog(t)
	fast := timings{
		ping:      5 * time.Millisecond,
		pong:      15 * time.Millisecond,
		handshake: 20 * time.Millisecond,
		retries:   []time.Duration{time.Millisecond},
	}

	var accepted atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			switch rand.Intn(3) {
			case 0: // drop right away
				conn.Close()
			case 1: // answer the register, then hold
				go func() {
					r := bufio.NewReader(conn)
					if _, _, err := protocol.ReadMessage(r); err == nil {
						protocol.WriteMessage(bufio.NewWriter(conn), &protocol.RegisterOK{Type: protocol.TypeRegisterOK})
					}
					io.Copy(io.Discard, r)
					conn.Close()
				}()
			default: // never say anything
				go func() {
					io.Copy(io.Discard, conn)
					conn.Close()
				}()
			}
		}
	}()
	addr := ln.Addr().String()

	for i := 0; i < 40; i++ {
		var wg sync.WaitGroup
		for _, retry := range []bool{false, true} {
			wg.Add(1)
			go func(retry bool) {
				defer wg.Done()
				c := NewClient(testConfig(addr, retry, fast))
				runDone := make(chan struct{})
				go func() {
					c.Run()
					close(runDone)
				}()
				time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
				c.Stop()
				<-runDone
			}(retry)
		}
		// Multi goes through the same paths.
		m := NewMulti(&FileConfig{Server: addr, Retry: true, Mappings: []MapEntry{{Local: "8080", Map: 8080}, {Local: "8081", Map: 8081}}})
		wg.Add(1)
		go func() {
			defer wg.Done()
			runDone := make(chan struct{})
			go func() {
				m.Run()
				close(runDone)
			}()
			time.Sleep(time.Millisecond)
			m.Stop()
			<-runDone
		}()
		wg.Wait()
	}
	if accepted.Load() == 0 {
		t.Fatal("the race test never reached the server")
	}
}

func TestNewClientIDIsRandom(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := newClientID()
		if len(id) != 16 || seen[id] {
			t.Fatalf("client ID %q is malformed or repeated", id)
		}
		seen[id] = true
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	path := writeConfig(t, `{
		"server": " 1.2.3.4:9000 ",
		"token": "secret",
		"retry": true,
		"mappings": [
			{"name": "web", "local": "3000", "map": 8080},
			{"local": "127.0.0.1:22", "map": 6022}
		]
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server != "1.2.3.4:9000" || cfg.Token != "secret" || !cfg.Retry {
		t.Errorf("cfg = %+v", cfg)
	}
	want := []MapEntry{{Name: "web", Local: "3000", Map: 8080}, {Local: "127.0.0.1:22", Map: 6022}}
	if len(cfg.Mappings) != len(want) {
		t.Fatalf("mappings = %+v, want %+v", cfg.Mappings, want)
	}
	for i := range want {
		if cfg.Mappings[i] != want[i] {
			t.Errorf("mappings[%d] = %+v, want %+v", i, cfg.Mappings[i], want[i])
		}
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]string{
		`{"mappings":[{"local":"80","map":80}]}`:                                                 "server is required",
		`{"server":"1.2.3.4:9000"}`:                                                              "at least one mapping",
		`{"server":"1.2.3.4:9000","mappings":[]}`:                                                "at least one mapping",
		`{"server":"1.2.3.4:9000","mappings":[{"map":80}]}`:                                      "mappings[0].local is required",
		`{"server":"1.2.3.4:9000","mappings":[{"local":"80","map":0}]}`:                          "not a valid port",
		`{"server":"1.2.3.4:9000","mappings":[{"local":"80","map":70000}]}`:                      "not a valid port",
		`{"server":"1.2.3.4:9000","mappings":[{"local":"80","map":80},{"local":"81","map":80}]}`: "listed more than once",
		`{"server":"1.2.3.4:9000",`:                                                              "parse",
		``:                                                                                       "parse",
	}
	for body, want := range cases {
		_, err := LoadConfig(writeConfig(t, body))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("LoadConfig(%s) error = %v, want it to mention %q", body, err, want)
		}
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file should fail")
	}
}
