package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/victortrac/busygraph/internal/server"
	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
)

func TestFormatNumber(t *testing.T) {
	tests := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{1, "1"},
		{42, "42"},
		{999, "999"},
		{1000, "1,000"},
		{1001, "1,001"},
		{12345, "12,345"},
		{123456, "123,456"},
		{999999, "999,999"},
		{1000000, "1,000,000"},
		{1234567, "1,234,567"},
		{1000000000, "1,000,000,000"},
		{-1, "-1"},
		{-999, "-999"},
		{-1000, "-1,000"},
		{-12345, "-12,345"},
		{-123456, "-123,456"},
		{-1000000, "-1,000,000"},
		{-1234567, "-1,234,567"},
	}

	for _, tc := range tests {
		if got := formatNumber(tc.in); got != tc.want {
			t.Errorf("formatNumber(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Ensure MinInt and MaxInt format cleanly without overflow panics or malformed commas.
	minFormatted := formatNumber(math.MinInt)
	if !strings.HasPrefix(minFormatted, "-") || strings.Contains(minFormatted, "-,") {
		t.Errorf("formatNumber(math.MinInt) = %q, invalid negative formatting", minFormatted)
	}
	maxFormatted := formatNumber(math.MaxInt)
	if len(maxFormatted) == 0 || strings.HasPrefix(maxFormatted, ",") {
		t.Errorf("formatNumber(math.MaxInt) = %q, invalid formatting", maxFormatted)
	}
}

func TestLocalURL(t *testing.T) {
	tests := []struct {
		addr string
		path string
		want string
	}{
		{"127.0.0.1:2112", "/dashboard", "http://127.0.0.1:2112/dashboard"},
		{":2112", "/dashboard", "http://127.0.0.1:2112/dashboard"},
		{"0.0.0.0:2112", "/dashboard", "http://127.0.0.1:2112/dashboard"},
		{"[::]:2112", "/dashboard", "http://127.0.0.1:2112/dashboard"},
		{"127.0.0.1:9090", "/mini", "http://127.0.0.1:9090/mini"},
		{":8080", "/mini", "http://127.0.0.1:8080/mini"},
		{"0.0.0.0:8080", "/mini", "http://127.0.0.1:8080/mini"},
		{"[::]:8080", "/mini", "http://127.0.0.1:8080/mini"},
		{"localhost:2112", "/dashboard", "http://localhost:2112/dashboard"},
		{"[::1]:2112", "/mini", "http://[::1]:2112/mini"},
		{"127.0.0.1:2112", "mini", "http://127.0.0.1:2112/mini"},
		{"", "/dashboard", "http://127.0.0.1:2112/dashboard"},
	}

	for _, tc := range tests {
		if got := localURL(tc.addr, tc.path); got != tc.want {
			t.Errorf("localURL(%q, %q) = %q, want %q", tc.addr, tc.path, got, tc.want)
		}
	}
}

func TestAddrFlagDefault(t *testing.T) {
	f := flag.Lookup("addr")
	if f == nil {
		t.Fatal("expected -addr flag to be registered")
	}
	if f.DefValue != "127.0.0.1:2112" {
		t.Fatalf("expected -addr default %q, got %q", "127.0.0.1:2112", f.DefValue)
	}
}

func TestGetMiniLockPath(t *testing.T) {
	t.Run("prefers XDG_RUNTIME_DIR", func(t *testing.T) {
		rtDir := t.TempDir()
		dataDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", rtDir)
		t.Setenv("XDG_DATA_HOME", dataDir)

		got := getMiniLockPath()
		want := filepath.Join(rtDir, "busygraph", "mini.lock")
		if got != want {
			t.Fatalf("getMiniLockPath() = %q, want %q", got, want)
		}
		info, err := os.Stat(filepath.Dir(got))
		if err != nil {
			t.Fatalf("stat lock dir: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0700 {
			t.Errorf("lock dir permissions = %o, want 0700", perm)
		}
	})

	t.Run("falls back to XDG_DATA_HOME", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", "")
		t.Setenv("XDG_DATA_HOME", dataDir)

		got := getMiniLockPath()
		want := filepath.Join(dataDir, "busygraph", "mini.lock")
		if got != want {
			t.Fatalf("getMiniLockPath() = %q, want %q", got, want)
		}
	})

	t.Run("falls back to ~/.local/share/busygraph", func(t *testing.T) {
		homeDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", "")
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("HOME", homeDir)

		got := getMiniLockPath()
		want := filepath.Join(homeDir, ".local", "share", "busygraph", "mini.lock")
		if got != want {
			t.Fatalf("getMiniLockPath() = %q, want %q", got, want)
		}
	})
}

func TestMiniLockAcquireAndProbe(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "busygraph", "mini.lock")

	// 1. Probing when lockfile does not exist yet should report not running and leave it unlocked.
	running, pid, err := probeMiniLock(lockPath)
	if err != nil {
		t.Fatalf("probeMiniLock (initial): %v", err)
	}
	if running || pid != 0 {
		t.Fatalf("probeMiniLock (initial) = (%v, %d), want (false, 0)", running, pid)
	}

	// 2. Stale lockfile left on disk without an active flock must NOT report running.
	if err := os.WriteFile(lockPath, []byte("99999\n"), 0600); err != nil {
		t.Fatalf("write stale lockfile: %v", err)
	}
	running, pid, err = probeMiniLock(lockPath)
	if err != nil {
		t.Fatalf("probeMiniLock (stale file): %v", err)
	}
	if running || pid != 0 {
		t.Fatalf("probeMiniLock (stale file) = (%v, %d), want (false, 0)", running, pid)
	}

	// 3. Acquire exclusive lock.
	wantPID := 42424
	f, locked, err := tryAcquireMiniLock(lockPath, wantPID)
	if err != nil {
		t.Fatalf("tryAcquireMiniLock: %v", err)
	}
	if !locked || f == nil {
		t.Fatalf("expected tryAcquireMiniLock to acquire lock, got locked=%v", locked)
	}
	defer f.Close()

	// 4. Second acquire while held must fail cleanly without overwriting the holder's PID.
	f2, locked2, err := tryAcquireMiniLock(lockPath, 77777)
	if err != nil {
		t.Fatalf("second tryAcquireMiniLock returned unexpected error: %v", err)
	}
	if locked2 || f2 != nil {
		if f2 != nil {
			f2.Close()
		}
		t.Fatalf("expected second tryAcquireMiniLock to fail while lock is held")
	}

	// 5. Probe while lock is held must return running=true and the original holder's PID.
	running, pid, err = probeMiniLock(lockPath)
	if err != nil {
		t.Fatalf("probeMiniLock (while held): %v", err)
	}
	if !running || pid != wantPID {
		t.Fatalf("probeMiniLock (while held) = (%v, %d), want (true, %d)", running, pid, wantPID)
	}

	// 6. Release by closing f; probe should immediately report unlocked and allow re-acquiring.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if err := f.Close(); err != nil {
		t.Fatalf("close lock file: %v", err)
	}

	running, pid, err = probeMiniLock(lockPath)
	if err != nil {
		t.Fatalf("probeMiniLock (after release): %v", err)
	}
	if running || pid != 0 {
		t.Fatalf("probeMiniLock (after release) = (%v, %d), want (false, 0)", running, pid)
	}

	f3, locked3, err := tryAcquireMiniLock(lockPath, 53535)
	if err != nil || !locked3 {
		t.Fatalf("tryAcquireMiniLock after release = (%v, %v), want (true, nil)", locked3, err)
	}
	_ = syscall.Flock(int(f3.Fd()), syscall.LOCK_UN)
	_ = f3.Close()
}

func TestMiniLockSubprocessAutoReleaseOnKill(t *testing.T) {
	if os.Getenv("BG_TEST_HOLD_MINI_LOCK") != "" {
		lockPath := os.Getenv("BG_TEST_HOLD_MINI_LOCK")
		f, locked, err := tryAcquireMiniLock(lockPath, os.Getpid())
		if err != nil || !locked {
			os.Exit(2)
		}
		defer f.Close()
		_, _ = os.Stdout.WriteString("LOCKED\n")
		// Block until killed by parent test.
		select {}
	}

	lockPath := filepath.Join(t.TempDir(), "busygraph", "mini.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMiniLockSubprocessAutoReleaseOnKill$")
	cmd.Env = append(os.Environ(), "BG_TEST_HOLD_MINI_LOCK="+lockPath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("child failed to report LOCKED: line=%q err=%v", line, err)
	}

	running, pid, err := probeMiniLock(lockPath)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("probeMiniLock while child holds lock: %v", err)
	}
	if !running || pid != cmd.Process.Pid {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("probeMiniLock = (%v, %d), want (true, %d)", running, pid, cmd.Process.Pid)
	}

	// SIGKILL child and reap it — kernel must release flock automatically with zero stale state.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill child: %v", err)
	}
	_ = cmd.Wait()

	running, pid, err = probeMiniLock(lockPath)
	if err != nil {
		t.Fatalf("probeMiniLock after SIGKILL: %v", err)
	}
	if running || pid != 0 {
		t.Fatalf("probeMiniLock after SIGKILL = (%v, %d), want (false, 0)", running, pid)
	}
}

type testPipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newTestPipeListener() *testPipeListener {
	return &testPipeListener{
		ch:     make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *testPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *testPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *testPipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2112}
}

func (l *testPipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c1:
		return c2, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

type fakeLifecycleDetector struct {
	mu      sync.Mutex
	stopped bool
}

func (d *fakeLifecycleDetector) Start(_ time.Duration)                 {}
func (d *fakeLifecycleDetector) Stop()                                 { d.mu.Lock(); d.stopped = true; d.mu.Unlock() }
func (d *fakeLifecycleDetector) GetState() videocall.CallState         { return videocall.CallState{} }
func (d *fakeLifecycleDetector) IsInCall() bool                        { return false }
func (d *fakeLifecycleDetector) SetCallback(_ videocall.StateCallback) {}

func TestShutdownComponentsFlushesAndCloses(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataDir)

	tr := tracker.NewTracker()
	t.Cleanup(func() { _ = tr.Close() })

	vc := &fakeLifecycleDetector{}
	srv := server.NewServer("127.0.0.1:2112", tr, vc)
	ln := newTestPipeListener()

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.Serve(ln)
	}()

	httpTr := &http.Transport{DialContext: ln.DialContext}
	defer httpTr.CloseIdleConnections()
	client := &http.Client{
		Transport: httpTr,
	}
	resp, err := client.Get("http://127.0.0.1:2112/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
	}

	// Buffer keystrokes and mouse events in memory WITHOUT manually calling tr.Flush().
	tr.Increment("a")
	tr.Increment("b")
	tr.TrackMouseDelta(3, 4) // distance = 5
	tr.TrackMouseClick("left")

	hookDone := make(chan struct{})
	var hookStopped bool
	stopHook := func() {
		hookStopped = true
		close(hookDone)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
	}()

	shutdownComponents(srv, vc, stopHook, hookDone, &wg, tr)

	if serveErr := <-serveErrCh; !errors.Is(serveErr, http.ErrServerClosed) {
		t.Fatalf("srv.Serve returned %v, want http.ErrServerClosed", serveErr)
	}
	if !vc.stopped {
		t.Fatal("expected videocall detector Stop() to be called")
	}
	if !hookStopped {
		t.Fatal("expected stopHook to be called")
	}

	// Open the SQLite file directly to verify tr.Close() flushed buffered keystrokes & mouse metrics.
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname: %v", err)
	}
	dbPath := filepath.Join(dataDir, "busygraph", hostname+".db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(%s): %v", dbPath, err)
	}
	defer db.Close()

	var totalKeys int
	if err := db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM keystrokes`).Scan(&totalKeys); err != nil {
		t.Fatalf("query persisted keystrokes: %v", err)
	}
	if totalKeys != 2 {
		t.Fatalf("persisted keystrokes after shutdown = %d, want 2", totalKeys)
	}

	var dist float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(value), 0) FROM mouse_metrics WHERE metric_name = 'distance'`).Scan(&dist); err != nil {
		t.Fatalf("query persisted mouse distance: %v", err)
	}
	if dist != 5 {
		t.Fatalf("persisted mouse distance after shutdown = %v, want 5", dist)
	}

	var leftClicks float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(value), 0) FROM mouse_metrics WHERE metric_name = 'clicks_left'`).Scan(&leftClicks); err != nil {
		t.Fatalf("query persisted left clicks: %v", err)
	}
	if leftClicks != 1 {
		t.Fatalf("persisted left clicks after shutdown = %v, want 1", leftClicks)
	}
}
