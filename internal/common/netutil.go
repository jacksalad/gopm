package common

import (
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
)

// NormalizeLocalAddr converts a bare port like "8080" to "127.0.0.1:8080".
// If the input already contains a colon, it is returned as-is.
func NormalizeLocalAddr(addr string) string {
	if strings.Contains(addr, ":") {
		return addr
	}
	if _, err := strconv.Atoi(addr); err == nil {
		return "127.0.0.1:" + addr
	}
	return addr
}

// Endpoint is one end of a Pipe: the connection plus optional buffered
// reader/writer wrappers that hold bytes already read from, or still pending
// on, the connection by an earlier handshake.
type Endpoint struct {
	Conn   net.Conn
	Reader io.Reader // defaults to Conn
	Writer io.Writer // defaults to Conn
}

func (e Endpoint) reader() io.Reader {
	if e.Reader != nil {
		return e.Reader
	}
	return e.Conn
}

func (e Endpoint) writer() io.Writer {
	if e.Writer != nil {
		return e.Writer
	}
	return e.Conn
}

// PipeStats reports the bytes copied in each direction by Pipe.
type PipeStats struct {
	AtoB int64 // a -> b
	BtoA int64 // b -> a
}

// Pipe copies data in both directions between two endpoints. It blocks until
// both directions are finished and closes both connections before returning.
//
// EOF is propagated as a half-close: when one side signals EOF, pending bytes
// are flushed and the other side receives EOF (CloseWrite) while data keeps
// flowing in the reverse direction. Closing both connections at the first EOF
// instead would cut off the response of any protocol that sends a request,
// shuts down its write side and waits for the answer.
func Pipe(a, b Endpoint) PipeStats {
	var st PipeStats
	var wg sync.WaitGroup

	copyDir := func(dst, src Endpoint, n *int64) {
		defer wg.Done()
		*n, _ = io.Copy(dst.writer(), src.reader())
		// Pending bytes must reach the peer before the EOF does.
		if f, ok := dst.writer().(interface{ Flush() error }); ok {
			f.Flush()
		}
		if cw, ok := dst.Conn.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Conn.Close() // cannot half-close: fall back to a full close
		}
	}

	wg.Add(2)
	go copyDir(b, a, &st.AtoB)
	go copyDir(a, b, &st.BtoA)
	wg.Wait()

	a.Conn.Close()
	b.Conn.Close()
	return st
}
