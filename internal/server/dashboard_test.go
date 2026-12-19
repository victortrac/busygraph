package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
)

type stubDataSource struct {
	heatmap          []tracker.HeatmapPoint
	videoCallHeatmap []tracker.HeatmapPoint
	lastStatsRange   string
	lastVCRange      string
}

func (s *stubDataSource) GetHeatmap() []tracker.HeatmapPoint {
	return s.heatmap
}

func (s *stubDataSource) GetStats(timeRange string) tracker.Stats {
	s.lastStatsRange = timeRange
	return tracker.Stats{
		Total:       42,
		TopKeys:     []tracker.KeyCount{},
		History:     []tracker.TimePoint{},
		Calendar:    []tracker.TimePoint{},
		BusiestHour: -1,
		BusiestDay:  -1,
	}
}

func (s *stubDataSource) GetVideoCallStats(timeRange string) tracker.VideoCallStats {
	s.lastVCRange = timeRange
	return tracker.VideoCallStats{
		TotalMinutes: 15,
		AppBreakdown: []tracker.AppCallStats{},
		DailyMinutes: []tracker.TimePoint{},
		Heatmap:      []tracker.HeatmapPoint{},
	}
}

func (s *stubDataSource) GetVideoCallHeatmap() []tracker.HeatmapPoint {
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
