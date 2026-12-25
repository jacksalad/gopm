package client

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"gopm/internal/protocol"
)

// fakeServer is a minimal gopm server for the join handshake: it answers
// the register and hands out the control connection. Data connections are
// treated in order of arrival: the first break ones are closed without an
// answer (what a connection that broke on its way looks like), then reject
// ones get join_error, then silent ones are left unanswered; every other
// one gets join_ok and is handed out as a tunnel for the test to use.
type fakeServer struct {
	addr      string
	control   chan net.Conn // the control connection, once registered
	registers chan struct{} // one value per register received
	joins     chan protocol.JoinReq
	tunnels   chan net.Conn // data connections answered with join_ok

	seen    atomic.Int32 // joins handled so far
	breaks  atomic.Int32
	rejects atomic.Int32
	silent  atomic.Int32
}

func startFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	s := &fakeServer{
		control:   make(chan net.Conn, 1),
		registers: make(chan struct{}, 16),
		joins:     make(chan protocol.JoinReq, 16),
		tunnels:   make(chan net.Conn, 16),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.addr = ln.Addr().String()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	return s
}

func (s *fakeServer) handle(conn net.Conn) {
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	msgType, data, err := protocol.ReadMessage(r)
	if err != nil {
		conn.Close()
		return
	}

	switch msgType {
	case protocol.TypeRegister:
		s.registers <- struct{}{}
		if protocol.WriteMessage(w, &protocol.RegisterOK{Type: protocol.TypeRegisterOK}) != nil {
			conn.Close()
			return
		}
		s.control <- conn
		io.Copy(io.Discard, r) // stays open until the client goes away
		conn.Close()

	case protocol.TypeJoin:
		var req protocol.JoinReq
		json.Unmarshal(data, &req)
		s.joins <- req

		n := s.seen.Add(1)
		switch {
		case n <= s.breaks.Load():
			conn.Close()
		case n <= s.breaks.Load()+s.rejects.Load():
			protocol.WriteMessage(w, &protocol.JoinError{Type: protocol.TypeJoinErr, Error: "conn_id not found", ConnID: req.ConnID})
			conn.Close()
		case n <= s.breaks.Load()+s.rejects.Load()+s.silent.Load():
			io.Copy(io.Discard, conn)
			conn.Close()
		default:
			if protocol.WriteMessage(w, &protocol.JoinOK{Type: protocol.TypeJoinOK, ConnID: req.ConnID}) != nil {
				conn.Close()
				return
			}
			s.tunnels <- conn // the test owns it now
		}

	default:
		conn.Close()
	}
}

// startEcho runs a service that streams every byte straight back.
func startEcho(t *testing.T) string {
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
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// joinClient starts a client against the fake server with echoAddr as its
// local service, and returns the control connection it registered with.
func joinClient(t *testing.T, s *fakeServer, echoAddr string, tm timings) net.Conn {
	t.Helper()
	cfg := testConfig(s.addr, false, tm)
	cfg.LocalAddr = echoAddr
	runClient(t, cfg)

	select {
	case ctrl := <-s.control:
		<-s.registers
		return ctrl
	case <-time.After(3 * time.Second):
		t.Fatal("client did not register")
		return nil
	}
}

func notifyNewConn(t *testing.T, ctrl net.Conn, connID string) {
	t.Helper()
	err := protocol.WriteMessage(bufio.NewWriter(ctrl), &protocol.NewConnMsg{
		Type:    protocol.TypeNewConn,
		ConnID:  connID,
		MapPort: 8080,
	})
	if err != nil {
		t.Fatalf("sending new_conn: %v", err)
	}
}

func recvJoin(t *testing.T, s *fakeServer, connID string) {
	t.Helper()
	select {
	case req := <-s.joins:
		if req.Type != protocol.TypeJoin || req.ConnID != connID || req.Token != "secret" {
			t.Errorf("join = %+v, want a join for %s with the token", req, connID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no join for conn_id %s arrived", connID)
	}
}

func recvTunnel(t *testing.T, s *fakeServer) net.Conn {
	t.Helper()
	select {
	case conn := <-s.tunnels:
		t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(3 * time.Second):
		t.Fatal("no data connection was answered with join_ok")
		return nil
	}
}

// expectQuiet fails the test if the client sends another join or starts a
// new control connection within a moment.
func expectQuiet(t *testing.T, s *fakeServer) {
	t.Helper()
	select {
	case req := <-s.joins:
		t.Fatalf("client sent another join (%+v)", req)
	case <-s.registers:
		t.Fatal("client reconnected; the control session was not affected")
	case <-time.After(200 * time.Millisecond):
	}
}

// roundTrip sends a line through the data connection and returns what the
// client's local service answered on it.
func roundTrip(t *testing.T, conn net.Conn, line string) string {
	t.Helper()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte(line)); err != nil {
		t.Fatalf("writing to the data connection: %v", err)
	}
	got, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("reading from the data connection: %v", err)
	}
	return got
}

// A data connection can break before the server answers the join although
// the control connection is fine. The visitor is still pending on the
// server side, so the join is repeated on a new connection.
func TestJoinRetriedWhenDataConnBreaks(t *testing.T) {
	quietLog(t)
	s := startFakeServer(t)
	s.breaks.Store(2) // two broken attempts; the third one gets through
	ctrl := joinClient(t, s, startEcho(t), timings{})

	notifyNewConn(t, ctrl, "c_test_1")
	recvJoin(t, s, "c_test_1")
	recvJoin(t, s, "c_test_1")
	recvJoin(t, s, "c_test_1")

	// The third connection is a working tunnel to the local service.
	if got := roundTrip(t, recvTunnel(t, s), "ping\n"); got != "ping\n" {
		t.Fatalf("local service answered %q, want %q", got, "ping\n")
	}
	expectQuiet(t, s)
}

// join_error is the server's final word (unknown or expired conn_id): a new
// connection would only get the same answer.
func TestJoinRejectionIsNotRetried(t *testing.T) {
	quietLog(t)
	s := startFakeServer(t)
	s.rejects.Store(1)
	ctrl := joinClient(t, s, startEcho(t), timings{})

	notifyNewConn(t, ctrl, "c_test_1")
	recvJoin(t, s, "c_test_1")
	expectQuiet(t, s)
}

// When every attempt breaks the client gives up after joinAttempts, and the
// control session is unaffected.
func TestJoinGivesUpAfterRetries(t *testing.T) {
	quietLog(t)
	s := startFakeServer(t)
	s.breaks.Store(100)
	ctrl := joinClient(t, s, startEcho(t), timings{})

	notifyNewConn(t, ctrl, "c_test_1")
	for i := 0; i < joinAttempts; i++ {
		recvJoin(t, s, "c_test_1")
	}
	expectQuiet(t, s)
}

// A server that stays silent until the deadline is final: the visitor's wait
// on the server side is over by then too.
func TestJoinReplyTimeoutIsNotRetried(t *testing.T) {
	quietLog(t)
	s := startFakeServer(t)
	s.silent.Store(100)
	ctrl := joinClient(t, s, startEcho(t), timings{handshake: 50 * time.Millisecond})

	notifyNewConn(t, ctrl, "c_test_1")
	recvJoin(t, s, "c_test_1")
	expectQuiet(t, s)
}

func TestJoinRetryable(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	cases := map[string]struct {
		err  error
		want bool
	}{
		"EOF":                   {io.EOF, true},
		"unexpected EOF":        {io.ErrUnexpectedEOF, true},
		"reset":                 {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true},
		"wrapped EOF":           {fmt.Errorf("read join response: %w", io.EOF), true},
		"refused dial":          {refused, true},
		"dial timeout":          {&net.OpError{Op: "dial", Err: timeoutError{}}, false},
		"read deadline":         {&net.OpError{Op: "read", Err: timeoutError{}}, false},
		"rejected":              {fmt.Errorf("%w: conn_id not found", errJoinRejected), false},
		"garbage from the peer": {errors.New("invalid message: unexpected end of JSON input"), false},
	}
	for name, c := range cases {
		if got := joinRetryable(c.err); got != c.want {
			t.Errorf("%s: joinRetryable = %v, want %v", name, got, c.want)
		}
	}
}

// timeoutError is a net.Error that reports a timeout.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
