package common

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"
)

func TestNormalizeLocalAddr(t *testing.T) {
	cases := map[string]string{
		"8080":               "127.0.0.1:8080",
		"127.0.0.1:8080":     "127.0.0.1:8080",
		"192.168.1.100:3306": "192.168.1.100:3306",
		"localhost:3000":     "localhost:3000",
		"[::1]:8080":         "[::1]:8080",
		"localhost":          "localhost",
		"":                   "",
	}
	for in, want := range cases {
		if got := NormalizeLocalAddr(in); got != want {
			t.Errorf("NormalizeLocalAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"dev-macbook":              "dev-macbook",
		"内网-01":                    "内网-01",
		"evil\n2026 [WARN] forged": "evil_2026 [WARN] forged",
		"a\r\nb\x00c":              "a__b_c",
		"\x1b[31mred\x1b[0m":       "_[31mred_[0m",
		"tab\there":                "tab_here",
	}
	for in, want := range cases {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

// socketPair returns the two ends of a connected TCP pair.
func socketPair(t *testing.T) (client, srv net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type accepted struct {
		conn net.Conn
		err  error
	}
	ch := make(chan accepted, 1)
	go func() {
		c, err := ln.Accept()
		ch <- accepted{c, err}
	}()
	var dialErr error
	client, dialErr = net.Dial("tcp", ln.Addr().String())
	if dialErr != nil {
		t.Fatal(dialErr)
	}
	got := <-ch
	if got.err != nil {
		t.Fatal(got.err)
	}
	t.Cleanup(func() {
		client.Close()
		got.conn.Close()
	})
	return client, got.conn
}

// A request followed by a half-close must still get its response: closing
// both connections at the first EOF cuts the answer off.
func TestPipePropagatesHalfClose(t *testing.T) {
	a1, a2 := socketPair(t) // a1 is piped, a2 plays the remote peer of a
	b1, b2 := socketPair(t)
	deadline := time.Now().Add(5 * time.Second)
	a2.SetDeadline(deadline)
	b2.SetDeadline(deadline)

	done := make(chan PipeStats, 1)
	go func() { done <- Pipe(Endpoint{Conn: a1}, Endpoint{Conn: b1}) }()

	a2.Write([]byte("request"))
	a2.(*net.TCPConn).CloseWrite()

	// b receives the request and then EOF, while the reverse direction is
	// still open for the response.
	got, err := io.ReadAll(b2)
	if err != nil || string(got) != "request" {
		t.Fatalf("b read %q, %v; want request then EOF", got, err)
	}
	b2.Write([]byte("response"))
	b2.Close()

	got, err = io.ReadAll(a2)
	if err != nil || string(got) != "response" {
		t.Fatalf("a read %q, %v; want response then EOF", got, err)
	}

	select {
	case st := <-done:
		if st.AtoB != int64(len("request")) || st.BtoA != int64(len("response")) {
			t.Errorf("stats = %+v, want %d/%d bytes", st, len("request"), len("response"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pipe did not return")
	}

	// Both piped connections are closed on return.
	for name, c := range map[string]net.Conn{"a1": a1, "b1": b1} {
		if _, err := c.Write([]byte("x")); err == nil {
			t.Errorf("%s still open after Pipe returned", name)
		}
	}
}

// When one side goes away completely the tunnel ends and both connections
// are closed.
func TestPipeEndsWhenPeerCloses(t *testing.T) {
	a1, a2 := socketPair(t)
	b1, b2 := socketPair(t)
	b2.SetDeadline(time.Now().Add(5 * time.Second))

	done := make(chan struct{})
	go func() {
		Pipe(Endpoint{Conn: a1}, Endpoint{Conn: b1})
		close(done)
	}()

	a2.Close()

	// b sees EOF and, once it closes its side, Pipe returns.
	if _, err := b2.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("b read err = %v, want EOF", err)
	}
	b2.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Pipe did not return after both sides closed")
	}
}

// Bytes still pending in a handshake's buffered writer, and bytes its
// buffered reader already pulled off the wire, must both be forwarded.
func TestPipeCarriesHandshakeLeftovers(t *testing.T) {
	a1, a2 := socketPair(t)
	b1, b2 := socketPair(t)
	deadline := time.Now().Add(5 * time.Second)
	a2.SetDeadline(deadline)
	b2.SetDeadline(deadline)

	aw := bufio.NewWriter(a1)
	aw.WriteString("buffered-from-a")
	ar := bufio.NewReader(a1)
	a2.Write([]byte("hello"))
	if _, err := ar.ReadByte(); err != nil { // "ello" now sits in ar's buffer
		t.Fatal(err)
	}

	bw := bufio.NewWriter(b1)
	bw.WriteString("buffered-from-b")
	br := bufio.NewReader(b1)
	b2.Write([]byte("world"))
	if _, err := br.ReadByte(); err != nil { // "orld" now sits in br's buffer
		t.Fatal(err)
	}

	done := make(chan PipeStats, 1)
	go func() {
		done <- Pipe(
			Endpoint{Conn: a1, Reader: ar, Writer: aw},
			Endpoint{Conn: b1, Reader: br, Writer: bw},
		)
	}()

	a2.(*net.TCPConn).CloseWrite()
	if got, err := io.ReadAll(b2); err != nil || string(got) != "buffered-from-bello" {
		t.Fatalf("b read %q, %v", got, err)
	}
	b2.(*net.TCPConn).CloseWrite()
	if got, err := io.ReadAll(a2); err != nil || string(got) != "buffered-from-aorld" {
		t.Fatalf("a read %q, %v", got, err)
	}

	select {
	case st := <-done:
		if st.AtoB != 4 || st.BtoA != 4 {
			t.Errorf("stats = %+v, want 4/4 bytes copied from the wires", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pipe did not return")
	}
}
