package client

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"gopm/internal/common"
	"gopm/internal/protocol"
)

// timings collects the client's intervals. Zero values select the defaults
// in defaultTimings.
type timings struct {
	dial      time.Duration // TCP connects
	handshake time.Duration // register / join replies must arrive within this
	ping      time.Duration // heartbeat interval
	pong      time.Duration // no pong for this long means the control connection is dead
	write     time.Duration // a ping that cannot be written in time means the peer is gone
	stable    time.Duration // sessions lasting at least this long reset the retry backoff
	retries   []time.Duration
}

// defaultTimings mirrors the server side (15s heartbeat, 45s timeout) and
// the backoff documented in doc.md: 1s -> 2s -> 5s -> 10s -> 10s ...
var defaultTimings = timings{
	dial:      5 * time.Second,
	handshake: 10 * time.Second,
	ping:      15 * time.Second,
	pong:      45 * time.Second,
	write:     10 * time.Second,
	stable:    30 * time.Second,
	retries:   []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second},
}

// withDefaults returns t with every zero field taken from defaultTimings.
func (t timings) withDefaults() timings {
	d := defaultTimings
	if t.dial <= 0 {
		t.dial = d.dial
	}
	if t.handshake <= 0 {
		t.handshake = d.handshake
	}
	if t.ping <= 0 {
		t.ping = d.ping
	}
	if t.pong <= 0 {
		t.pong = d.pong
	}
	if t.write <= 0 {
		t.write = d.write
	}
	if t.stable <= 0 {
		t.stable = d.stable
	}
	if len(t.retries) == 0 {
		t.retries = d.retries
	}
	return t
}

// errRegisterRejected marks server register rejections. These are permanent
// (e.g. map port already in use by another client), so retrying cannot
// succeed.
var errRegisterRejected = errors.New("register rejected by server")

// errStopped marks a handshake aborted because the client was stopped.
var errStopped = errors.New("client stopped")

// ClientConfig holds the client configuration.
type ClientConfig struct {
	ServerAddr string
	LocalAddr  string
	MapPort    int
	Token      string
	Name       string
	Retry      bool

	timings timings // optional overrides for tests; zero values use the defaults
}

// Client is the gopm client instance: one mapping carried by one control
// connection at a time.
type Client struct {
	cfg      ClientConfig
	clientID string

	mu          sync.Mutex // guards controlConn
	controlConn net.Conn   // current control connection; nil while disconnected

	done     chan struct{}
	stopOnce sync.Once
}

// NewClient creates a new client instance.
func NewClient(cfg ClientConfig) *Client {
	cfg.timings = cfg.timings.withDefaults()
	return &Client{
		cfg:      cfg,
		clientID: newClientID(),
		done:     make(chan struct{}),
	}
}

// newClientID returns a random identifier for this client instance. The
// server lets a client replace its own stale mapping after a reconnect
// (same client ID, same token); without it the re-registration would be
// rejected as "already in use" until the server's heartbeat timeout
// reclaims the port.
func newClientID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Fallback: timestamp-only ID if crypto/rand fails
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Run starts the client main loop with optional auto-reconnect.
func (c *Client) Run() error {
	if !c.cfg.Retry {
		// No retry: single attempt
		sess, err := c.connectAndRegister()
		if err != nil {
			if c.stopped() {
				return nil
			}
			return err
		}
		err = c.runSession(sess)
		if c.stopped() {
			return nil
		}
		return err
	}

	retryIdx := 0
	for {
		registered := false
		sess, err := c.connectAndRegister()
		if err == nil {
			registered = true
			started := time.Now()
			err = c.runSession(sess)
			// A session that lasted a while means the connection was
			// stable; start the next backoff over from the shortest delay.
			if time.Since(started) >= c.cfg.timings.stable {
				retryIdx = 0
			}
		}

		if errors.Is(err, errRegisterRejected) {
			return err // permanent failure; retrying cannot succeed
		}
		if c.stopped() {
			return nil
		}

		// The reason matters: "reconnecting..." alone does not tell an
		// unreachable server, a rejected handshake and a lost session apart.
		delay := c.cfg.timings.retries[retryIdx]
		if registered {
			common.Warn("control connection lost: %v; reconnecting in %s", err, delay)
		} else {
			common.Warn("%v; retrying in %s", err, delay)
		}

		select {
		case <-time.After(c.cfg.timings.retries[retryIdx]):
		case <-c.done:
			return nil
		}
		if retryIdx < len(c.cfg.timings.retries)-1 {
			retryIdx++
		}
	}
}

// stopped reports whether Stop has been called.
func (c *Client) stopped() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// setControlConn publishes conn as the connection Stop closes. It reports
// false if the client was stopped in the meantime, in which case the
// connection is closed right away. Both checks happen under the same lock
// as Stop, so a connection can never be left behind unclosed.
func (c *Client) setControlConn(conn net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped() {
		conn.Close()
		return false
	}
	c.controlConn = conn
	return true
}

// connectAndRegister establishes TCP connection and sends register.
func (c *Client) connectAndRegister() (*session, error) {
	common.Info("connecting to server %s", c.cfg.ServerAddr)

	conn, err := net.DialTimeout("tcp", c.cfg.ServerAddr, c.cfg.timings.dial)
	if err != nil {
		return nil, fmt.Errorf("dial server: %w", err)
	}
	// Publish the connection before the handshake: if the client is stopped
	// meanwhile, Stop closes it and the reads below fail instead of hanging.
	if !c.setControlConn(conn) {
		return nil, errStopped
	}
	sess := &session{
		conn:   conn,
		reader: bufio.NewReader(conn),
		writer: bufio.NewWriter(conn),
	}

	// Send register
	if err := protocol.WriteMessage(sess.writer, &protocol.RegisterReq{
		Type:      protocol.TypeRegister,
		MapPort:   c.cfg.MapPort,
		LocalAddr: c.cfg.LocalAddr,
		Token:     c.cfg.Token,
		Name:      c.cfg.Name,
		ClientID:  c.clientID,
	}); err != nil {
		sess.close()
		return nil, fmt.Errorf("send register: %w", err)
	}

	// Wait for register_ok
	msgType, data, err := readHandshake(sess.conn, sess.reader, c.cfg.timings.handshake)
	if err != nil {
		sess.close()
		return nil, fmt.Errorf("read register response: %w", err)
	}

	switch msgType {
	case protocol.TypeRegisterOK:
		var ok protocol.RegisterOK
		if err := protocol.DecodeMessage(data, &ok); err != nil {
			sess.close()
			return nil, fmt.Errorf("decode register_ok: %w", err)
		}
		common.Info("register success map=%d -> local=%s", c.cfg.MapPort, c.cfg.LocalAddr)
		return sess, nil

	case protocol.TypeRegisterErr:
		var regErr protocol.RegisterError
		if err := protocol.DecodeMessage(data, &regErr); err != nil {
			sess.close()
			return nil, fmt.Errorf("register failed (decode error: %v)", err)
		}
		sess.close()
		return nil, fmt.Errorf("%w: %s", errRegisterRejected, regErr.Error)

	default:
		sess.close()
		return nil, fmt.Errorf("unexpected response type: %s", msgType)
	}
}

// readHandshake reads one handshake message (register_ok, join_ok, ...). The
// read is bounded by wait so a peer that accepts the connection but never
// answers cannot hang the client.
func readHandshake(conn net.Conn, r *bufio.Reader, wait time.Duration) (msgType string, data []byte, err error) {
	conn.SetReadDeadline(time.Now().Add(wait))
	msgType, data, err = protocol.ReadMessage(r)
	conn.SetReadDeadline(time.Time{})
	return msgType, data, err
}

// session owns one control connection together with its buffered wrappers.
// Ownership is exclusive to the session's goroutines, so a reconnect never
// races with the cleanup of the session it replaces.
type session struct {
	conn      net.Conn
	reader    *bufio.Reader
	writer    *bufio.Writer
	lastPong  atomic.Int64 // unix nano of the last sign of life from the server
	closeOnce sync.Once
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.conn.Close()
	})
}

// runSession runs the control message read loop and heartbeat.
// Blocks until the connection is lost or shutdown.
func (c *Client) runSession(sess *session) error {
	defer sess.close()

	// register_ok just arrived, which counts as a sign of life.
	sess.lastPong.Store(time.Now().UnixNano())

	hbDone := make(chan struct{})
	defer close(hbDone)
	go c.heartbeatLoop(sess, hbDone)

	// Read loop
	for {
		msgType, data, err := protocol.ReadMessage(sess.reader)
		if err != nil {
			return fmt.Errorf("read error: %w", err)
		}

		switch msgType {
		case protocol.TypeNewConn:
			var msg protocol.NewConnMsg
			if err := protocol.DecodeMessage(data, &msg); err != nil {
				common.Warn("decode new_conn error: %v", err)
				continue
			}
			go c.handleNewConn(&msg)

		case protocol.TypePong:
			sess.lastPong.Store(time.Now().UnixNano())
			common.Debug("received pong")

		case protocol.TypeShutdown:
			var msg protocol.ShutdownMsg
			if err := protocol.DecodeMessage(data, &msg); err == nil {
				common.Info("server shutdown: %s", msg.Reason)
			}
			return fmt.Errorf("server shutdown")

		default:
			common.Warn("unexpected message type: %s", msgType)
		}
	}
}

// heartbeatLoop sends periodic pings over the control connection and watches
// for the server's pongs. A control connection can die without any error
// surfacing on the socket (network change, NAT timeout), so silence beyond
// pongTimeout is treated as a lost connection: closing it unblocks the read
// loop in runSession, which then reports the loss.
func (c *Client) heartbeatLoop(sess *session, sessionDone chan struct{}) {
	ticker := time.NewTicker(c.cfg.timings.ping)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			lastPong := time.Unix(0, sess.lastPong.Load())
			if since := time.Since(lastPong); since > c.cfg.timings.pong {
				common.Warn("no pong for %s, treating control connection as lost", since.Truncate(time.Second))
				sess.close()
				return
			}
			sess.conn.SetWriteDeadline(time.Now().Add(c.cfg.timings.write))
			if err := protocol.WriteMessage(sess.writer, &protocol.PingMsg{
				Type: protocol.TypePing,
				Ts:   time.Now().Unix(),
			}); err != nil {
				common.Warn("ping failed: %v", err)
				sess.close()
				return
			}
			sess.conn.SetWriteDeadline(time.Time{})
			common.Debug("sent ping")
		case <-sessionDone:
			return
		}
	}
}

// joinAttempts is how many data connections the client opens for one
// visitor before giving up. Setting one up can fail while the control
// connection is perfectly healthy (measured on a lossy public link: a few
// visitors in a thousand), and the visitor is waiting on the server the
// whole time.
const joinAttempts = 3

// errJoinRejected marks a join the server answered with join_error. The
// server has decided (unknown or expired conn_id), so another connection
// would only get the same answer.
var errJoinRejected = errors.New("server rejected join")

func (c *Client) handleNewConn(msg *protocol.NewConnMsg) {
	common.Info("new_conn conn_id=%s", msg.ConnID)

	// Open a data connection and join. An attempt that breaks before the
	// server answers is retried on a new connection: the visitor is still
	// pending on the server side, and the failure is the connection's, not
	// the request's.
	var dataConn net.Conn
	var dataReader *bufio.Reader
	var dataWriter *bufio.Writer
	for attempt := 1; ; attempt++ {
		conn, r, w, err := c.joinOnce(msg.ConnID)
		if err == nil {
			dataConn, dataReader, dataWriter = conn, r, w
			break
		}
		retry := attempt < joinAttempts && joinRetryable(err)
		if retry {
			common.Warn("join attempt %d/%d for conn_id=%s failed: %v; retrying", attempt, joinAttempts, msg.ConnID, err)
		} else {
			common.Warn("join failed conn_id=%s: %v", msg.ConnID, err)
			return
		}
	}

	// Dial local service
	localConn, err := net.DialTimeout("tcp", c.cfg.LocalAddr, c.cfg.timings.dial)
	if err != nil {
		common.Warn("dial local %s failed: %v", c.cfg.LocalAddr, err)
		dataConn.Close()
		return
	}

	common.Info("data tunnel established: conn_id=%s local=%s", msg.ConnID, c.cfg.LocalAddr)

	// Bridge: dataConn <-> localConn. The bufio wrappers carry any bytes the
	// join handshake left buffered on the data connection, so nothing is
	// lost. The localConn is used raw (no bufio wrapper).
	st := common.Pipe(
		common.Endpoint{Conn: dataConn, Reader: dataReader, Writer: dataWriter},
		common.Endpoint{Conn: localConn},
	)
	common.Info("tunnel closed conn_id=%s in=%d out=%d bytes", msg.ConnID, st.AtoB, st.BtoA)
}

// joinOnce opens a data connection and performs the join handshake for
// connID. On success the connection is ready to carry raw traffic; the
// bufio wrappers return with it because they may already hold traffic.
func (c *Client) joinOnce(connID string) (conn net.Conn, r *bufio.Reader, w *bufio.Writer, err error) {
	conn, err = net.DialTimeout("tcp", c.cfg.ServerAddr, c.cfg.timings.dial)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("dial server for data conn: %w", err)
	}
	w = bufio.NewWriter(conn)
	r = bufio.NewReader(conn)

	if err := protocol.WriteMessage(w, &protocol.JoinReq{
		Type:   protocol.TypeJoin,
		ConnID: connID,
		Token:  c.cfg.Token,
	}); err != nil {
		conn.Close()
		return nil, nil, nil, fmt.Errorf("send join: %w", err)
	}

	msgType, data, err := readHandshake(conn, r, c.cfg.timings.handshake)
	if err != nil {
		conn.Close()
		return nil, nil, nil, fmt.Errorf("read join response: %w", err)
	}

	switch msgType {
	case protocol.TypeJoinOK:
		return conn, r, w, nil
	case protocol.TypeJoinErr:
		var joinErr protocol.JoinError
		if err := protocol.DecodeMessage(data, &joinErr); err != nil {
			conn.Close()
			return nil, nil, nil, fmt.Errorf("%w (decode error: %v)", errJoinRejected, err)
		}
		conn.Close()
		return nil, nil, nil, fmt.Errorf("%w: %s", errJoinRejected, joinErr.Error)
	default:
		conn.Close()
		return nil, nil, nil, fmt.Errorf("unexpected join response type: %s", msgType)
	}
}

// joinRetryable reports whether a failed join attempt is worth repeating on
// a new connection: the connection broke before the server answered (EOF,
// reset, a refused dial). Anything else is final. A server that stayed
// silent until the deadline: the visitor's wait on the server side is over
// by then too, and the join may still be on its way, so a second one could
// only collide with it. A rejection: a new connection would get the same
// answer.
func joinRetryable(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return !ne.Timeout()
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Stop signals the client to stop.
func (c *Client) Stop() {
	c.stopOnce.Do(func() {
		close(c.done)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.controlConn != nil {
			c.controlConn.Close()
		}
	})
}
