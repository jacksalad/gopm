package server

import (
	"bufio"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"gopm/internal/common"
	"gopm/internal/protocol"
)

const (
	acceptRetryDelay  = 500 * time.Millisecond // pause after a temporary accept error
	shutdownWriteWait = time.Second            // how long the shutdown notice may block
)

// timings collects the server's timeouts. Zero values select the defaults
// in defaultTimings.
type timings struct {
	firstMsg   time.Duration // unauthenticated connections must speak promptly
	pending    time.Duration // how long a visitor waits for the client to join
	heartbeat  time.Duration // a silent control connection is considered dead
	checkEvery time.Duration // heartbeat check period
}

// defaultTimings mirrors the client side (15s heartbeat, 45s timeout).
var defaultTimings = timings{
	firstMsg:   10 * time.Second,
	pending:    10 * time.Second,
	heartbeat:  45 * time.Second,
	checkEvery: 15 * time.Second,
}

// withDefaults returns t with every zero field taken from defaultTimings.
func (t timings) withDefaults() timings {
	d := defaultTimings
	if t.firstMsg <= 0 {
		t.firstMsg = d.firstMsg
	}
	if t.pending <= 0 {
		t.pending = d.pending
	}
	if t.heartbeat <= 0 {
		t.heartbeat = d.heartbeat
	}
	if t.checkEvery <= 0 {
		t.checkEvery = d.checkEvery
	}
	return t
}

// Mapping holds a single port mapping registration.
type Mapping struct {
	MapPort     int
	LocalAddr   string
	ClientName  string
	ClientID    string // instance ID of the registering client; enables takeover on reconnect
	ControlConn net.Conn
	Writer      *bufio.Writer
	writeMu     sync.Mutex // protects Writer from concurrent writes
	Reader      *bufio.Reader
	Listener    net.Listener
	lastSeen    atomic.Int64 // unix nano of the last control message
	done        chan struct{}
}

// PendingConn holds a public connection waiting for a client data connection.
type PendingConn struct {
	ConnID     string
	PublicConn net.Conn
	MapPort    int
	CreatedAt  time.Time
	timer      *time.Timer
}

// Config holds the server configuration. Zero values fall back to defaults
// so that legacy invocations (port + token only) keep working unchanged.
type Config struct {
	ControlPort  int
	Token        string
	MaxAuthFails int           // default DefaultMaxAuthFails
	BanDuration  time.Duration // default DefaultBanDuration
	AllowList    string        // comma-separated IPs/CIDRs; empty = allow all
	AllowPorts   string        // comma-separated ports/ranges clients may map; empty = allow all

	timings timings // optional overrides for tests; zero values use the defaults
}

// Server is the gopm server instance.
type Server struct {
	controlPort  int
	timings      timings
	token        string
	guard        *Guard
	allow        AllowList
	ports        PortRanges
	shutdownOnce sync.Once

	mu           sync.RWMutex
	mappings     map[int]*Mapping        // map_port -> Mapping
	pending      map[string]*PendingConn // conn_id -> PendingConn
	done         chan struct{}           // closed when shutdown starts: tells every loop to stop
	shutdownDone chan struct{}           // closed once Shutdown has finished its cleanup
	ln           net.Listener            // control port listener, bound by NewServer
	listen       func(network, address string) (net.Listener, error)
}

// NewServer creates a server and binds the control port, so that a listen
// failure is reported up front and Shutdown can always reach the listener.
func NewServer(cfg Config) (*Server, error) {
	allow, err := ParseAllowList(cfg.AllowList)
	if err != nil {
		return nil, err
	}
	ports, err := ParsePortRanges(cfg.AllowPorts)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.ControlPort))
	if err != nil {
		return nil, fmt.Errorf("listen on :%d: %w", cfg.ControlPort, err)
	}
	return &Server{
		controlPort:  cfg.ControlPort,
		timings:      cfg.timings.withDefaults(),
		token:        cfg.Token,
		guard:        NewGuard(cfg.MaxAuthFails, cfg.BanDuration),
		allow:        allow,
		ports:        ports,
		ln:           ln,
		listen:       net.Listen,
		mappings:     make(map[int]*Mapping),
		pending:      make(map[string]*PendingConn),
		done:         make(chan struct{}),
		shutdownDone: make(chan struct{}),
	}, nil
}

// Run serves the control port. It blocks until Shutdown has finished or a
// fatal error occurs.
func (s *Server) Run() error {
	common.Info("server listening on :%d", s.controlPort)
	switch {
	case s.token == "":
		common.Warn("no token configured; any client can register mappings on this server")
	case len(s.token) < 16:
		common.Warn("token is shorter than 16 characters; use a long random token (e.g. openssl rand -hex 32) to resist brute force")
	}
	if !s.allow.Empty() {
		common.Info("control port allow list active: %s", s.allow)
	}
	if !s.ports.Empty() {
		common.Info("map ports restricted to: %s", s.ports)
	}

	go s.guard.sweepLoop(s.done)

	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.done:
				s.waitShutdown()
				return nil // graceful shutdown
			default:
			}
			if isTemporary(err) {
				// Usually a transient resource shortage (e.g. out of file
				// descriptors); retry after a pause instead of spinning.
				common.Warn("temporary accept error: %v", err)
				select {
				case <-time.After(acceptRetryDelay):
				case <-s.done:
					s.waitShutdown()
					return nil
				}
				continue
			}
			return fmt.Errorf("accept: %w", err)
		}

		ip, src := remoteIP(conn)
		if s.guard.IsBanned(src, time.Now()) {
			common.Debug("rejecting banned source %s", src)
			conn.Close()
			continue
		}
		if !s.allow.Allows(ip) {
			common.Warn("control connection rejected by allow list: src=%s", src)
			s.guard.RecordFailure(src, time.Now())
			conn.Close()
			continue
		}

		go s.handleConn(conn)
	}
}

// Shutdown gracefully stops the server, notifying clients, closing all
// mappings and the listener. Safe to call multiple times (e.g. signal
// handler plus -timeout timer).
func (s *Server) Shutdown() {
	s.shutdownOnce.Do(func() {
		close(s.done)
		s.ln.Close()
		s.mu.Lock()
		for _, m := range s.mappings {
			s.notifyShutdown(m)
			s.removeMappingLocked(m)
		}
		s.mu.Unlock()
		close(s.shutdownDone)
	})
}

// waitShutdown blocks until Shutdown has finished its cleanup. Run must not
// return before that: callers exit the process as soon as Run returns, and
// Shutdown usually runs in another goroutine (signal handler, -timeout
// timer), so the exit would cut off the client notifications and the
// mapping cleanup still in progress.
func (s *Server) waitShutdown() {
	<-s.shutdownDone
}

// isTemporary reports whether an accept error is likely transient and thus
// worth retrying.
func isTemporary(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Temporary()
}

// notifyShutdown tells a client that the server is going away. The write is
// bounded by a deadline so an unresponsive client cannot stall the shutdown.
func (s *Server) notifyShutdown(m *Mapping) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.ControlConn.SetWriteDeadline(time.Now().Add(shutdownWriteWait))
	protocol.WriteMessage(m.Writer, &protocol.ShutdownMsg{
		Type:   protocol.TypeShutdown,
		Reason: "server shutting down",
	})
}

func (s *Server) handleConn(conn net.Conn) {
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)

	// Require the first message promptly so unauthenticated idle
	// connections cannot hold goroutines open indefinitely.
	conn.SetReadDeadline(time.Now().Add(s.timings.firstMsg))
	msgType, data, err := protocol.ReadMessage(reader)
	if err != nil {
		common.Warn("failed to read first message from %s: %v", conn.RemoteAddr(), err)
		conn.Close()
		return
	}
	conn.SetReadDeadline(time.Time{})

	switch msgType {
	case protocol.TypeRegister:
		var req protocol.RegisterReq
		if err := protocol.DecodeMessage(data, &req); err != nil {
			s.sendError(conn, writer, protocol.TypeRegisterErr, "invalid register message")
			return
		}
		s.handleRegister(conn, reader, writer, &req)

	case protocol.TypeJoin:
		var req protocol.JoinReq
		if err := protocol.DecodeMessage(data, &req); err != nil {
			s.sendError(conn, writer, protocol.TypeJoinErr, "invalid join message")
			return
		}
		s.handleJoin(conn, reader, writer, &req)

	default:
		common.Warn("unknown first message type %q from %s", msgType, conn.RemoteAddr())
		conn.Close()
	}
}

func (s *Server) handleRegister(conn net.Conn, reader *bufio.Reader, writer *bufio.Writer, req *protocol.RegisterReq) {
	// Validate token
	if !s.checkToken(req.Token) {
		_, src := remoteIP(conn)
		s.authFailed(conn, writer, protocol.TypeRegisterErr, src)
		return
	}

	// Validate map port
	if req.MapPort <= 0 || req.MapPort > 65535 {
		s.sendError(conn, writer, protocol.TypeRegisterErr, "invalid_map_port")
		return
	}
	if !s.ports.Allows(req.MapPort) {
		s.sendError(conn, writer, protocol.TypeRegisterErr, fmt.Sprintf("map port %d not allowed", req.MapPort))
		return
	}

	// Check port conflict
	s.mu.Lock()
	if old, exists := s.mappings[req.MapPort]; exists {
		// The same client instance may replace its own registration: after
		// a network blip the client reconnects within seconds, while the
		// server would otherwise keep the stale mapping until the heartbeat
		// timeout. Anyone else is still rejected.
		if req.ClientID == "" || old.ClientID != req.ClientID {
			s.mu.Unlock()
			s.sendError(conn, writer, protocol.TypeRegisterErr, fmt.Sprintf("map port %d already in use", req.MapPort))
			return
		}
		s.removeMappingLocked(old)
		common.Info("client %s reconnected, replacing stale mapping on :%d", displayName(req, conn), req.MapPort)
	}

	// Start map port listener
	mapLn, err := s.listen("tcp", fmt.Sprintf(":%d", req.MapPort))
	if err != nil {
		s.mu.Unlock()
		s.sendError(conn, writer, protocol.TypeRegisterErr, fmt.Sprintf("listen failed: %v", err))
		return
	}

	m := &Mapping{
		MapPort:     req.MapPort,
		LocalAddr:   req.LocalAddr,
		ClientName:  req.Name,
		ClientID:    req.ClientID,
		ControlConn: conn,
		Writer:      writer,
		Reader:      reader,
		Listener:    mapLn,
		done:        make(chan struct{}),
	}
	m.lastSeen.Store(time.Now().UnixNano())

	s.mappings[req.MapPort] = m
	s.mu.Unlock()

	// Send register_ok
	m.writeMu.Lock()
	err = protocol.WriteMessage(writer, &protocol.RegisterOK{
		Type:    protocol.TypeRegisterOK,
		MapPort: req.MapPort,
		Message: "ok",
	})
	m.writeMu.Unlock()
	if err != nil {
		common.Warn("failed to send register_ok: %v", err)
		s.removeMapping(m)
		return
	}
	_, src := remoteIP(conn)
	s.guard.RecordSuccess(src, time.Now())

	common.Info("client registered: name=%s map=%d local=%s", displayName(req, conn), req.MapPort, common.Sanitize(req.LocalAddr))
	common.Info("mapping listen started on :%d", req.MapPort)

	// Start accepting public connections on map port
	go s.acceptPublicConns(m)

	// Start heartbeat health check
	go s.healthCheck(m)

	// Read loop for control messages (ping)
	s.controlReadLoop(m)
}

// displayName returns the client name for logs, falling back to its address.
// The name is client-supplied, so it is sanitized before it reaches the log.
func displayName(req *protocol.RegisterReq, conn net.Conn) string {
	if req.Name == "" {
		return conn.RemoteAddr().String()
	}
	return common.Sanitize(req.Name)
}

func (s *Server) controlReadLoop(m *Mapping) {
	defer func() {
		s.removeMapping(m)
	}()

	for {
		msgType, data, err := protocol.ReadMessage(m.Reader)
		if err != nil {
			common.Info("control connection lost for map=%d", m.MapPort)
			return
		}

		m.lastSeen.Store(time.Now().UnixNano())

		switch msgType {
		case protocol.TypePing:
			var ping protocol.PingMsg
			if err := protocol.DecodeMessage(data, &ping); err != nil {
				continue
			}
			m.writeMu.Lock()
			err := protocol.WriteMessage(m.Writer, &protocol.PongMsg{
				Type: protocol.TypePong,
				Ts:   ping.Ts,
			})
			m.writeMu.Unlock()
			if err != nil {
				// Control connection is dead; returning triggers mapping
				// cleanup via the deferred removeMapping.
				common.Warn("failed to send pong map=%d: %v", m.MapPort, err)
				return
			}
			common.Debug("ping/pong map=%d", m.MapPort)

		default:
			common.Warn("unexpected message type %q on control connection map=%d", msgType, m.MapPort)
		}
	}
}

func (s *Server) acceptPublicConns(m *Mapping) {
	for {
		pubConn, err := m.Listener.Accept()
		if err != nil {
			select {
			case <-m.done:
				return // mapping removed
			default:
			}
			if isTemporary(err) {
				// Retry after a pause: leaving the loop here would leave the
				// mapping registered (the client still sees heartbeats) while
				// its port silently stops accepting visitors.
				common.Warn("temporary accept error on map port %d: %v", m.MapPort, err)
				select {
				case <-time.After(acceptRetryDelay):
				case <-m.done:
					return
				}
				continue
			}
			common.Warn("accept error on map port %d, removing mapping: %v", m.MapPort, err)
			s.removeMapping(m)
			return
		}

		go s.handlePublicConn(m, pubConn)
	}
}

func (s *Server) handlePublicConn(m *Mapping, pubConn net.Conn) {
	connID := common.GenerateConnID()
	srcAddr := pubConn.RemoteAddr().String()

	common.Info("new visitor map=%d src=%s conn_id=%s", m.MapPort, srcAddr, connID)

	pending := &PendingConn{
		ConnID:     connID,
		PublicConn: pubConn,
		MapPort:    m.MapPort,
		CreatedAt:  time.Now(),
	}

	s.mu.Lock()
	s.pending[connID] = pending
	pending.timer = time.AfterFunc(s.timings.pending, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		// A join may have taken the entry after Stop() reported the timer
		// had already fired; only drop the visitor if it is still pending.
		if cur, ok := s.pending[connID]; !ok || cur != pending {
			return
		}
		delete(s.pending, connID)
		common.Warn("pending timeout conn_id=%s", connID)
		pubConn.Close()
	})
	s.mu.Unlock()

	// Notify client via control connection (protected by writeMu)
	m.writeMu.Lock()
	err := protocol.WriteMessage(m.Writer, &protocol.NewConnMsg{
		Type:    protocol.TypeNewConn,
		ConnID:  connID,
		MapPort: m.MapPort,
		SrcAddr: srcAddr,
	})
	m.writeMu.Unlock()

	if err != nil {
		common.Warn("failed to send new_conn to client: %v", err)
		s.mu.Lock()
		if cur, ok := s.pending[connID]; ok && cur == pending {
			delete(s.pending, connID)
		}
		s.mu.Unlock()
		pending.timer.Stop()
		pubConn.Close()
	}
}

// healthCheck monitors heartbeat timeout for a mapping. If no message is
// received within the heartbeat timeout, the mapping is removed.
func (s *Server) healthCheck(m *Mapping) {
	ticker := time.NewTicker(s.timings.checkEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			lastSeen := time.Unix(0, m.lastSeen.Load())
			if time.Since(lastSeen) > s.timings.heartbeat {
				common.Warn("heartbeat timeout for map=%d, removing mapping", m.MapPort)
				s.removeMapping(m)
				return
			}
		case <-m.done:
			return
		}
	}
}

func (s *Server) handleJoin(conn net.Conn, reader *bufio.Reader, writer *bufio.Writer, req *protocol.JoinReq) {
	// Validate token
	if !s.checkToken(req.Token) {
		_, src := remoteIP(conn)
		s.authFailed(conn, writer, protocol.TypeJoinErr, src)
		return
	}

	s.mu.Lock()
	pending, ok := s.pending[req.ConnID]
	if !ok {
		s.mu.Unlock()
		s.sendError(conn, writer, protocol.TypeJoinErr, "conn_id not found")
		return
	}
	// Remove from pending and stop timeout timer
	delete(s.pending, req.ConnID)
	pending.timer.Stop()
	s.mu.Unlock()

	// Send join_ok
	if err := protocol.WriteMessage(writer, &protocol.JoinOK{
		Type:   protocol.TypeJoinOK,
		ConnID: req.ConnID,
	}); err != nil {
		common.Warn("failed to send join_ok: %v", err)
		conn.Close()
		pending.PublicConn.Close()
		return
	}

	common.Info("join success conn_id=%s", req.ConnID)
	_, src := remoteIP(conn)
	s.guard.RecordSuccess(src, time.Now())

	// Bridge: publicConn <-> dataConn. Route through the bufio reader/writer
	// so any bytes buffered past the join request are not lost (mirrors the
	// client-side bridge in client.handleNewConn).
	go func() {
		st := common.Pipe(
			common.Endpoint{Conn: conn, Reader: reader, Writer: writer},
			common.Endpoint{Conn: pending.PublicConn},
		)
		common.Debug("tunnel closed conn_id=%s visitor->client=%d client->visitor=%d bytes", req.ConnID, st.BtoA, st.AtoB)
	}()
}

func (s *Server) removeMapping(m *Mapping) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeMappingLocked(m)
}

// removeMappingLocked removes a mapping. Caller must hold s.mu. The removal
// is keyed on the mapping itself rather than its port: a delayed cleanup
// (e.g. the read loop of a connection that was already closed) must not
// tear down a newer registration that has since taken over the port.
func (s *Server) removeMappingLocked(m *Mapping) {
	if cur, ok := s.mappings[m.MapPort]; !ok || cur != m {
		return
	}

	// Signal accept loop and healthCheck to stop
	close(m.done)

	// Close listener
	if m.Listener != nil {
		m.Listener.Close()
	}

	// Close control connection
	if m.ControlConn != nil {
		m.ControlConn.Close()
	}

	// Clean up pending connections for this map port
	for id, p := range s.pending {
		if p.MapPort == m.MapPort {
			p.timer.Stop()
			p.PublicConn.Close()
			delete(s.pending, id)
		}
	}

	delete(s.mappings, m.MapPort)
	common.Info("client disconnected, mapping removed: :%d", m.MapPort)
}

func (s *Server) checkToken(clientToken string) bool {
	if s.token == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(s.token), []byte(clientToken)) == 1
}

// authFailed records a failed auth attempt against the source IP, slows the
// response down to throttle online guessing, and sends the error reply.
func (s *Server) authFailed(conn net.Conn, writer *bufio.Writer, msgType, src string) {
	common.Warn("auth failed: bad token src=%s", src)
	if d, banned := s.guard.RecordFailure(src, time.Now()); banned {
		common.Warn("source %s banned for %s after repeated auth failures", src, d)
	}
	time.Sleep(authFailDelay)
	s.sendError(conn, writer, msgType, "unauthorized")
}

func (s *Server) sendError(conn net.Conn, writer *bufio.Writer, msgType, errMsg string) {
	switch msgType {
	case protocol.TypeRegisterErr:
		protocol.WriteMessage(writer, &protocol.RegisterError{Type: msgType, Error: errMsg})
	case protocol.TypeJoinErr:
		protocol.WriteMessage(writer, &protocol.JoinError{Type: msgType, Error: errMsg})
	default:
		protocol.WriteMessage(writer, map[string]string{"type": msgType, "error": errMsg})
	}
	conn.Close()
}
