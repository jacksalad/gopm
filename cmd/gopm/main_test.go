package main

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopm/internal/common"
)

// The tests here run the real binary as child processes. They cover what
// in-process tests cannot: what happens around process exit (signals,
// -timeout, cleanup that must finish before main returns) and the flag
// handling in main.

var binDir string

func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		os.RemoveAll(binDir)
	}
	os.Exit(code)
}

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// buildBinary returns the path of the gopm binary under test. It is
// $GOPM_TEST_BIN when set (for running cross-compiled tests on a machine
// without the Go toolchain); otherwise gopm is compiled once per test run.
func buildBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GOPM_TEST_BIN"); p != "" {
		return p
	}
	buildOnce.Do(func() {
		if _, err := exec.LookPath("go"); err != nil {
			buildErr = err
			return
		}
		dir, err := os.MkdirTemp("", "gopm-test-bin-")
		if err != nil {
			buildErr = err
			return
		}
		binDir = dir
		binPath = filepath.Join(dir, "gopm")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput()
		if err != nil {
			buildErr = errors.New(string(out))
		}
	})
	if buildErr != nil {
		t.Skipf("cannot build gopm here: %v", buildErr)
	}
	return binPath
}

// freePorts returns n distinct currently free TCP ports on localhost.
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	// Hold all listeners at once so the ports are distinct, then release
	// them before returning.
	var listeners []net.Listener
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	ports := make([]int, n)
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, l)
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	return ports
}

// syncBuffer is a concurrency-safe byte buffer: the child's output is
// piped into it by a goroutine while the test reads it.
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

func (s *syncBuffer) contains(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Contains(s.b.Bytes(), []byte(substr))
}

// proc is a gopm child process.
type proc struct {
	cmd     *exec.Cmd
	out     syncBuffer    // combined stdout and stderr
	done    chan struct{} // closed once the process has exited
	waitErr error         // result of Wait, set before done is closed
}

// startProc starts the binary; it is killed if still running when the test
// ends.
func startProc(t *testing.T, bin string, args ...string) *proc {
	t.Helper()
	p := &proc{cmd: exec.Command(bin, args...), done: make(chan struct{})}
	p.cmd.Stdout = &p.out
	p.cmd.Stderr = &p.out
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.waitErr = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() { p.kill() })
	return p
}

// exitCode waits for the process to exit on its own and returns its code.
func (p *proc) exitCode(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-p.done:
		var ee *exec.ExitError
		switch {
		case p.waitErr == nil:
			return 0
		case errors.As(p.waitErr, &ee):
			return ee.ExitCode()
		default:
			t.Fatalf("waiting for gopm: %v", p.waitErr)
			return -1
		}
	case <-time.After(timeout):
		t.Fatalf("gopm %v did not exit within %s; output:\n%s", p.cmd.Args, timeout, p.out.String())
		return -1
	}
}

// kill terminates the process unless it has already exited.
func (p *proc) kill() {
	select {
	case <-p.done:
	default:
		p.cmd.Process.Kill()
		<-p.done
	}
}

// signal sends sig to the process.
func (p *proc) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal %v: %v", sig, err)
	}
}

// waitOutput polls until the process output contains substr.
func (p *proc) waitOutput(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !p.out.contains(substr) {
		select {
		case <-p.done:
			// The process exited; Wait has returned, so its output is
			// complete and this last look is conclusive.
			if p.out.contains(substr) {
				return
			}
			t.Fatalf("gopm exited before logging %q; output:\n%s", substr, p.out.String())
			return
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("gopm did not log %q in time; output:\n%s", substr, p.out.String())
		}
	}
}

// waitAccept polls until something accepts TCP connections on addr.
func waitAccept(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listened on %s in time", addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func addr(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

// Shutdown runs in the -timeout goroutine while main returns as soon as Run
// does. The process must not exit before the shutdown notice is out and the
// mappings are cleaned up, or the client just sees a dropped connection.
func TestServerTimeoutNotifiesClientsBeforeExiting(t *testing.T) {
	bin := buildBinary(t)
	ports := freePorts(t, 3)
	ctrl, mapPort, local := ports[0], ports[1], addr(ports[2]) // nothing listens on local

	srv := startProc(t, bin, "-mode", "server", "-port", strconv.Itoa(ctrl), "-timeout", "1")
	waitAccept(t, addr(ctrl))

	cli := startProc(t, bin, "-mode", "client", "-server", addr(ctrl), "-local", local, "-map", strconv.Itoa(mapPort))
	cli.waitOutput(t, "register success map="+strconv.Itoa(mapPort))

	if code := cli.exitCode(t, 15*time.Second); code != 1 {
		t.Errorf("client exit code = %d, want 1 (its mapping is gone); output:\n%s", code, cli.out.String())
	}
	if !cli.out.contains("server shutdown: server shutting down") {
		t.Errorf("client did not get the shutdown notice; output:\n%s", cli.out.String())
	}

	if code := srv.exitCode(t, 10*time.Second); code != 0 {
		t.Errorf("server exit code = %d, want 0; output:\n%s", code, srv.out.String())
	}
	if !srv.out.contains("client disconnected, mapping removed") {
		t.Errorf("server exited before cleaning up its mappings; output:\n%s", srv.out.String())
	}
}

// Exit codes and messages of the flag validation in main.
func TestFlagErrors(t *testing.T) {
	bin := buildBinary(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no mode", nil, "-mode must be 'server' or 'client'"},
		{"server without port", []string{"-mode", "server"}, "-port is required in server mode"},
		{"client incomplete", []string{"-mode", "client", "-server", "1.2.3.4:1"}, "-server, -local, and -map are required in client mode"},
		{"bad allow list", []string{"-mode", "server", "-port", "29500", "-allow", "nope"}, "invalid allow list entry"},
		{"bad allow ports", []string{"-mode", "server", "-port", "29500", "-allow-ports", "70000"}, "invalid port"},
		{"config with local", []string{"-mode", "client", "-config", "x.json", "-local", "80"}, "-config cannot be combined with -local, -map or -name"},
		{"config missing", []string{"-mode", "client", "-config", filepath.Join(t.TempDir(), "missing.json")}, "error:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := startProc(t, bin, c.args...)
			if code := p.exitCode(t, 10*time.Second); code != 1 {
				t.Errorf("exit code = %d, want 1; output:\n%s", code, p.out.String())
			}
			if !p.out.contains(c.want) {
				t.Errorf("output lacks %q:\n%s", c.want, p.out.String())
			}
		})
	}
}

func TestVersionFlag(t *testing.T) {
	bin := buildBinary(t)
	p := startProc(t, bin, "-version")
	if code := p.exitCode(t, 10*time.Second); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got := p.out.String(); got != "gopm "+common.Version+"\n" {
		t.Errorf("output = %q", got)
	}
}

// On Windows child processes cannot be sent SIGINT/SIGTERM; the Windows
// behavior (-timeout) is covered above.
func TestSignalsStopCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt/SIGTERM cannot be delivered to a child process on Windows")
	}
	bin := buildBinary(t)
	ports := freePorts(t, 3)
	ctrl, mapPort, local := ports[0], ports[1], addr(ports[2])

	// The server is stopped with SIGTERM: it must tell its clients, finish
	// the cleanup and exit 0.
	srv := startProc(t, bin, "-mode", "server", "-port", strconv.Itoa(ctrl))
	waitAccept(t, addr(ctrl))
	cli := startProc(t, bin, "-mode", "client", "-server", addr(ctrl), "-local", local, "-map", strconv.Itoa(mapPort))
	cli.waitOutput(t, "register success map="+strconv.Itoa(mapPort))
	srv.signal(t, syscall.SIGTERM)
	srv.waitOutput(t, "server stopped")
	if code := srv.exitCode(t, 10*time.Second); code != 0 {
		t.Errorf("server exit code after SIGTERM = %d, want 0; output:\n%s", code, srv.out.String())
	}
	if code := cli.exitCode(t, 10*time.Second); code != 1 {
		t.Errorf("client exit code = %d, want 1; output:\n%s", code, cli.out.String())
	}
	if !cli.out.contains("server shutdown: server shutting down") {
		t.Errorf("client did not get the shutdown notice; output:\n%s", cli.out.String())
	}

	// A client stopped with SIGINT exits 0, as does a server stopped with it.
	srv2 := startProc(t, bin, "-mode", "server", "-port", strconv.Itoa(ctrl))
	waitAccept(t, addr(ctrl))
	cli2 := startProc(t, bin, "-mode", "client", "-server", addr(ctrl), "-local", local, "-map", strconv.Itoa(mapPort))
	cli2.waitOutput(t, "register success map="+strconv.Itoa(mapPort))
	cli2.signal(t, syscall.SIGINT)
	cli2.waitOutput(t, "client stopped")
	if code := cli2.exitCode(t, 10*time.Second); code != 0 {
		t.Errorf("client exit code after SIGINT = %d, want 0; output:\n%s", code, cli2.out.String())
	}
	srv2.signal(t, syscall.SIGINT)
	srv2.waitOutput(t, "server stopped")
	if code := srv2.exitCode(t, 10*time.Second); code != 0 {
		t.Errorf("server exit code after SIGINT = %d, want 0; output:\n%s", code, srv2.out.String())
	}
}
