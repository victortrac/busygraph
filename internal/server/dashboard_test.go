package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	_ "modernc.org/sqlite"

	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
)

type stubDataSource struct {
	heatmap            []tracker.HeatmapPoint
	videoCallHeatmap   []tracker.HeatmapPoint
	calendar           []tracker.TimePoint
	blockCh            <-chan struct{}
	lastStatsRange     string
	lastStatsMachine   string
	lastIncludeCal     bool
	lastVCRange        string
	lastVCMachine      string
	lastHeatmapMachine string
	lastVCHeatMachine  string
	statsCalls         int
}

func (s *stubDataSource) waitOrCancel(ctx context.Context) bool {
	if s.blockCh == nil {
		return ctx.Err() == nil
	}
	select {
	case <-s.blockCh:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (s *stubDataSource) GetHeatmapContext(ctx context.Context, machine string) []tracker.HeatmapPoint {
	if !s.waitOrCancel(ctx) {
		return []tracker.HeatmapPoint{}
	}
	s.lastHeatmapMachine = machine
	return s.heatmap
}

func (s *stubDataSource) GetStatsContext(ctx context.Context, timeRange, machine string, includeCalendar bool) tracker.Stats {
	s.statsCalls++
	if !s.waitOrCancel(ctx) {
		return tracker.Stats{}
	}
	s.lastStatsRange = timeRange
	s.lastStatsMachine = machine
	s.lastIncludeCal = includeCalendar
	selected := "all"
	if machine != "" {
		selected = machine
	}
	cal := []tracker.TimePoint{}
	if includeCalendar && s.calendar != nil {
		cal = s.calendar
	}
	return tracker.Stats{
		Total:           42,
		LocalMachine:    "workstation",
		Machines:        []string{"laptop", "workstation"},
		SelectedMachine: selected,
		TopKeys:         []tracker.KeyCount{},
		TopCharKeys:     []tracker.KeyCount{},
		TopSpecialKeys:  []tracker.KeyCount{},
		History:         []tracker.TimePoint{},
		Calendar:        cal,
		Mouse: tracker.MouseStats{
			History:       []tracker.TimePoint{},
			ClicksHistory: []tracker.TimePoint{},
		},
		BusiestHour: -1,
		BusiestDay:  -1,
	}
}

func (s *stubDataSource) GetVideoCallStatsContext(ctx context.Context, timeRange, machine string) tracker.VideoCallStats {
	if !s.waitOrCancel(ctx) {
		return tracker.VideoCallStats{}
	}
	s.lastVCRange = timeRange
	s.lastVCMachine = machine
	return tracker.VideoCallStats{
		TotalMinutes:  15,
		AppBreakdown:  []tracker.AppCallStats{},
		DailyMinutes:  []tracker.TimePoint{},
		BucketMinutes: []tracker.TimePoint{},
		BucketSeconds: 3600,
		Heatmap:       []tracker.HeatmapPoint{},
	}
}

func (s *stubDataSource) GetVideoCallHeatmapContext(ctx context.Context, machine string) []tracker.HeatmapPoint {
	if !s.waitOrCancel(ctx) {
		return []tracker.HeatmapPoint{}
	}
	s.lastVCHeatMachine = machine
	return s.videoCallHeatmap
}

type stubDetector struct {
	state videocall.CallState
}

func (d *stubDetector) Start(_ time.Duration)                 {}
func (d *stubDetector) Stop()                                 {}
func (d *stubDetector) GetState() videocall.CallState         { return d.state }
func (d *stubDetector) IsInCall() bool                        { return d.state.InCall }
func (d *stubDetector) SetCallback(_ videocall.StateCallback) {}

func TestDashboardServesNormalizedShell(t *testing.T) {
	body := fetchDashboardPage(t, "/dashboard")

	for _, marker := range []string{
		`class="app-shell"`,
		`class="dashboard-header"`,
		`class="range-control"`,
		`data-theme="system"`,
		`<main>`,
		`:focus-visible`,
		`<script src="/assets/charts.js"></script>`,
	} {
		if !strings.Contains(body, marker) {
			t.Fatalf("dashboard page missing marker %q", marker)
		}
	}

	if strings.Contains(body, "https://cdn.jsdelivr.net") {
		t.Fatal("dashboard page must not reference external https://cdn.jsdelivr.net CDN")
	}

	canvasCount := strings.Count(body, "<canvas ")
	if canvasCount == 0 {
		t.Fatal("dashboard page expected <canvas> elements")
	}
	for _, snippet := range strings.Split(body, "<canvas ")[1:] {
		tagEnd := strings.Index(snippet, ">")
		if tagEnd == -1 {
			t.Fatal("unclosed <canvas> tag")
		}
		attrs := snippet[:tagEnd]
		if !strings.Contains(attrs, `role="img"`) || !strings.Contains(attrs, `aria-label="`) {
			t.Fatalf("canvas tag missing role=\"img\" or aria-label: <canvas %s>", attrs)
		}
	}
}

func TestDashboardCentersAnnualCalendar(t *testing.T) {
	body := fetchDashboardPage(t, "/dashboard")

	start := strings.Index(body, `.calendar-shell {`)
	if start == -1 {
		t.Fatal("dashboard page missing .calendar-shell rule")
	}

	block := body[start:]
	end := strings.Index(block, "}")
	if end == -1 {
		t.Fatal("dashboard page has unterminated .calendar-shell rule")
	}

	calendarRule := block[:end]
	if !strings.Contains(calendarRule, `justify-content: center;`) {
		t.Fatalf("calendar shell rule does not center its content:\n%s", calendarRule)
	}
}

func TestMiniServesNormalizedShell(t *testing.T) {
	body := fetchDashboardPage(t, "/mini")

	for _, marker := range []string{
		`class="mini-shell"`,
		`class="mini-panel"`,
		`data-theme="system"`,
		`class="mini-meta"`,
		`<main `,
		`<script src="/assets/charts.js"></script>`,
		`role="img"`,
		`aria-label="`,
	} {
		if !strings.Contains(body, marker) {
			t.Fatalf("mini page missing marker %q", marker)
		}
	}

	if strings.Contains(body, "https://cdn.jsdelivr.net") {
		t.Fatal("mini page must not reference external https://cdn.jsdelivr.net CDN")
	}
}

func TestEmbeddedChartsJSServed(t *testing.T) {
	mux := http.NewServeMux()
	RegisterDashboard(mux, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/assets/charts.js", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/charts.js status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/javascript; charset=utf-8" {
		t.Fatalf("GET /assets/charts.js Content-Type = %q, want %q", got, "application/javascript; charset=utf-8")
	}
	if !strings.Contains(rec.Body.String(), "class Chart") {
		t.Fatal("charts.js missing Chart class definition")
	}
}

func TestRootRedirectsAndUnknownPathReturns404(t *testing.T) {
	mux := http.NewServeMux()
	RegisterDashboard(mux, nil, nil)

	reqRoot := httptest.NewRequest(http.MethodGet, "/", nil)
	recRoot := httptest.NewRecorder()
	mux.ServeHTTP(recRoot, reqRoot)

	if recRoot.Code != http.StatusFound {
		t.Fatalf("GET / status = %d, want %d", recRoot.Code, http.StatusFound)
	}
	if loc := recRoot.Header().Get("Location"); loc != "/dashboard" {
		t.Fatalf("GET / Location = %q, want %q", loc, "/dashboard")
	}

	for _, unknown := range []string{"/nonexistent", "/dashboard/extra", "/assets/unknown.js"} {
		req := httptest.NewRequest(http.MethodGet, unknown, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want %d", unknown, rec.Code, http.StatusNotFound)
		}
	}
}

func TestMissingAssetReturns500(t *testing.T) {
	mux := http.NewServeMux()
	registerDashboardRoutes(mux, fstest.MapFS{}, nil, nil)

	for _, path := range []string{"/dashboard", "/mini", "/assets/charts.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET %s with missing asset status = %d, want %d", path, rec.Code, http.StatusInternalServerError)
		}
	}
}

func TestNewServerTimeoutsAndHostValidation(t *testing.T) {
	srv := NewServer("127.0.0.1:2112", nil, nil)

	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 5s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 10*time.Second {
		t.Fatalf("ReadTimeout = %v, want 10s", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 15*time.Second {
		t.Fatalf("WriteTimeout = %v, want 15s", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 60*time.Second {
		t.Fatalf("IdleTimeout = %v, want 60s", srv.IdleTimeout)
	}

	cases := []struct {
		bindAddr string
		host     string
		path     string
		wantCode int
	}{
		{"127.0.0.1:2112", "evil.com:2112", "/dashboard", http.StatusForbidden},
		{"127.0.0.1:2112", "evil.com", "/api/stats", http.StatusForbidden},
		{"127.0.0.1:2112", "localhost.evil.com:2112", "/metrics", http.StatusForbidden},
		{"127.0.0.1:2112", "", "/dashboard", http.StatusForbidden},
		{"127.0.0.1:2112", "localhost:2112", "/dashboard", http.StatusOK},
		{"127.0.0.1:2112", "127.0.0.1:2112", "/dashboard", http.StatusOK},
		{"127.0.0.1:2112", "[::1]:2112", "/dashboard", http.StatusOK},
		{"127.0.0.1:2112", "localhost", "/metrics", http.StatusOK},
		{"localhost:2112", "evil.com:2112", "/dashboard", http.StatusForbidden},
		{"localhost:2112", "localhost:2112", "/dashboard", http.StatusOK},
		{"[::1]:2112", "evil.com:2112", "/dashboard", http.StatusForbidden},
		{"[::1]:2112", "[::1]:2112", "/dashboard", http.StatusOK},
		{":2112", "lan-host.local:2112", "/dashboard", http.StatusOK},
		{"0.0.0.0:2112", "lan-host.local:2112", "/dashboard", http.StatusOK},
	}

	for _, tc := range cases {
		s := NewServer(tc.bindAddr, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "http://placeholder"+tc.path, nil)
		req.Host = tc.host
		rec := httptest.NewRecorder()
		s.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("bind=%q Host=%q path=%q: got status %d, want %d", tc.bindAddr, tc.host, tc.path, rec.Code, tc.wantCode)
		}
	}
}

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2112}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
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

func TestNewServerServeAndGracefulShutdown(t *testing.T) {
	ln := newPipeListener()
	srv := NewServer("127.0.0.1:2112", nil, nil)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	tr := &http.Transport{DialContext: ln.DialContext}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Valid loopback Host succeeds and redirects / -> /dashboard
	resp, err := client.Get("http://127.0.0.1:2112/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET / status = %d, want %d", resp.StatusCode, http.StatusFound)
	}

	// DNS-rebinding Host over real HTTP wire returns 403 Forbidden
	rebindReq, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:2112/api/stats", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	rebindReq.Host = "evil.com:2112"
	rebindResp, err := client.Do(rebindReq)
	if err != nil {
		t.Fatalf("GET with foreign Host: %v", err)
	}
	_, _ = io.Copy(io.Discard, rebindResp.Body)
	_ = rebindResp.Body.Close()
	if rebindResp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign Host status = %d, want %d", rebindResp.StatusCode, http.StatusForbidden)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("srv.Shutdown: %v", err)
	}

	if serveErr := <-errCh; !errors.Is(serveErr, http.ErrServerClosed) {
		t.Fatalf("srv.Serve returned %v, want http.ErrServerClosed", serveErr)
	}
}

func TestNilHeatmapsEncodeEmptyJSONArray(t *testing.T) {
	stub := &stubDataSource{
		heatmap:          nil,
		videoCallHeatmap: nil,
	}
	mux := http.NewServeMux()
	registerDashboardRoutes(mux, assets, stub, nil)

	for _, endpoint := range []string{"/api/heatmap", "/api/videocall/heatmap"} {
		req := httptest.NewRequest(http.MethodGet, endpoint, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", endpoint, rec.Code)
		}
		got := strings.TrimSpace(rec.Body.String())
		if got != "[]" {
			t.Fatalf("GET %s body = %q, want %q", endpoint, got, "[]")
		}
	}

	// Also verify nil *tracker.Tracker returns [] rather than null.
	nilMux := http.NewServeMux()
	RegisterDashboard(nilMux, nil, nil)
	for _, endpoint := range []string{"/api/heatmap", "/api/videocall/heatmap"} {
		req := httptest.NewRequest(http.MethodGet, endpoint, nil)
		rec := httptest.NewRecorder()
		nilMux.ServeHTTP(rec, req)
		if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
			t.Fatalf("GET %s (nil tracker) body = %q, want %q", endpoint, got, "[]")
		}
	}
}

func TestRangeNormalizationAndVideoCallStateEmbedding(t *testing.T) {
	stub := &stubDataSource{}
	vc := &stubDetector{
		state: videocall.CallState{
			InCall:           true,
			CameraActive:     true,
			MicrophoneActive: true,
			CameraUsers:      []string{"Zoom"},
			MicrophoneUsers:  []string{"Zoom"},
		},
	}

	mux := http.NewServeMux()
	registerDashboardRoutes(mux, assets, stub, vc)

	statsCases := []struct {
		query string
		want  string
	}{
		{"", "1h"},
		{"?range=invalid", "1h"},
		{"?range=1h", "1h"},
		{"?range=24h", "24h"},
		{"?range=7d", "7d"},
		{"?range=30d", "30d"},
		{"?range=1y", "1y"},
	}
	for _, tc := range statsCases {
		req := httptest.NewRequest(http.MethodGet, "/api/stats"+tc.query, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/stats%s status = %d, want 200", tc.query, rec.Code)
		}
		if stub.lastStatsRange != tc.want {
			t.Fatalf("GET /api/stats%s normalized range = %q, want %q", tc.query, stub.lastStatsRange, tc.want)
		}

		var payload tracker.Stats
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/stats response: %v", err)
		}
		if !payload.VideoCall.InCall || len(payload.VideoCall.CameraUsers) != 1 || payload.VideoCall.CameraUsers[0] != "Zoom" {
			t.Fatalf("expected embedded VideoCall state in /api/stats, got %+v", payload.VideoCall)
		}
	}

	vcCases := []struct {
		query string
		want  string
	}{
		{"", "24h"},
		{"?range=bogus", "24h"},
		{"?range=1h", "1h"},
		{"?range=24h", "24h"},
		{"?range=7d", "7d"},
		{"?range=30d", "30d"},
		{"?range=1y", "1y"},
	}
	for _, tc := range vcCases {
		req := httptest.NewRequest(http.MethodGet, "/api/videocall/stats"+tc.query, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/videocall/stats%s status = %d, want 200", tc.query, rec.Code)
		}
		if stub.lastVCRange != tc.want {
			t.Fatalf("GET /api/videocall/stats%s normalized range = %q, want %q", tc.query, stub.lastVCRange, tc.want)
		}
	}
}

func fetchDashboardPage(t *testing.T, path string) string {
	t.Helper()

	mux := http.NewServeMux()
	RegisterDashboard(mux, nil, nil)

	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("GET %s Content-Type = %q, want %q", path, got, "text/html; charset=utf-8")
	}

	return rec.Body.String()
}

func TestMachineParamPropagationAndNilTrackerDefaults(t *testing.T) {
	stub := &stubDataSource{}
	mux := http.NewServeMux()
	registerDashboardRoutes(mux, assets, stub, nil)

	for _, tc := range []struct {
		path      string
		checkFunc func() string
		want      string
	}{
		{"/api/stats?range=24h&machine=laptop", func() string { return stub.lastStatsMachine }, "laptop"},
		{"/api/stats?range=24h", func() string { return stub.lastStatsMachine }, ""},
		{"/api/heatmap?machine=workstation", func() string { return stub.lastHeatmapMachine }, "workstation"},
		{"/api/videocall/stats?range=7d&machine=laptop", func() string { return stub.lastVCMachine }, "laptop"},
		{"/api/videocall/heatmap?machine=laptop", func() string { return stub.lastVCHeatMachine }, "laptop"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, rec.Code)
		}
		if got := tc.checkFunc(); got != tc.want {
			t.Fatalf("GET %s machine = %q, want %q", tc.path, got, tc.want)
		}
	}

	// Verify nil *tracker.Tracker encodes non-null empty arrays and bucket metadata.
	nilMux := http.NewServeMux()
	RegisterDashboard(nilMux, nil, nil)

	reqStats := httptest.NewRequest(http.MethodGet, "/api/stats?range=7d", nil)
	recStats := httptest.NewRecorder()
	nilMux.ServeHTTP(recStats, reqStats)
	if recStats.Code != http.StatusOK {
		t.Fatalf("nil tracker /api/stats status = %d, want 200", recStats.Code)
	}
	rawStats := recStats.Body.String()
	for _, nonNullKey := range []string{
		`"machines":[]`,
		`"selected_machine":"all"`,
		`"history_bucket_seconds":3600`,
		`"top_keys":[]`,
		`"top_char_keys":[]`,
		`"top_special_keys":[]`,
		`"history":[]`,
		`"calendar":[]`,
		`"clicks_history":[]`,
	} {
		if !strings.Contains(rawStats, nonNullKey) {
			t.Fatalf("nil tracker /api/stats JSON missing %s in %s", nonNullKey, rawStats)
		}
	}

	reqVC := httptest.NewRequest(http.MethodGet, "/api/videocall/stats?range=1h", nil)
	recVC := httptest.NewRecorder()
	nilMux.ServeHTTP(recVC, reqVC)
	rawVC := recVC.Body.String()
	for _, nonNullKey := range []string{
		`"app_breakdown":[]`,
		`"daily_minutes":[]`,
		`"bucket_minutes":[]`,
		`"bucket_seconds":60`,
	} {
		if !strings.Contains(rawVC, nonNullKey) {
			t.Fatalf("nil tracker /api/videocall/stats JSON missing %s in %s", nonNullKey, rawVC)
		}
	}
}

func TestLiveTrackerFederationEndpointsAndFallback(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)

	nowMin := time.Now().Add(-5 * time.Minute).Truncate(time.Minute).Unix()
	peerPath := filepath.Join(dataHome, "busygraph", "peer-laptop.db")

	// Pre-create peer DB in XDG_DATA_HOME/busygraph before NewTracker initializes so it attaches on startup.
	tr := tracker.NewTracker()
	t.Cleanup(func() { _ = tr.Close() })

	dbPeer, err := sql.Open("sqlite", peerPath)
	if err != nil {
		t.Fatalf("open peer db: %v", err)
	}
	_, err = dbPeer.Exec(`
		CREATE TABLE keystrokes (minute INTEGER, key_char TEXT, count INTEGER, PRIMARY KEY (minute, key_char)) WITHOUT ROWID;
		CREATE TABLE mouse_metrics (minute INTEGER, metric_name TEXT, value REAL, PRIMARY KEY (minute, metric_name)) WITHOUT ROWID;
		CREATE TABLE video_calls (minute INTEGER PRIMARY KEY, in_call INTEGER, camera_active INTEGER, microphone_active INTEGER, app TEXT);
		INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'p', 25), (?, '[SPACE]', 5), (?, '[BACKSPACE]', 2);
		INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', 300), (?, 'clicks_left', 4);
		INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Slack');
	`, nowMin, nowMin, nowMin, nowMin, nowMin, nowMin)
	_ = dbPeer.Close()
	if err != nil {
		t.Fatalf("seed peer db: %v", err)
	}

	// Re-open a fresh Tracker so peer-laptop.db is discovered and attached.
	_ = tr.Close()
	tr = tracker.NewTracker()
	t.Cleanup(func() { _ = tr.Close() })

	tr.Increment("a")
	tr.Increment("b")
	tr.Increment("[SHIFT]")
	tr.TrackMouseDelta(30, 40) // 50 px
	tr.TrackMouseClick("right")
	tr.TrackVideoCall(true, false, true, "Zoom")
	tr.Flush()

	srv := NewServer("127.0.0.1:2112", tr, nil)

	getJSON := func(path string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://localhost:2112"+path, nil)
		req.Host = "localhost:2112"
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	var allStats tracker.Stats
	getJSON("/api/stats?range=24h", &allStats)
	if allStats.SelectedMachine != "all" {
		t.Fatalf("default selected_machine = %q, want all", allStats.SelectedMachine)
	}
	if allStats.LocalMachine == "" || len(allStats.Machines) != 2 {
		t.Fatalf("machines = %v (local=%q), want 2 machines", allStats.Machines, allStats.LocalMachine)
	}
	if allStats.Total != 35 { // 32 peer + 3 local
		t.Fatalf("all total = %d, want 35", allStats.Total)
	}
	if allStats.Typing.PrintableChars != 32 || allStats.Typing.Backspaces != 2 || allStats.Typing.CharsPerBackspace != 16.0 {
		t.Fatalf("all typing = %+v, want PrintableChars=32 Backspaces=2 CharsPerBackspace=16", allStats.Typing)
	}

	var peerStats tracker.Stats
	getJSON("/api/stats?range=24h&machine=peer-laptop", &peerStats)
	if peerStats.SelectedMachine != "peer-laptop" || peerStats.Total != 32 {
		t.Fatalf("peer stats = selected:%q total:%d, want peer-laptop / 32", peerStats.SelectedMachine, peerStats.Total)
	}

	var localStats tracker.Stats
	getJSON("/api/stats?range=24h&machine="+allStats.LocalMachine, &localStats)
	if localStats.SelectedMachine != allStats.LocalMachine || localStats.Total != 3 {
		t.Fatalf("local stats = selected:%q total:%d, want %q / 3", localStats.SelectedMachine, localStats.Total, allStats.LocalMachine)
	}

	var fallbackStats tracker.Stats
	getJSON("/api/stats?range=24h&machine=unknown-host", &fallbackStats)
	if fallbackStats.SelectedMachine != "all" || fallbackStats.Total != 35 {
		t.Fatalf("fallback stats = selected:%q total:%d, want all / 35", fallbackStats.SelectedMachine, fallbackStats.Total)
	}

	var peerHeatmap []tracker.HeatmapPoint
	getJSON("/api/heatmap?machine=peer-laptop", &peerHeatmap)
	if len(peerHeatmap) != 1 || peerHeatmap[0].Keys != 32 || peerHeatmap[0].MousePx != 300 {
		t.Fatalf("peer heatmap = %+v, want 1 point with Keys=32 MousePx=300", peerHeatmap)
	}

	var peerVCStats tracker.VideoCallStats
	getJSON("/api/videocall/stats?range=24h&machine=peer-laptop", &peerVCStats)
	if peerVCStats.TotalMinutes != 1 || peerVCStats.BucketSeconds != 3600 || len(peerVCStats.BucketMinutes) == 0 {
		t.Fatalf("peer vc stats = %+v, want TotalMinutes=1 BucketSeconds=3600 non-empty BucketMinutes", peerVCStats)
	}

	var peerVCHeatmap []tracker.HeatmapPoint
	getJSON("/api/videocall/heatmap?machine=peer-laptop", &peerVCHeatmap)
	if len(peerVCHeatmap) != 1 || peerVCHeatmap[0].App != "Slack" {
		t.Fatalf("peer vc heatmap = %+v, want 1 point with App=Slack", peerVCHeatmap)
	}
}

func TestIncludeCalendarQueryParamAndHTTPContextCancellation(t *testing.T) {
	// 1. Verify stub propagation of include_calendar query param.
	stub := &stubDataSource{
		calendar: []tracker.TimePoint{{Time: 1700000000, Count: 123}},
	}
	mux := http.NewServeMux()
	registerDashboardRoutes(mux, assets, stub, nil)

	for _, tc := range []struct {
		query       string
		wantInclude bool
		wantCalLen  int
	}{
		{"?range=7d", true, 1},
		{"?range=7d&include_calendar=1", true, 1},
		{"?range=7d&include_calendar=true", true, 1},
		{"?range=7d&include_calendar=0", false, 0},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/stats"+tc.query, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/stats%s status = %d, want 200", tc.query, rec.Code)
		}
		if stub.lastIncludeCal != tc.wantInclude {
			t.Fatalf("GET /api/stats%s includeCalendar = %v, want %v", tc.query, stub.lastIncludeCal, tc.wantInclude)
		}
		var payload tracker.Stats
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/stats%s: %v", tc.query, err)
		}
		if payload.Calendar == nil || len(payload.Calendar) != tc.wantCalLen {
			t.Fatalf("GET /api/stats%s calendar = %#v, want non-nil len %d", tc.query, payload.Calendar, tc.wantCalLen)
		}
	}

	// 2. Verify live Tracker + HTTP r.Context() cancellation and include_calendar=0 cache safety.
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	tr := tracker.NewTracker()
	t.Cleanup(func() { _ = tr.Close() })

	tr.Increment("a")
	tr.Increment("b")
	tr.TrackVideoCall(true, true, true, "Zoom")
	tr.Flush()

	srv := NewServer("127.0.0.1:2112", tr, nil)

	// Pre-canceled HTTP requests across all 4 tracker endpoints must abort cleanly without poisoning caches.
	for _, path := range []string{
		"/api/stats?range=30d",
		"/api/videocall/stats?range=30d",
		"/api/heatmap",
		"/api/videocall/heatmap",
	} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "http://localhost:2112"+path, nil).WithContext(ctx)
		req.Host = "localhost:2112"
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Body.Len() != 0 {
			t.Fatalf("expected empty body for canceled HTTP request %s, got %q", path, rec.Body.String())
		}
	}

	// Request with include_calendar=0 returns empty calendar array, while subsequent default request returns non-empty calendar!
	reqNoCal := httptest.NewRequest(http.MethodGet, "http://localhost:2112/api/stats?range=30d&include_calendar=0", nil)
	reqNoCal.Host = "localhost:2112"
	recNoCal := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recNoCal, reqNoCal)
	if recNoCal.Code != http.StatusOK {
		t.Fatalf("GET /api/stats?range=30d&include_calendar=0 status = %d, want 200", recNoCal.Code)
	}
	var stNoCal tracker.Stats
	if err := json.Unmarshal(recNoCal.Body.Bytes(), &stNoCal); err != nil {
		t.Fatalf("decode stNoCal: %v", err)
	}
	if stNoCal.Total != 2 || len(stNoCal.Calendar) != 0 {
		t.Fatalf("stNoCal = Total:%d Calendar:%+v, want Total=2 Calendar=[]", stNoCal.Total, stNoCal.Calendar)
	}

	reqWithCal := httptest.NewRequest(http.MethodGet, "http://localhost:2112/api/stats?range=30d", nil)
	reqWithCal.Host = "localhost:2112"
	recWithCal := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recWithCal, reqWithCal)
	if recWithCal.Code != http.StatusOK {
		t.Fatalf("GET /api/stats?range=30d status = %d, want 200", recWithCal.Code)
	}
	var stWithCal tracker.Stats
	if err := json.Unmarshal(recWithCal.Body.Bytes(), &stWithCal); err != nil {
		t.Fatalf("decode stWithCal: %v", err)
	}
	if stWithCal.Total != 2 || len(stWithCal.Calendar) == 0 {
		t.Fatalf("stWithCal = Total:%d Calendar:%+v, want Total=2 non-empty Calendar", stWithCal.Total, stWithCal.Calendar)
	}

	// In-flight HTTP cancellation using blocking stubDataSource.
	blockCh := make(chan struct{})
	blockStub := &stubDataSource{blockCh: blockCh}
	blockMux := http.NewServeMux()
	registerDashboardRoutes(blockMux, assets, blockStub, nil)

	inFlightCtx, cancelInFlight := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		req := httptest.NewRequest(http.MethodGet, "/api/stats?range=1y", nil).WithContext(inFlightCtx)
		rec := httptest.NewRecorder()
		blockMux.ServeHTTP(rec, req)
	}()
	time.Sleep(10 * time.Millisecond)
	cancelInFlight()
	select {
	case <-doneCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("in-flight HTTP handler did not abort promptly on r.Context() cancel")
	}
	close(blockCh)
}
