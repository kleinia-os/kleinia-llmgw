// llmgwd is the Kleinia model gateway daemon: a local HTTP aggregation
// gateway (OpenAI Chat Completions, OpenAI Responses and Anthropic Messages
// in, several upstream protocols out) with an optional D-Bus management
// plane for the desktop application and the llmgwctl CLI.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kleinia.io/llmgw/internal/dbusapi"
	"kleinia.io/llmgw/internal/pricer"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/server"
	"kleinia.io/llmgw/internal/store"
)

// shutdownGrace bounds how long in-flight requests may finish after a stop
// or restart signal before the listener and its connections are closed.
const shutdownGrace = 10 * time.Second

// loadOrCreateToken returns the sys.llm shared secret, creating the file
// (0600) when it is missing or blank. Surrounding whitespace is not part of
// the secret, so a file written with `echo` works. The token is never
// printed.
func loadOrCreateToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// seedPrices copies the packaged default price table to the editable state
// file on first start. An existing state file is never touched; a seed that
// cannot be read is an error rather than a silently empty table.
func seedPrices(path, seed string) error {
	if seed == "" {
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err := os.ReadFile(seed)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// inheritedListeners returns the listening sockets the service manager
// passed in (sd_listen_fds: descriptors starting at 3, valid for this
// process). It returns nil when the daemon was not socket-activated, in
// which case the caller listens on --addr itself.
func inheritedListeners() ([]net.Listener, error) {
	pid, err := strconv.Atoi(os.Getenv("LISTEN_PID"))
	if err != nil || (pid != os.Getpid() && os.Getenv("LISTEN_FORK") == "") {
		return nil, nil
	}
	n, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if err != nil || n < 1 {
		return nil, nil
	}
	// The descriptors belong to this process only; child processes must not
	// inherit the variables that describe them.
	os.Unsetenv("LISTEN_PID")
	os.Unsetenv("LISTEN_FDS")
	os.Unsetenv("LISTEN_FDNAMES")
	var lns []net.Listener
	for fd := 3; fd < 3+n; fd++ {
		f := os.NewFile(uintptr(fd), fmt.Sprintf("listen-%d", fd))
		ln, err := net.FileListener(f)
		if err != nil {
			return nil, fmt.Errorf("inherited socket %d: %w", fd, err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("inherited socket %d: %w", fd, err)
		}
		lns = append(lns, ln)
	}
	return lns, nil
}

// listen returns the listener to serve on: the inherited one when the
// service manager provided it, otherwise a fresh one bound to addr.
func listen(addr string) (net.Listener, error) {
	lns, err := inheritedListeners()
	if err != nil {
		return nil, err
	}
	if len(lns) > 0 {
		return lns[0], nil
	}
	return net.Listen("tcp", addr)
}

// notifyReady tells the service manager the daemon is up (Type=notify).
// Outside a service manager NOTIFY_SOCKET is unset and this is a no-op.
func notifyReady() error {
	socket := os.Getenv("NOTIFY_SOCKET")
	if socket == "" {
		return nil
	}
	// The service manager names an abstract-namespace socket with a leading
	// "@", which is a nul byte on the wire; anything else is a file path.
	name := socket
	if strings.HasPrefix(socket, "@") {
		name = "\x00" + socket[1:]
	}
	addr := &net.UnixAddr{Name: name, Net: "unixgram"}
	var conn net.Conn
	conn, err := net.DialUnix(addr.Net, nil, addr)
	if err != nil {
		// Sockets of the stream type reject datagram dials.
		conn, err = net.Dial("unix", name)
		if err != nil {
			return fmt.Errorf("notify %s: %w", socket, err)
		}
	}
	defer conn.Close()
	_, err = conn.Write([]byte("READY=1\n"))
	return err
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8484", "listen address when the daemon is not started with an inherited socket")
	dbPath := flag.String("db", "var/state.db", "SQLite state database path")
	prices := flag.String("prices", "var/prices.json", "editable model price table (USD per 1M tokens)")
	pricesSeed := flag.String("prices-seed", "",
		"price table copied to --prices on first start when that file does not exist")
	tokenFile := flag.String("internal-token-file", "",
		"shared secret file for the sys.llm skill carrier (created 0600 if missing; empty disables internal auth)")
	aidDaily := flag.Int64("aid-daily-tokens", 0,
		"daily in+out token limit for AID-only agent identities without a bound key (0=unlimited)")
	dbusMode := flag.String("dbus", "",
		"serve the D-Bus management plane on the system bus: \"system\" (empty = none)")
	dbusP2P := flag.String("dbus-p2p", "",
		"unix socket path serving bus-less peer-to-peer D-Bus clients (e.g. /run/llmgw/manager.sock)")
	dbusPolkit := flag.String("polkit", "",
		"polkit gating of D-Bus change methods: \"on\"/\"off\" (default: on for --dbus=system, off otherwise)")
	flag.Parse()

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer st.Close()

	internalToken, err := loadOrCreateToken(*tokenFile)
	if err != nil {
		log.Fatalf("internal token: %v", err)
	}

	rt := router.New(nil)
	var aidDefault *int64
	if *aidDaily > 0 {
		aidDefault = aidDaily
	}

	// One Pricer instance shared by HTTP accounting and the D-Bus plane:
	// Models1.SetPrice is live for in-flight traffic and persists to the
	// --prices file.
	if err := seedPrices(*prices, *pricesSeed); err != nil {
		log.Fatalf("seed prices: %v", err)
	}
	price, err := pricer.LoadPrices(*prices)
	if err != nil {
		log.Fatalf("load prices: %v", err)
	}

	// The listener exists before anything is published: its real address —
	// the service manager's when sockets are inherited — is what the
	// management plane reports.
	ln, err := listen(*addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}

	// D-Bus management plane (optional): built before the HTTP server so
	// its signal emitter can be wired into server.Config.OnQuotaWarn; the
	// hot-reload callback is handed over once the server exists.
	var gw *dbusapi.Gateway
	if *dbusMode != "" || *dbusP2P != "" {
		polkit := *dbusMode == "system"
		if *dbusPolkit == "off" {
			polkit = false
		} else if *dbusPolkit == "on" {
			polkit = true
		}
		gw, err = dbusapi.New(dbusapi.Options{
			Mode: *dbusMode, P2PPath: *dbusP2P, Polkit: polkit,
			Store: st, Router: rt, HTTPAddr: ln.Addr().String(), Pricer: price,
		})
		if err != nil {
			log.Fatalf("dbus: %v", err)
		}
	}
	cfg := server.Config{
		Addr: *addr, InternalToken: internalToken, AIDDailyDefault: aidDefault,
	}
	if gw != nil {
		cfg.OnQuotaWarn = gw.EmitQuotaWarning
	}
	srv := server.New(cfg, st, rt, price)
	srv.SetCodecs(server.WireDefault())
	srv.RefreshSources()

	// Errors on the helper goroutines end the process through fatalErr so
	// the deferred store close runs.
	fatalErr := make(chan error, 2)
	dbusCtx, dbusCancel := context.WithCancel(context.Background())
	defer dbusCancel()
	var planeReady <-chan struct{}
	if gw != nil {
		gw.SetRefreshSources(srv.RefreshSources)
		planeReady = gw.Ready()
		go func() {
			if err := gw.Run(dbusCtx); err != nil {
				fatalErr <- fmt.Errorf("dbus management plane: %w", err)
				return
			}
			// A plane that stops on its own leaves the desktop application
			// and llmgwctl without a daemon to talk to.
			fatalErr <- errors.New("dbus management plane: stopped")
		}()
	}

	// Sources edited by llmgwctl are picked up on the next request; SIGHUP
	// forces a reload for operators.
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGHUP)
	go func() {
		for range sig {
			srv.RefreshSources()
		}
	}()

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatalErr <- fmt.Errorf("serve: %w", err)
		}
	}()
	// READY means the listener serves and the management plane is up: the
	// desktop application and llmgwctl find the daemon from the first moment
	// the unit is active.
	if planeReady != nil {
		select {
		case <-planeReady:
		case err := <-fatalErr:
			dbusCancel()
			log.Fatal(err)
		}
	}
	if err := notifyReady(); err != nil {
		log.Fatalf("notify: %v", err)
	}
	log.Printf("llmgwd listening on %s", ln.Addr())

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-quit:
		log.Println("llmgwd stopping")
	case err := <-fatalErr:
		// Tearing the plane down first also releases the fatal error's slot.
		dbusCancel()
		log.Fatal(err)
	}
	// Tear the D-Bus plane down while HTTP drains, then give in-flight
	// requests a bounded grace period before the listener closes.
	dbusCancel()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	log.Println("llmgwd stopped")
}
