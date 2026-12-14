package dbusapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"kleinia.io/llmgw/internal/store"
)

// TestReadyFollowsTheTransport pins what the daemon bases its READY on: the
// channel closes once the p2p socket takes connections, and stays closed to
// a transport that cannot start — that failure is reported by Run instead.
func TestReadyFollowsTheTransport(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "up.db"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(os.TempDir(), fmt.Sprintf("llmgw-ready-%d.sock", time.Now().UnixNano()))
	g, err := New(Options{Mode: "p2p", P2PPath: sock, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- g.Run(ctx) }()
	select {
	case <-g.Ready():
	case err := <-runDone:
		t.Fatalf("gateway exited before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Ready did not close")
	}
	cli, err := dbus.Connect("unix:path=" + sock)
	if err != nil {
		t.Fatalf("the socket must accept connections once Ready: %v", err)
	}
	cli.Close()
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}
	st.Close()

	// A socket path below a regular file cannot be bound: the plane is not
	// ready, and Run reports the failure.
	blocked := filepath.Join(dir, "file")
	if err := os.WriteFile(blocked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(filepath.Join(dir, "down.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	g2, err := New(Options{Mode: "p2p", P2PPath: filepath.Join(blocked, "sub", "s.sock"), Store: st2})
	if err != nil {
		t.Fatal(err)
	}
	go func() { runDone <- g2.Run(context.Background()) }()
	if err := <-runDone; err == nil {
		t.Fatal("Run must report the transport that could not start")
	}
	select {
	case <-g2.Ready():
		t.Fatal("a plane that failed to start must never report ready")
	default:
	}
}
