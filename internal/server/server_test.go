package server

import (
	"bufio"
	"fmt"
	"net"
	"testing"
	"time"

	"gopm/internal/protocol"
)

// TestServerBansBruteForce verifies that repeated bad-token register
// attempts from one source IP get banned at the accept layer.
func TestServerBansBruteForce(t *testing.T) {
	// Grab a free port, then close the probe listener.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	s, err := NewServer(Config{
		ControlPort:  port,
		Token:        "correct-token-value",
		MaxAuthFails: 3,
		BanDuration:  time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { s.Run() }()
	defer s.Shutdown()
	time.Sleep(200 * time.Millisecond) // let the listener come up

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	badReg := `{"type":"register","map_port":18080,"token":"wrong"}` + "\n"

	// Burn through the failure budget; each attempt still gets a normal
	// register_error reply.
	for i := 0; i < 3; i++ {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(conn, badReg)
		msgType, _, err := protocol.ReadMessage(bufio.NewReader(conn))
		if err != nil || msgType != protocol.TypeRegisterErr {
			t.Fatalf("attempt %d: expected register_error, got type=%q err=%v", i, msgType, err)
		}
		conn.Close()
	}

	time.Sleep(200 * time.Millisecond) // let the ban commit land

	// The next connection from this IP must be dropped without a reply.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, badReg)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := protocol.ReadMessage(bufio.NewReader(conn)); err == nil {
		t.Fatal("banned IP should not receive a response")
	}
}
