package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getlantern/systray"
	"github.com/victortrac/busygraph/internal/hook"
	"github.com/victortrac/busygraph/internal/server"
	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
	webview "github.com/webview/webview_go"
)

var (
	isMini     = flag.Bool("mini", false, "Start in mini dashboard mode")
	listenAddr = flag.String("addr", "127.0.0.1:2112", "HTTP listen address")

	appMu       sync.Mutex
	appSrv      *http.Server
	appTrack    *tracker.Tracker
	appVC       videocall.Detector
	appHookDone chan struct{}
	appWG       sync.WaitGroup
	quitOnce    sync.Once
	quitCh      = make(chan struct{})
)

func main() {
	flag.Parse()
	if *isMini {
		openQuickStats()
		return
	}
	systray.Run(onReady, onExit)
}

func onReady() {
	log.Println("BusyGraph started")
	systray.SetTitle("BusyGraph")
	systray.SetTooltip("BusyGraph Keystroke Tracker")

	// Menu items:
	// Quick stats display (non-clickable, rolling last 24h window)
	mKeysLast24h := systray.AddMenuItem("Keys: -", "Total keystrokes (last 24h)")
	mKPM := systray.AddMenuItem("KPM: -", "Keystrokes per minute (last 24h)")
	mMouse := systray.AddMenuItem("Mouse: -", "Mouse distance (last 24h)")
	mKeysLast24h.Disable()
	mKPM.Disable()
	mMouse.Disable()

	systray.AddSeparator()

	mQuickStats := systray.AddMenuItem("Quick Stats Window", "Open the quick stats popup")
	mDashboard := systray.AddMenuItem("Open Dashboard", "View your keystroke stats in browser")

	systray.AddSeparator()

	mQuit := systray.AddMenuItem("Quit", "Quit the application")

	// Initialize tracker
	t := tracker.NewTracker()

	// Initialize video call detector with callback to track state
	vc := videocall.NewDetector()
	vc.SetCallback(func(inCall, cameraActive, micActive bool, app string) {
		t.TrackVideoCall(inCall, cameraActive, micActive, app)
	})
	vc.Start(5 * time.Second)

	addr := *listenAddr
	srv := server.NewServer(addr, t, vc)
	hookDone := make(chan struct{})

	appMu.Lock()
	appSrv = srv
	appTrack = t
	appVC = vc
	appHookDone = hookDone
	appMu.Unlock()

	// Start hook in a goroutine
	go func() {
		defer close(hookDone)
		hook.Start(t)
	}()

	// Start metrics and dashboard server in a goroutine
	go func() {
		log.Printf("Starting metrics server on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Error starting server: %v", err)
		}
	}()

	// Update stats in menu periodically
	appWG.Add(1)
	go func() {
		defer appWG.Done()
		updateMenuStats(t, mKeysLast24h, mKPM, mMouse)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				updateMenuStats(t, mKeysLast24h, mKPM, mMouse)
			case <-quitCh:
				return
			}
		}
	}()

	// Handle menu item clicks via channels
	go func() {
		for {
			select {
			case <-mQuickStats.ClickedCh:
				openQuickStatsWindow()
			case <-mDashboard.ClickedCh:
				openBrowser(localURL(addr, "/dashboard"))
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			case <-quitCh:
				return
			}
		}
	}()
}

func updateMenuStats(t *tracker.Tracker, mKeys, mKPM, mMouse *systray.MenuItem) {
	stats := t.GetMenuStats()

	// Format keystrokes with comma separator
	mKeys.SetTitle(fmt.Sprintf("Keys: %s", formatNumber(stats.Total)))

	// Show KPM (avg over last 24h)
	mKPM.SetTitle(fmt.Sprintf("KPM: %.1f avg, %d max", stats.KPM.Avg, stats.KPM.Max))

	// Mouse distance (convert pixels to meters, assuming 96 DPI)
	meters := stats.Mouse.Distance / (96 / 0.0254)
	mMouse.SetTitle(fmt.Sprintf("Mouse: %.1fm, %d clicks", meters, stats.Mouse.ClicksLeft+stats.Mouse.ClicksRight))
}

func formatNumber(n int) string {
	s := strconv.Itoa(n)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + (len(s)-1)/3 + 1)
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		s = s[rem:]
		if len(s) > 0 {
			b.WriteByte(',')
		}
	}
	for len(s) > 3 {
		b.WriteString(s[:3])
		b.WriteByte(',')
		s = s[3:]
	}
	b.WriteString(s)
	return b.String()
}

func localURL(addr, path string) string {
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "http://127.0.0.1:2112" + path
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr + path
	}

	if host == "" {
		host = "127.0.0.1"
	} else if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}

	return "http://" + net.JoinHostPort(host, port) + path
}

func openBrowser(url string) {
	var commands [][]string
	switch runtime.GOOS {
	case "darwin":
		commands = [][]string{
			{"open", url},
		}
	case "linux":
		commands = [][]string{
			{"xdg-open", url},
			{"gio", "open", url},
			{"sensible-browser", url},
			{"x-www-browser", url},
		}
	}

	if len(commands) == 0 {
		log.Printf("Error opening browser: unsupported OS %q", runtime.GOOS)
		return
	}

	var lastErr error
	for _, args := range commands {
		if _, err := exec.LookPath(args[0]); err != nil {
			lastErr = err
			continue
		}

		cmd := exec.Command(args[0], args[1:]...)
		if err := cmd.Start(); err != nil {
			lastErr = err
			continue
		}
		go func() {
			_ = cmd.Wait()
		}()

		log.Printf("Opened dashboard using %q", args[0])
		return
	}

	log.Printf("Error opening browser for %s: %v", url, lastErr)
}

func getMiniLockPath() string {
	var baseDir string
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		baseDir = filepath.Join(runtimeDir, "busygraph")
	} else if dataDir := os.Getenv("XDG_DATA_HOME"); dataDir != "" {
		baseDir = filepath.Join(dataDir, "busygraph")
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		baseDir = filepath.Join(home, ".local", "share", "busygraph")
	} else {
		baseDir = filepath.Join(os.TempDir(), fmt.Sprintf("busygraph-%d", os.Getuid()))
	}

	if err := os.MkdirAll(baseDir, 0700); err != nil {
		log.Printf("Error creating lock directory %s: %v", baseDir, err)
	}
	return filepath.Join(baseDir, "mini.lock")
}

func isLockWouldBlock(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func tryAcquireMiniLock(lockPath string, pid int) (*os.File, bool, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if isLockWouldBlock(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	if err := f.Truncate(0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, false, err
	}
	if _, err := fmt.Fprintf(f, "%d\n", pid); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, false, err
	}
	_ = f.Sync()
	return f, true, nil
}

func probeMiniLock(lockPath string) (bool, int, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		return false, 0, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, 0, err
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false, 0, nil
	} else if !isLockWouldBlock(err) {
		return false, 0, err
	}

	pid := readLockPID(f)
	if pid == 0 {
		time.Sleep(10 * time.Millisecond)
		pid = readLockPID(f)
	}
	return true, pid, nil
}

func readLockPID(f *os.File) int {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func openQuickStatsWindow() {
	lockFile := getMiniLockPath()
	running, pid, err := probeMiniLock(lockFile)
	if err != nil {
		log.Printf("Error probing quick stats lock %s: %v", lockFile, err)
	}
	if running {
		focusMiniWindow(pid)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		log.Printf("Error getting executable: %v", err)
		return
	}
	cmd := exec.Command(exe, "--mini", "-addr", *listenAddr)
	if err := cmd.Start(); err != nil {
		log.Printf("Error starting quick stats window: %v", err)
		return
	}
	go func() {
		_ = cmd.Wait()
	}()
}

func focusMiniWindow(pid int) {
	if pid <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		script := fmt.Sprintf(`tell application "System Events" to set frontmost of (first process whose unix id is %d) to true`, pid)
		_ = exec.CommandContext(ctx, "osascript", "-e", script).Run()
	case "linux":
		pidStr := strconv.Itoa(pid)
		if _, err := exec.LookPath("xdotool"); err == nil {
			if exec.CommandContext(ctx, "xdotool", "search", "--pid", pidStr, "windowactivate").Run() == nil {
				return
			}
		}
		if _, err := exec.LookPath("wmctrl"); err == nil {
			if out, err := exec.CommandContext(ctx, "wmctrl", "-lp").Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 3 && fields[2] == pidStr {
						if exec.CommandContext(ctx, "wmctrl", "-i", "-a", fields[0]).Run() == nil {
							return
						}
					}
				}
			}
			_ = exec.CommandContext(ctx, "wmctrl", "-a", "BusyGraph Quick Stats").Run()
		}
	}
}

func openQuickStats() {
	lockFile := getMiniLockPath()
	f, locked, err := tryAcquireMiniLock(lockFile, os.Getpid())
	if err != nil {
		log.Printf("Error acquiring quick stats lock %s: %v", lockFile, err)
		return
	}
	if !locked {
		return
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}()

	debug := false
	w := webview.New(debug)
	defer w.Destroy()

	w.SetTitle("BusyGraph Quick Stats")
	w.SetSize(460, 560, webview.HintNone)
	w.Navigate(localURL(*listenAddr, "/mini"))
	w.Run()
}

func onExit() {
	log.Println("BusyGraph exiting...")
	quitOnce.Do(func() {
		close(quitCh)
	})

	appMu.Lock()
	srv := appSrv
	vc := appVC
	t := appTrack
	hookDone := appHookDone
	appSrv = nil
	appVC = nil
	appTrack = nil
	appHookDone = nil
	appMu.Unlock()

	shutdownComponents(srv, vc, hook.Stop, hookDone, &appWG, t)
}

func shutdownComponents(
	srv *http.Server,
	vc videocall.Detector,
	stopHook func(),
	hookDone <-chan struct{},
	wg *sync.WaitGroup,
	t *tracker.Tracker,
) {
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("Error shutting down server: %v", err)
		}
		cancel()
	}

	if vc != nil {
		vc.Stop()
	}

	if stopHook != nil {
		stopHook()
	}
	if hookDone != nil {
		select {
		case <-hookDone:
		case <-time.After(2 * time.Second):
		}
	}

	if wg != nil {
		wg.Wait()
	}

	if t != nil {
		if err := t.Close(); err != nil {
			log.Printf("Error closing tracker: %v", err)
		}
	}
}
