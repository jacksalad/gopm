package server

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"testing"
	"time"

	"gopm/internal/protocol"
)

// fastTimings returns test timings: the three timeouts as given, and a
// heartbeat check period fine enough not to blur the heartbeat timeout.
func fastTimings(firstMsg, pending, heartbeat time.Duration) timings {
	return timings{firstMsg: firstMsg, pending: pending, heartbeat: heartbeat, checkEvery: heartbeat / 4}
}

func quietLog(t *testing.T) {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
}

// Unauthenticated connections must speak promptly: a silent one is closed
// instead of holding a goroutine open.
func TestFirstMessageTimeoutDropsSilentConnection(t *testing.T) {
	quietLog(t)
	const firstMsg = 50 * time.Millisecond
	_, addr := newTestServer(t, Config{timings: fastTimings(firstMsg, time.Second, time.Second)})

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	start := time.Now()
	expectClosed(t, conn, bufio.NewReader(conn), "silent connection")
	// The read in expectClosed only proves the server closed the connection
	// eventually; it has to be the first-message timeout, not something slower.
	if elapsed := time.Since(start); elapsed > 10*firstMsg {
		t.Errorf("silent connection closed after %v, want about %v", elapsed, firstMsg)
	}
}

// A visitor that no client joins is closed once the pending window is over;
// the mapping stays, and a join that arrives too late is rejected.
func TestPendingTimeoutClosesVisitor(t *testing.T) {
	quietLog(t)
	const pending = 50 * time.Millisecond
	// The control connection never pings, so the heartbeat timeout is kept
	// far away: it must not remove the mapping while the test still checks it.
	s, addr := newTestServer(t, Config{timings: fastTimings(time.Second, pending, 10*time.Second)})

	mapPort := freePort(t)
	ctrl, ctrlR, rep := rawHandshake(t, addr, registerReq(mapPort, ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("reply = %+v, want register_ok", rep)
	}

	visitor, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", mapPort))
	if err != nil {
		t.Fatal(err)
	}
	defer visitor.Close()

	ctrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, data, err := protocol.ReadMessage(ctrlR)
	ctrl.SetReadDeadline(time.Time{})
	if err != nil || msgType != protocol.TypeNewConn {
		t.Fatalf("control connection got %s, %v; want new_conn", msgType, err)
	}
	var notice protocol.NewConnMsg
	if err := protocol.DecodeMessage(data, &notice); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	visitor.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := visitor.Read(make([]byte, 1)); err == nil {
		t.Fatal("visitor not closed after the pending timeout")
	}
	if elapsed := time.Since(start); elapsed > 10*pending {
		t.Errorf("visitor closed after %v, want about %v", elapsed, pending)
	}

	s.mu.RLock()
	n := len(s.pending)
	s.mu.RUnlock()
	if n != 0 {
		t.Errorf("%d pending connections left behind", n)
	}
	if c := mappingCount(s); c != 1 {
		t.Fatalf("mapping count = %d, want 1: a visitor timing out must not cost the mapping", c)
	}

	// Too late: the join is answered, not bridged to the dead visitor.
	req := &protocol.JoinReq{Type: protocol.TypeJoin, ConnID: notice.ConnID}
	join, joinR, rep := rawHandshake(t, addr, req)
	if rep.msgType != protocol.TypeJoinErr || rep.errText != "conn_id not found" {
		t.Errorf("late join: reply = %+v, want conn_id not found", rep)
	}
	expectClosed(t, join, joinR, "late join")
}

// A control connection that goes silent is considered dead: its mapping is
// removed and the control connection closed.
func TestHeartbeatTimeoutRemovesSilentMapping(t *testing.T) {
	quietLog(t)
	const heartbeat = 80 * time.Millisecond
	s, addr := newTestServer(t, Config{timings: fastTimings(time.Second, time.Second, heartbeat)})

	ctrl, ctrlR, rep := rawHandshake(t, addr, registerReq(freePort(t), ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("reply = %+v, want register_ok", rep)
	}

	waitMappingCount(t, s, 0)
	expectClosed(t, ctrl, ctrlR, "control connection of a silent client")
}

// ... while one that keeps pinging survives far longer than the timeout.
func TestHeartbeatPingsKeepMappingAlive(t *testing.T) {
	quietLog(t)
	const heartbeat = 200 * time.Millisecond
	s, addr := newTestServer(t, Config{timings: fastTimings(time.Second, time.Second, heartbeat)})

	ctrl, ctrlR, rep := rawHandshake(t, addr, registerReq(freePort(t), ""))
	if rep.msgType != protocol.TypeRegisterOK {
		t.Fatalf("reply = %+v, want register_ok", rep)
	}

	// Several heartbeat timeouts' worth of pings, each answered with a pong.
	ctrl.SetDeadline(time.Now().Add(3 * time.Second))
	w := bufio.NewWriter(ctrl)
	pings := 0
	for start := time.Now(); time.Since(start) < 5*heartbeat; pings++ {
		if err := protocol.WriteMessage(w, &protocol.PingMsg{Type: protocol.TypePing}); err != nil {
			t.Fatalf("ping %d: %v", pings, err)
		}
		msgType, _, err := protocol.ReadMessage(ctrlR)
		if err != nil || msgType != protocol.TypePong {
			t.Fatalf("answer to ping %d: %s, %v; want pong", pings, msgType, err)
		}
		time.Sleep(heartbeat / 4)
	}
	if pings < 10 {
		t.Fatalf("only %d pings exchanged; the test did not exercise the heartbeat", pings)
	}
	if c := mappingCount(s); c != 1 {
		t.Fatalf("mapping count = %d, want 1: a pinging client must not time out", c)
	}
}
