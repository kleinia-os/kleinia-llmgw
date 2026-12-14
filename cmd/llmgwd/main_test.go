package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLoadOrCreateToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run", "token")

	token, err := loadOrCreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 48 || strings.ContainsAny(token, " \n") {
		t.Fatalf("token %q: want 48 hex characters", token)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file mode %o, want 600", perm)
	}

	// An existing file is reused; whitespace around the secret is not part
	// of it, so `echo secret > file` works.
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := loadOrCreateToken(path)
	if err != nil || again != token {
		t.Fatalf("reload = %q, %v; want the stored token", again, err)
	}

	// A blank file is treated as missing and replaced.
	if err := os.WriteFile(path, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh, err := loadOrCreateToken(path)
	if err != nil || fresh == "" || fresh == token {
		t.Fatalf("blank file: got %q, %v; want a new token", fresh, err)
	}

	if tok, err := loadOrCreateToken(""); tok != "" || err != nil {
		t.Fatalf("empty path must disable the token, got %q, %v", tok, err)
	}
}

func TestSeedPrices(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	seed := filepath.Join(dir, "seed.json")
	if err := os.WriteFile(seed, []byte(`{"models": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seedPrices(path, seed); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != `{"models": {}}` {
		t.Fatalf("seed not copied: %q, %v", b, err)
	}
	// An existing state file is never overwritten.
	if err := os.WriteFile(path, []byte(`{"models": {"m": {}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := seedPrices(path, seed); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != `{"models": {"m": {}}}` {
		t.Fatalf("state file overwritten: %s", b)
	}
	// A seed that cannot be read is an error, not an empty table.
	if err := seedPrices(filepath.Join(dir, "other.json"), filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing seed accepted")
	}
}

func TestListenBindsAddrWhenNotActivated(t *testing.T) {
	t.Setenv("LISTEN_PID", "")
	t.Setenv("LISTEN_FDS", "")
	ln, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, ok := ln.(*net.TCPListener); !ok {
		t.Fatalf("listener %T, want a TCP listener bound by the daemon", ln)
	}
}

func TestListenIgnoresInheritedSocketsOfAnotherProcess(t *testing.T) {
	// Descriptors described for another pid must not be adopted.
	t.Setenv("LISTEN_PID", "4194304")
	t.Setenv("LISTEN_FDS", "1")
	lns, err := inheritedListeners()
	if err != nil || lns != nil {
		t.Fatalf("inheritedListeners = %v, %v; want none", lns, err)
	}
}

func TestListenAdoptsInheritedSocket(t *testing.T) {
	// Put a real listening socket on descriptor 3 the way the service
	// manager does, unless the test binary happens to use that descriptor.
	var st syscall.Stat_t
	if err := syscall.Fstat(3, &st); err == nil {
		t.Skip("descriptor 3 already in use")
	}
	origin, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	f, err := origin.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Dup2(int(f.Fd()), 3); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(3) })
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", "1")

	ln, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ln.Addr().String() != origin.Addr().String() {
		t.Fatalf("listener on %s, want the inherited %s", ln.Addr(), origin.Addr())
	}
	// The adoption consumed the environment: nothing else may pick the
	// descriptors up a second time.
	if os.Getenv("LISTEN_PID") != "" || os.Getenv("LISTEN_FDS") != "" {
		t.Fatal("LISTEN_* still set after adoption")
	}
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestNotifyReadyOutsideServiceManager(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := notifyReady(); err != nil {
		t.Fatalf("notifyReady without a manager: %v", err)
	}
}

// readNotify waits for the one datagram the service manager would receive.
func readNotify(t *testing.T, sock net.Conn) string {
	t.Helper()
	if err := sock.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := sock.Read(buf)
	if err != nil {
		t.Fatalf("no notification arrived: %v", err)
	}
	return string(buf[:n])
}

func TestNotifyReadyDeliversToADatagramSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify.sock")
	sock, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	if err := notifyReady(); err != nil {
		t.Fatal(err)
	}
	if got := readNotify(t, sock); got != "READY=1\n" {
		t.Fatalf("notification %q, want READY=1", got)
	}
}

func TestNotifyReadyUnderstandsTheAbstractNamespace(t *testing.T) {
	// The service manager names an abstract socket with a leading "@"; on
	// the wire that is a nul byte.
	name := "llmgw-notify-" + strconv.Itoa(os.Getpid())
	sock, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: "\x00" + name, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	t.Setenv("NOTIFY_SOCKET", "@"+name)
	if err := notifyReady(); err != nil {
		t.Fatal(err)
	}
	if got := readNotify(t, sock); got != "READY=1\n" {
		t.Fatalf("notification %q, want READY=1", got)
	}
}

func TestNotifyReadyFallsBackToAStreamSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify.stream")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- ""
			return
		}
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		b, _ := io.ReadAll(c)
		c.Close()
		got <- string(b)
	}()
	t.Setenv("NOTIFY_SOCKET", path)
	if err := notifyReady(); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-got:
		if msg != "READY=1\n" {
			t.Fatalf("notification %q, want READY=1", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stream notification socket received nothing")
	}
}
