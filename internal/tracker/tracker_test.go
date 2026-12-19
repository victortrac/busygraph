package tracker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestIncrementBuffersKeystrokesBeforeFlush(t *testing.T) {
	tr := newTestTracker(t)

	tr.Increment("a")
	tr.Increment("a")
	tr.Increment("b")

	if got := persistedKeystrokeCount(t, tr); got != 0 {
		t.Fatalf("Increment wrote %d keystrokes before flush, want 0", got)
	}
}

func TestFlushPersistsBufferedKeystrokes(t *testing.T) {
	tr := newTestTracker(t)

	tr.Increment("a")
	tr.Increment("a")
	tr.Increment("b")
	tr.Flush()

	want := map[string]int{"a": 2, "b": 1}
	if got := persistedKeystrokeCountsByKey(t, tr); !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted keystrokes = %v, want %v", got, want)
	}
}

func TestGetStatsIncludesBufferedKeystrokes(t *testing.T) {
	tr := newTestTracker(t)

	tr.Increment("a")
	tr.Increment("a")

	stats := tr.GetStats("1h")
	if stats.Total != 2 {
		t.Fatalf("GetStats total = %d, want 2", stats.Total)
	}
}

func TestGetStatsFlushesMouseMetrics(t *testing.T) {
	tr := newTestTracker(t)

	tr.TrackMouseClick("left")
	tr.TrackMouseClick("left")
	tr.TrackMouseClick("right")
	tr.TrackMouseScroll(-120)
	tr.TrackMouseDelta(3, 4)

	stats := tr.GetStats("1h")
	if stats.Mouse.ClicksLeft != 2 || stats.Mouse.ClicksRight != 1 || stats.Mouse.Scroll != 120 || stats.Mouse.Distance != 5 {
		t.Fatalf("GetStats mouse = %+v, want ClicksLeft=2 ClicksRight=1 Scroll=120 Distance=5", stats.Mouse)
	}
}

func TestGetMenuStatsIncludesBufferedKeystrokes(t *testing.T) {
	tr := newTestTracker(t)

	tr.Increment("a")
	tr.Increment("a")
	tr.Increment("b")
	tr.TrackMouseClick("left")
	tr.TrackMouseDelta(6, 8)

	stats := tr.GetMenuStats()
	if stats.Total != 3 {
		t.Fatalf("GetMenuStats total = %d, want 3", stats.Total)
	}
	if stats.KPM.Max != 3 {
		t.Fatalf("GetMenuStats max KPM = %d, want 3", stats.KPM.Max)
	}
	if stats.Mouse.ClicksLeft != 1 || stats.Mouse.Distance != 10 {
		t.Fatalf("GetMenuStats mouse = %+v, want ClicksLeft=1 Distance=10", stats.Mouse)
	}
}

func TestMultiInstanceMouseIsolation(t *testing.T) {
	tr1 := newTestTracker(t)
	tr2 := newTestTracker(t)

	tr1.TrackMouseClick("left")
	tr1.TrackMouseClick("left")
	tr1.TrackMouseScroll(50)
	tr1.TrackMouseMove(0, 0)
	tr1.TrackMouseMove(3, 4) // dist = 5

	tr2.TrackMouseClick("right")
	tr2.TrackMouseScroll(200)
	tr2.TrackMouseMove(10, 10)
	tr2.TrackMouseMove(16, 18) // dist = 10

	s1 := tr1.GetStats("1h")
	s2 := tr2.GetStats("1h")

	if s1.Mouse.ClicksLeft != 2 || s1.Mouse.ClicksRight != 0 || s1.Mouse.Scroll != 50 || s1.Mouse.Distance != 5 {
		t.Fatalf("tr1 mouse = %+v, want ClicksLeft=2 ClicksRight=0 Scroll=50 Distance=5", s1.Mouse)
	}
	if s2.Mouse.ClicksLeft != 0 || s2.Mouse.ClicksRight != 1 || s2.Mouse.Scroll != 200 || s2.Mouse.Distance != 10 {
		t.Fatalf("tr2 mouse = %+v, want ClicksLeft=0 ClicksRight=1 Scroll=200 Distance=10", s2.Mouse)
	}
}

func TestTrackMouseMoveMinusOneAndLargeDeltas(t *testing.T) {
	tr := newTestTracker(t)

	// Starting at (-1, -1) is valid on multi-monitor setups and must not act as
	// an uninitialized sentinel on subsequent moves.
	tr.TrackMouseMove(-1, -1)
	tr.TrackMouseMove(2, 3)   // dx=3, dy=4 -> +5
	tr.TrackMouseMove(-1, -1) // dx=-3, dy=-4 -> +5 (total 10)
	tr.TrackMouseMove(2, 3)   // dx=3, dy=4 -> +5 (total 15)

	// Wide multi-monitor jump that overflows signed int16 subtraction if not widened first:
	// 20000 - (-20000) = 40000 (> 32767).
	tr2 := newTestTracker(t)
	tr2.TrackMouseMove(-20000, 0)
	tr2.TrackMouseMove(20000, 0) // +40000

	// Extreme full-range int16 jump: 32767 - (-32768) = 65535, plus MinInt16 scroll.
	tr3 := newTestTracker(t)
	tr3.TrackMouseMove(math.MinInt16, 0)
	tr3.TrackMouseMove(math.MaxInt16, 0) // +65535
	tr3.TrackMouseScroll(math.MinInt16)  // +32768

	if got := tr.GetStats("1h").Mouse.Distance; got != 15 {
		t.Fatalf("(-1,-1) round-trip distance = %v, want 15", got)
	}
	if got := tr2.GetStats("1h").Mouse.Distance; got != 40000 {
		t.Fatalf("wide monitor distance = %v, want 40000", got)
	}
	s3 := tr3.GetStats("1h")
	if s3.Mouse.Distance != 65535 {
		t.Fatalf("extreme int16 distance = %v, want 65535", s3.Mouse.Distance)
	}
	if s3.Mouse.Scroll != 32768 {
		t.Fatalf("MinInt16 scroll = %d, want 32768", s3.Mouse.Scroll)
	}
}

func TestCloseFlushesPendingMetricsAndIsIdempotent(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	tr := NewTracker()

	tr.Increment("x")
	tr.Increment("y")
	tr.TrackMouseClick("left")
	tr.TrackMouseDelta(3, 4)

	if err := tr.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}

	if err := tr.db.Ping(); err == nil {
		t.Fatalf("expected tr.db to be closed after Close()")
	}

	// Re-open the underlying SQLite file directly to verify final Flush happened before db.Close().
	hostPath := filepath.Join(dataHome, "busygraph", tr.hostname+".db")
	db, err := sql.Open("sqlite", hostPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer db.Close()

	var ksTotal int
	if err := db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM keystrokes`).Scan(&ksTotal); err != nil {
		t.Fatalf("query keystrokes after Close: %v", err)
	}
	if ksTotal != 2 {
		t.Fatalf("persisted keystrokes on Close = %d, want 2", ksTotal)
	}

	var dist float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(value), 0) FROM mouse_metrics WHERE metric_name = 'distance'`).Scan(&dist); err != nil {
		t.Fatalf("query mouse distance after Close: %v", err)
	}
	if dist != 5 {
		t.Fatalf("persisted mouse distance on Close = %v, want 5", dist)
	}
}

func TestFlushFailurePreservesBufferedMetricsWithoutDoubleCounting(t *testing.T) {
	tr := newTestTracker(t)

	beforeKS := readPromCounter(t, "busygraph_keystrokes_total", nil)
	beforeDist := readPromCounter(t, "busygraph_mouse_distance_pixels_total", nil)

	tr.Increment("a")
	tr.Increment("a")
	tr.TrackMouseClick("left")
	tr.TrackMouseDelta(3, 4) // 5

	// Simulate transient SQLite write error via query_only mode.
	tr.dbMu.Lock()
	if _, err := tr.db.Exec(`PRAGMA query_only = ON;`); err != nil {
		tr.dbMu.Unlock()
		t.Fatalf("enable query_only: %v", err)
	}
	tr.dbMu.Unlock()

	tr.Flush()

	// Prometheus must not have incremented on failed flush.
	if got := readPromCounter(t, "busygraph_keystrokes_total", nil) - beforeKS; got != 0 {
		t.Fatalf("prom keystrokes delta after failed flush = %v, want 0", got)
	}

	// Record more activity while previous data is still buffered.
	tr.Increment("a")
	tr.Increment("b")
	tr.TrackMouseClick("right")
	tr.TrackMouseDelta(6, 8) // 10

	// Restore writability and flush again.
	tr.dbMu.Lock()
	if _, err := tr.db.Exec(`PRAGMA query_only = OFF;`); err != nil {
		tr.dbMu.Unlock()
		t.Fatalf("disable query_only: %v", err)
	}
	tr.dbMu.Unlock()

	tr.Flush()

	wantKS := map[string]int{"a": 3, "b": 1}
	if got := persistedKeystrokeCountsByKey(t, tr); !reflect.DeepEqual(got, wantKS) {
		t.Fatalf("persisted keystrokes after recovery = %v, want %v", got, wantKS)
	}

	stats := tr.GetStats("1h")
	if stats.Mouse.ClicksLeft != 1 || stats.Mouse.ClicksRight != 1 || stats.Mouse.Distance != 15 {
		t.Fatalf("mouse stats after recovery = %+v, want ClicksLeft=1 ClicksRight=1 Distance=15", stats.Mouse)
	}

	if got := readPromCounter(t, "busygraph_keystrokes_total", nil) - beforeKS; got != 4 {
		t.Fatalf("prom keystrokes delta after recovery = %v, want 4", got)
	}
	if got := readPromCounter(t, "busygraph_mouse_distance_pixels_total", nil) - beforeDist; got != 15 {
		t.Fatalf("prom mouse distance delta after recovery = %v, want 15", got)
	}
}

func TestPrometheusMetricsPrivacyAndCompleteness(t *testing.T) {
	tr := newTestTracker(t)

	beforeKS := readPromCounter(t, "busygraph_keystrokes_total", nil)
	beforeDist := readPromCounter(t, "busygraph_mouse_distance_pixels_total", nil)
	beforeLeft := readPromCounter(t, "busygraph_mouse_clicks_total", map[string]string{"button": "left"})
	beforeRight := readPromCounter(t, "busygraph_mouse_clicks_total", map[string]string{"button": "right"})
	beforeScroll := readPromCounter(t, "busygraph_mouse_scroll_units_total", nil)

	// Increment must NOT leak individual key labels or increment real-time counters before Flush.
	tr.Increment("secret_char")
	assertNoKeyLabelOnKeystrokesMetric(t)
	if got := readPromCounter(t, "busygraph_keystrokes_total", nil) - beforeKS; got != 0 {
		t.Fatalf("busygraph_keystrokes_total incremented by %v before Flush, want 0", got)
	}

	tr.TrackMouseClick("left")
	tr.TrackMouseClick("right")
	tr.TrackMouseClick("right")
	tr.TrackMouseScroll(42)
	tr.TrackMouseDelta(6, 8) // 10
	tr.Flush()

	assertNoKeyLabelOnKeystrokesMetric(t)
	if got := readPromCounter(t, "busygraph_keystrokes_total", nil) - beforeKS; got != 1 {
		t.Fatalf("busygraph_keystrokes_total delta = %v, want 1", got)
	}
	if got := readPromCounter(t, "busygraph_mouse_distance_pixels_total", nil) - beforeDist; got != 10 {
		t.Fatalf("busygraph_mouse_distance_pixels_total delta = %v, want 10", got)
	}
	if got := readPromCounter(t, "busygraph_mouse_clicks_total", map[string]string{"button": "left"}) - beforeLeft; got != 1 {
		t.Fatalf("busygraph_mouse_clicks_total{left} delta = %v, want 1", got)
	}
	if got := readPromCounter(t, "busygraph_mouse_clicks_total", map[string]string{"button": "right"}) - beforeRight; got != 2 {
		t.Fatalf("busygraph_mouse_clicks_total{right} delta = %v, want 2", got)
	}
	if got := readPromCounter(t, "busygraph_mouse_scroll_units_total", nil) - beforeScroll; got != 42 {
		t.Fatalf("busygraph_mouse_scroll_units_total delta = %v, want 42", got)
	}

	// Video call gauges reflect active and inactive transitions.
	tr.TrackVideoCall(true, true, false, "Zoom")
	if got := readPromGauge(t, "busygraph_videocall_in_call"); got != 1 {
		t.Fatalf("videocall_in_call = %v, want 1", got)
	}
	if got := readPromGauge(t, "busygraph_videocall_camera_active"); got != 1 {
		t.Fatalf("videocall_camera_active = %v, want 1", got)
	}
	if got := readPromGauge(t, "busygraph_videocall_microphone_active"); got != 0 {
		t.Fatalf("videocall_microphone_active = %v, want 0", got)
	}

	tr.TrackVideoCall(false, false, false, "")
	if got := readPromGauge(t, "busygraph_videocall_in_call"); got != 0 {
		t.Fatalf("videocall_in_call after call end = %v, want 0", got)
	}
	if got := readPromGauge(t, "busygraph_videocall_camera_active"); got != 0 {
		t.Fatalf("videocall_camera_active after call end = %v, want 0", got)
	}
	if got := readPromGauge(t, "busygraph_videocall_microphone_active"); got != 0 {
		t.Fatalf("videocall_microphone_active after call end = %v, want 0", got)
	}
}

func TestFederationAliasCollisionDetachSurvivalAndVideoCallDedup(t *testing.T) {
	tr := newTestTracker(t)

	// 1. Initial views created once in NewTracker; idle refresh does NOT drop/recreate views.
	if tr.viewRecreations != 1 {
		t.Fatalf("initial viewRecreations = %d, want 1", tr.viewRecreations)
	}
	tr.refreshAttached()
	if tr.viewRecreations != 1 {
		t.Fatalf("viewRecreations after idle refreshAttached = %d, want 1 (no churn)", tr.viewRecreations)
	}

	// 2. Alias collision avoidance: work-pc.db vs work_pc.db must get distinct aliases.
	aliasDash := sanitizeAlias("work-pc.db")
	aliasUnder := sanitizeAlias("work_pc.db")
	if aliasDash == aliasUnder {
		t.Fatalf("sanitizeAlias collision: %q == %q", aliasDash, aliasUnder)
	}

	nowMin := time.Now().Truncate(time.Minute).Unix()
	prevMin := nowMin - 60

	// Local data: 5 keystrokes, overlapping call at nowMin (camera=1, mic=0, app="")
	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 5)`, nowMin)
	if err != nil {
		tr.dbMu.Unlock()
		t.Fatalf("insert local keystrokes: %v", err)
	}
	_, err = tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 0, '')`, nowMin)
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert local video_call: %v", err)
	}

	// Peer 1: work-pc.db -> 10 keystrokes, overlapping call at nowMin (camera=0, mic=1, app="Zoom")
	peer1Path := filepath.Join(tr.dataDir, "work-pc.db")
	createPeerDB(t, peer1Path, nowMin, 10, true, false, true, "Zoom")

	// Peer 2: work_pc.db -> 20 keystrokes, overlapping call at nowMin + distinct call at prevMin
	peer2Path := filepath.Join(tr.dataDir, "work_pc.db")
	createPeerDB(t, peer2Path, nowMin, 20, true, true, true, "Zoom")
	addPeerCallMinute(t, peer2Path, prevMin, true, false, true, "Meet")

	tr.refreshAttached()
	if len(tr.attached) != 2 {
		t.Fatalf("attached count = %d, want 2 (%v)", len(tr.attached), tr.attached)
	}
	if tr.viewRecreations != 2 {
		t.Fatalf("viewRecreations after attaching 2 peers = %d, want 2", tr.viewRecreations)
	}

	// Verify combined keystrokes (5 + 10 + 20 = 35) and deduplicated AvgCallMinutesPerDay (2 call mins / 1 day = 2.0, not 4.0)
	stats := tr.GetStats("24h")
	if stats.Total != 35 {
		t.Fatalf("federated keystroke total = %d, want 35", stats.Total)
	}
	if math.Abs(stats.AvgCallMinutesPerDay-2.0) > 0.05 {
		t.Fatalf("federated AvgCallMinutesPerDay = %v, want ~2.0", stats.AvgCallMinutesPerDay)
	}

	// Verify federated video_calls deduplication across 3 DBs (nowMin + prevMin = 2 minutes, NOT 4!)
	vcStats := tr.GetVideoCallStats("24h")
	if vcStats.TotalMinutes != 2 {
		t.Fatalf("federated TotalMinutes = %d, want 2 (no double-counting)", vcStats.TotalMinutes)
	}
	if vcStats.CameraMinutes != 1 {
		t.Fatalf("federated CameraMinutes = %d, want 1", vcStats.CameraMinutes)
	}
	if vcStats.MicrophoneMinutes != 2 {
		t.Fatalf("federated MicrophoneMinutes = %d, want 2", vcStats.MicrophoneMinutes)
	}
	wantApps := []AppCallStats{{App: "Zoom", Minutes: 1}, {App: "Meet", Minutes: 1}}
	if len(vcStats.AppBreakdown) != 2 || vcStats.AppBreakdown[0].Minutes != 1 || vcStats.AppBreakdown[1].Minutes != 1 {
		t.Fatalf("federated AppBreakdown = %+v, want %+v", vcStats.AppBreakdown, wantApps)
	}
	totalDaily := 0
	for _, dp := range vcStats.DailyMinutes {
		totalDaily += dp.Count
	}
	if totalDaily != 2 {
		t.Fatalf("federated DailyMinutes sum = %d, want 2", totalDaily)
	}
	if len(vcStats.Heatmap) != 0 {
		t.Fatalf("VideoCallStats.Heatmap len = %d, want 0 (unused query removed)", len(vcStats.Heatmap))
	}

	vcHeatmap := tr.GetVideoCallHeatmap()
	if len(vcHeatmap) != 2 {
		t.Fatalf("federated GetVideoCallHeatmap len = %d, want 2", len(vcHeatmap))
	}

	// Idle refresh with 2 peers attached must NOT recreate views.
	tr.refreshAttached()
	if tr.viewRecreations != 2 {
		t.Fatalf("viewRecreations after idle refresh with peers = %d, want 2", tr.viewRecreations)
	}

	// 3. Detach 1 of 2 peers (2 -> 1 transition): views MUST be recreated so queries survive!
	if err := os.Remove(peer1Path); err != nil {
		t.Fatalf("remove peer1: %v", err)
	}
	tr.refreshAttached()
	if len(tr.attached) != 1 {
		t.Fatalf("attached count after removing peer1 = %d, want 1", len(tr.attached))
	}
	if tr.viewRecreations != 3 {
		t.Fatalf("viewRecreations after detaching peer1 = %d, want 3", tr.viewRecreations)
	}

	statsAfter1 := tr.GetStats("24h")
	if statsAfter1.Total != 25 { // local 5 + peer2 20
		t.Fatalf("total after detaching peer1 = %d, want 25", statsAfter1.Total)
	}

	// 4. Detach remaining peer (1 -> 0 transition): views survive with local-only data.
	if err := os.Remove(peer2Path); err != nil {
		t.Fatalf("remove peer2: %v", err)
	}
	tr.refreshAttached()
	if len(tr.attached) != 0 {
		t.Fatalf("attached count after removing peer2 = %d, want 0", len(tr.attached))
	}
	if tr.viewRecreations != 4 {
		t.Fatalf("viewRecreations after detaching peer2 = %d, want 4", tr.viewRecreations)
	}

	statsLocal := tr.GetStats("24h")
	if statsLocal.Total != 5 {
		t.Fatalf("total after detaching all peers = %d, want 5", statsLocal.Total)
	}
}

func TestTimeRangeCanonicalizationCapsCacheSize(t *testing.T) {
	tr := newTestTracker(t)

	now := time.Now()
	twoHoursAgo := now.Add(-2 * time.Hour).Truncate(time.Minute).Unix()
	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Zoom')`, twoHoursAgo)
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert video_call 2h ago: %v", err)
	}

	for i := 0; i < 40; i++ {
		badRange := fmt.Sprintf("arbitrary-range-%d", i)
		_ = tr.GetStats(badRange)
		vc := tr.GetVideoCallStats(badRange)
		// Default for GetVideoCallStats is "24h", so a call 2 hours ago MUST be counted.
		if vc.TotalMinutes != 1 {
			t.Fatalf("GetVideoCallStats(%q) TotalMinutes = %d, want 1 (default 24h)", badRange, vc.TotalMinutes)
		}
	}
	_ = tr.GetStats("")
	_ = tr.GetVideoCallStats("")

	if got := tr.statsCache.size(); got != 1 {
		t.Fatalf("statsCache size after 40 invalid ranges = %d, want 1", got)
	}
	if got := tr.vcStatsCache.size(); got != 1 {
		t.Fatalf("vcStatsCache size after 40 invalid ranges = %d, want 1", got)
	}
}

func TestTTLCacheSingleflightDeduplicatesConcurrentMisses(t *testing.T) {
	cache := newTTLCache[int]()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	const workers = 16
	var wg sync.WaitGroup
	results := make([]int, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = cache.getOrCompute("same-key", time.Minute, func() int {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return 99
			})
		}(i)
		if i == 0 {
			<-started
		}
	}

	// Give follower goroutines a moment to queue on the inflight entry.
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("singleflight fn called %d times, want 1", got)
	}
	for i, r := range results {
		if r != 99 {
			t.Fatalf("results[%d] = %d, want 99", i, r)
		}
	}
}

func TestHeatmapsNonNilSortedAndBoundedTo366Days(t *testing.T) {
	tr := newTestTracker(t)

	// Empty heatmaps must be non-nil slices that JSON-encode as `[]`, never `null`.
	emptyAct := tr.GetHeatmap()
	if emptyAct == nil || len(emptyAct) != 0 {
		t.Fatalf("empty GetHeatmap() = %#v, want non-nil empty slice", emptyAct)
	}
	rawAct, _ := json.Marshal(emptyAct)
	if string(rawAct) != "[]" {
		t.Fatalf("empty GetHeatmap() JSON = %s, want []", rawAct)
	}

	emptyVC := tr.GetVideoCallHeatmap()
	if emptyVC == nil || len(emptyVC) != 0 {
		t.Fatalf("empty GetVideoCallHeatmap() = %#v, want non-nil empty slice", emptyVC)
	}
	rawVC, _ := json.Marshal(emptyVC)
	if string(rawVC) != "[]" {
		t.Fatalf("empty GetVideoCallHeatmap() JSON = %s, want []", rawVC)
	}

	// Clear heatmap cache and populate out-of-order + >366d old timestamps.
	tr.invalidateCaches()
	now := time.Now().Truncate(time.Minute)
	tooOld := now.AddDate(0, 0, -400).Unix()
	t1 := now.AddDate(0, 0, -10).Unix()
	t2 := now.AddDate(0, 0, -5).Unix()
	t3 := now.AddDate(0, 0, -1).Unix()

	tr.dbMu.Lock()
	for _, row := range []struct {
		ts  int64
		cnt int
	}{
		{t2, 20},
		{tooOld, 99},
		{t3, 30},
		{t1, 10},
	} {
		if _, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'k', ?)`, row.ts, row.cnt); err != nil {
			tr.dbMu.Unlock()
			t.Fatalf("insert keystroke: %v", err)
		}
		if _, err := tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 0, 1, 'Zoom')`, row.ts); err != nil {
			tr.dbMu.Unlock()
			t.Fatalf("insert video_call: %v", err)
		}
	}
	tr.dbMu.Unlock()

	act := tr.GetHeatmap()
	wantTS := []int64{t1, t2, t3}
	if len(act) != 3 {
		t.Fatalf("GetHeatmap len = %d, want 3 (400d-old point excluded); got %+v", len(act), act)
	}
	for i, want := range wantTS {
		if act[i].Timestamp != want {
			t.Fatalf("GetHeatmap[%d].Timestamp = %d, want %d", i, act[i].Timestamp, want)
		}
	}

	vc := tr.GetVideoCallHeatmap()
	if len(vc) != 3 {
		t.Fatalf("GetVideoCallHeatmap len = %d, want 3; got %+v", len(vc), vc)
	}
	for i, want := range wantTS {
		if vc[i].Timestamp != want {
			t.Fatalf("GetVideoCallHeatmap[%d].Timestamp = %d, want %d", i, vc[i].Timestamp, want)
		}
	}
}

func TestOneYearHistoryBucketsByLocalCalendarMidnight(t *testing.T) {
	// If invoked as a timezone helper subprocess, run the local-midnight check
	// directly in this fresh process where both Go's time.Local and SQLite's
	// 'localtime' initialized from TZ at startup.
	if tzMode := os.Getenv("BUSYGRAPH_TEST_TZ_SUBPROC"); tzMode != "" {
		h1, err1 := time.ParseDuration(os.Getenv("BUSYGRAPH_TEST_H1"))
		h2, err2 := time.ParseDuration(os.Getenv("BUSYGRAPH_TEST_H2"))
		if err1 != nil || err2 != nil {
			t.Fatalf("invalid test durations: %v / %v", err1, err2)
		}
		verifyOneYearLocalMidnight(t, time.Local, h1, h2)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, tc := range []struct {
		name   string
		tzName string
		h1, h2 string
	}{
		// America/Los_Angeles (UTC-8/-7, with DST): 10:00 Local and 20:00 Local cross UTC midnight.
		{name: "America_Los_Angeles", tzName: "America/Los_Angeles", h1: "10h", h2: "20h"},
		// Asia/Tokyo (UTC+9): 02:00 Local and 14:00 Local cross UTC midnight in the opposite direction.
		{name: "Asia_Tokyo", tzName: "Asia/Tokyo", h1: "2h", h2: "14h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := time.LoadLocation(tc.tzName); err != nil {
				t.Skipf("timezone %s unavailable: %v", tc.tzName, err)
			}
			cmd := exec.Command(exe, "-test.run=^TestOneYearHistoryBucketsByLocalCalendarMidnight$", "-test.v")
			env := make([]string, 0, len(os.Environ())+4)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "TZ=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env,
				"TZ="+tc.tzName,
				"BUSYGRAPH_TEST_TZ_SUBPROC=1",
				"BUSYGRAPH_TEST_H1="+tc.h1,
				"BUSYGRAPH_TEST_H2="+tc.h2,
			)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("subprocess TZ=%s failed: %v\n%s", tc.tzName, err, out)
			}
		})
	}
}

func verifyOneYearLocalMidnight(t *testing.T, loc *time.Location, h1, h2 time.Duration) {
	t.Helper()

	tr := newTestTracker(t)

	nowLocal := time.Now().In(loc)
	yesterdayMidnight := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day()-1, 0, 0, 0, 0, loc)
	t1 := yesterdayMidnight.Add(h1).Unix()
	t2 := yesterdayMidnight.Add(h2).Unix()

	tr.dbMu.Lock()
	if _, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 7), (?, 'b', 11)`, t1, t2); err != nil {
		tr.dbMu.Unlock()
		t.Fatalf("insert local-day keystrokes: %v", err)
	}
	tr.dbMu.Unlock()

	stats := tr.GetStats("1y")
	if len(stats.History) == 0 {
		t.Fatalf("expected non-empty 1y history")
	}

	foundYesterday := false
	sumHistory := 0
	for i, pt := range stats.History {
		tm := time.Unix(pt.Time, 0).In(loc)
		if tm.Hour() != 0 || tm.Minute() != 0 || tm.Second() != 0 {
			t.Fatalf("History[%d] timestamp %d (%v) is not local midnight", i, pt.Time, tm)
		}
		if i > 0 && pt.Time <= stats.History[i-1].Time {
			t.Fatalf("History not strictly ascending at %d: %d <= %d", i, pt.Time, stats.History[i-1].Time)
		}
		if pt.Time == yesterdayMidnight.Unix() {
			foundYesterday = true
			if pt.Count != 18 {
				t.Fatalf("yesterday local bucket count = %d, want 18 (7 + 11 combined)", pt.Count)
			}
		}
		sumHistory += pt.Count
	}
	if !foundYesterday {
		t.Fatalf("yesterday local midnight %d not found in 1y History", yesterdayMidnight.Unix())
	}
	if sumHistory != 18 {
		t.Fatalf("1y History sum = %d, want 18", sumHistory)
	}
}

func TestBusiestHourAndDayAndWithoutRowidSchema(t *testing.T) {
	tr := newTestTracker(t)

	// Verify WITHOUT ROWID on composite-PK tables keystrokes and mouse_metrics.
	for _, tbl := range []string{"keystrokes", "mouse_metrics"} {
		var createSQL string
		tr.dbMu.Lock()
		err := tr.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&createSQL)
		tr.dbMu.Unlock()
		if err != nil {
			t.Fatalf("query schema for %s: %v", tbl, err)
		}
		if !strings.Contains(strings.ToUpper(createSQL), "WITHOUT ROWID") {
			t.Fatalf("table %s schema missing WITHOUT ROWID: %s", tbl, createSQL)
		}
	}

	// Pick a timestamp safely within the last 24h and same hour, and verify BusiestHour & BusiestDay.
	target := time.Now().Add(-2 * time.Hour).Truncate(time.Minute)
	if target.Minute() == 59 {
		target = target.Add(-time.Minute)
	}
	m1 := target.Unix()
	m2 := target.Add(time.Minute).Unix()

	tr.dbMu.Lock()
	// m1 has both keystroke and video_call (UNION should count m1 once, not twice), m2 has video_call.
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 3)`, m1)
	if err == nil {
		_, err = tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 0, 1, 'Zoom'), (?, 1, 0, 1, 'Zoom')`, m1, m2)
	}
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert activity rows: %v", err)
	}

	stats := tr.GetStats("24h")
	if stats.BusiestHour != target.Hour() {
		t.Fatalf("BusiestHour = %d, want %d", stats.BusiestHour, target.Hour())
	}
	if stats.BusiestDay != int(target.Weekday()) {
		t.Fatalf("BusiestDay = %d, want %d", stats.BusiestDay, int(target.Weekday()))
	}
}

func TestInputHooksNeverBlockOnDBMutex(t *testing.T) {
	tr := newTestTracker(t)

	// Hold dbMu to simulate a slow SQLite scan.
	tr.dbMu.Lock()

	done := make(chan struct{})
	go func() {
		tr.Increment("k")
		tr.TrackMouseClick("left")
		tr.TrackMouseScroll(15)
		tr.TrackMouseMove(0, 0)
		tr.TrackMouseMove(3, 4)
		tr.TrackMouseDelta(6, 8)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		tr.dbMu.Unlock()
		t.Fatalf("input hook methods blocked while dbMu was held")
	}

	tr.dbMu.Unlock()

	stats := tr.GetStats("1h")
	if stats.Total != 1 || stats.Mouse.ClicksLeft != 1 || stats.Mouse.Scroll != 15 || stats.Mouse.Distance != 15 {
		t.Fatalf("stats after unlocking dbMu = total:%d mouse:%+v", stats.Total, stats.Mouse)
	}
}

func TestConcurrentHooksAndQueriesRaceFree(t *testing.T) {
	tr := newTestTracker(t)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				tr.Increment("a")
				tr.TrackMouseClick("left")
				tr.TrackMouseScroll(10)
				tr.TrackMouseMove(int16(j), int16(j*2))
				tr.TrackMouseDelta(1, 1)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 15; j++ {
			tr.Flush()
			tr.refreshAttached()
			_ = tr.GetStats("1h")
			_ = tr.GetStatsForMachine("24h", tr.hostname)
			_ = tr.GetStatsForMachine("24h", "unknown")
			_ = tr.GetMenuStats()
			_ = tr.GetHeatmap()
			_ = tr.GetHeatmapForMachine(tr.hostname)
			_ = tr.GetVideoCallStats("24h")
			_ = tr.GetVideoCallStatsForMachine("1h", tr.hostname)
			_ = tr.GetVideoCallHeatmap()
			_ = tr.GetVideoCallHeatmapForMachine(tr.hostname)
			tr.TrackVideoCall(j%2 == 0, j%2 == 0, true, "Zoom")
		}
	}()

	wg.Wait()
	tr.invalidateCaches()
	stats := tr.GetStats("1h")
	if stats.Total != 400 {
		t.Fatalf("concurrent total keystrokes = %d, want 400", stats.Total)
	}
	if stats.Mouse.ClicksLeft != 400 {
		t.Fatalf("concurrent left clicks = %d, want 400", stats.Mouse.ClicksLeft)
	}
}

func newTestTracker(t *testing.T) *Tracker {
	t.Helper()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	tr := NewTracker()
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func createPeerDB(t *testing.T, path string, minute int64, keystrokes int, inCall, cam, mic bool, app string) {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open peer db %s: %v", path, err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE keystrokes (
			minute INTEGER,
			key_char TEXT,
			count INTEGER,
			PRIMARY KEY (minute, key_char)
		) WITHOUT ROWID;
		CREATE TABLE mouse_metrics (
			minute INTEGER,
			metric_name TEXT,
			value REAL,
			PRIMARY KEY (minute, metric_name)
		) WITHOUT ROWID;
		CREATE TABLE video_calls (
			minute INTEGER PRIMARY KEY,
			in_call INTEGER,
			camera_active INTEGER,
			microphone_active INTEGER,
			app TEXT
		);
	`)
	if err != nil {
		t.Fatalf("init peer db %s: %v", path, err)
	}

	if keystrokes > 0 {
		if _, err := db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'p', ?)`, minute, keystrokes); err != nil {
			t.Fatalf("insert peer keystrokes: %v", err)
		}
	}
	if inCall {
		if _, err := db.Exec(
			`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, ?, ?, ?, ?)`,
			minute, boolToInt(inCall), boolToInt(cam), boolToInt(mic), app,
		); err != nil {
			t.Fatalf("insert peer video_call: %v", err)
		}
	}
}

func addPeerCallMinute(t *testing.T, path string, minute int64, inCall, cam, mic bool, app string) {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open peer db %s: %v", path, err)
	}
	defer db.Close()

	if _, err := db.Exec(
		`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, ?, ?, ?, ?)`,
		minute, boolToInt(inCall), boolToInt(cam), boolToInt(mic), app,
	); err != nil {
		t.Fatalf("insert extra peer video_call: %v", err)
	}
}

func readPromCounter(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	nextMetric:
		for _, m := range mf.GetMetric() {
			if len(labels) != len(m.GetLabel()) {
				continue
			}
			for _, lp := range m.GetLabel() {
				if v, ok := labels[lp.GetName()]; !ok || v != lp.GetValue() {
					continue nextMetric
				}
			}
			if m.GetCounter() != nil {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func readPromGauge(t *testing.T, name string) float64 {
	t.Helper()

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("prometheus gauge %q not found", name)
	return 0
}

func assertNoKeyLabelOnKeystrokesMetric(t *testing.T) {
	t.Helper()

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "busygraph_keystrokes_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "key" {
					t.Fatalf("busygraph_keystrokes_total leaked key label %q=%q", lp.GetName(), lp.GetValue())
				}
			}
		}
	}
}

func persistedKeystrokeCount(t *testing.T, tr *Tracker) int {
	t.Helper()

	tr.dbMu.Lock()
	defer tr.dbMu.Unlock()

	var count int
	if err := tr.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM keystrokes`).Scan(&count); err != nil {
		t.Fatalf("query persisted keystrokes: %v", err)
	}
	return count
}

func persistedKeystrokeCountsByKey(t *testing.T, tr *Tracker) map[string]int {
	t.Helper()

	tr.dbMu.Lock()
	defer tr.dbMu.Unlock()

	rows, err := tr.db.Query(`SELECT key_char, count FROM keystrokes ORDER BY key_char`)
	if err != nil {
		t.Fatalf("query persisted keystrokes by key: %v", err)
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			t.Fatalf("scan persisted keystrokes by key: %v", err)
		}
		counts[key] = count
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read persisted keystrokes by key: %v", err)
	}
	return counts
}

func TestPrintableCharsPerBackspaceAndKeyCategorization(t *testing.T) {
	tr := newTestTracker(t)

	// Empty state must return non-nil slices and zero CharsPerBackspace.
	empty := tr.GetStats("24h")
	if empty.TopKeys == nil || empty.TopCharKeys == nil || empty.TopSpecialKeys == nil {
		t.Fatalf("expected non-nil top key slices on empty tracker, got %+v", empty)
	}
	if empty.Typing.PrintableChars != 0 || empty.Typing.Backspaces != 0 || empty.Typing.CharsPerBackspace != 0 {
		t.Fatalf("empty typing stats = %+v, want all 0", empty.Typing)
	}

	tr.invalidateCaches()
	nowMin := time.Now().Add(-5 * time.Minute).Truncate(time.Minute).Unix()

	// Seed 12 char keys (including literal '[' and ']') and 12 special keys.
	seeded := []struct {
		key   string
		count int
	}{
		// Printable non-bracketed character keys (sum = 100)
		{"e", 30},
		{"a", 20},
		{"t", 12},
		{"o", 9},
		{"i", 7},
		{"n", 6},
		{"s", 5},
		{"1", 4},
		{"-", 3},
		{"[", 2}, // literal left bracket from KEY_LEFTBRACE
		{"]", 1}, // literal right bracket from KEY_RIGHTBRACE
		{".", 1}, // 12th char key (excluded from top 10)

		// Printable whitespace/editing keys (sum = 35; total printable = 135)
		{"[SPACE]", 22},
		{"[ENTER]", 6},
		{"[TAB]", 4},
		{" ", 3},

		// Backspace (excluded from PrintableChars)
		{"[BACKSPACE]", 15},

		// Non-printing bracketed modifiers / navigation / function keys (sum = 46; excluded from PrintableChars)
		{"[SHIFT]", 14},
		{"[CTRL]", 10},
		{"[ALT]", 5},
		{"[META]", 4},
		{"[SUPER]", 3},
		{"[CMD]", 3},
		{"[CAPS_LOCK]", 2},
		{"[ESC]", 2},
		{"[UP]", 1},
		{"[F1]", 1},
		{"[DELETE]", 1},
	}

	tr.dbMu.Lock()
	for _, item := range seeded {
		if _, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, ?, ?)`, nowMin, item.key, item.count); err != nil {
			tr.dbMu.Unlock()
			t.Fatalf("insert keystroke %q: %v", item.key, err)
		}
	}
	tr.dbMu.Unlock()

	stats := tr.GetStats("24h")
	if stats.Total != 196 {
		t.Fatalf("Total = %d, want 196", stats.Total)
	}
	if stats.Typing.PrintableChars != 135 {
		t.Fatalf("PrintableChars = %d, want 135", stats.Typing.PrintableChars)
	}
	if stats.Typing.Backspaces != 15 {
		t.Fatalf("Backspaces = %d, want 15", stats.Typing.Backspaces)
	}
	if math.Abs(stats.Typing.CharsPerBackspace-9.0) > 1e-9 {
		t.Fatalf("CharsPerBackspace = %v, want 9.0 (135 / 15)", stats.Typing.CharsPerBackspace)
	}

	if len(stats.TopKeys) != 10 {
		t.Fatalf("len(TopKeys) = %d, want 10", len(stats.TopKeys))
	}
	if len(stats.TopCharKeys) != 10 {
		t.Fatalf("len(TopCharKeys) = %d, want 10", len(stats.TopCharKeys))
	}
	for _, kc := range stats.TopCharKeys {
		if kc.Key == " " || (len(kc.Key) >= 2 && strings.HasPrefix(kc.Key, "[") && strings.HasSuffix(kc.Key, "]")) {
			t.Fatalf("TopCharKeys unexpectedly contained special key %q", kc.Key)
		}
	}
	// Literal '[' (count 2) must appear in TopCharKeys!
	foundLeftBracket := false
	for _, kc := range stats.TopCharKeys {
		if kc.Key == "[" {
			foundLeftBracket = true
		}
	}
	if !foundLeftBracket {
		t.Fatalf("TopCharKeys %+v missing literal '[' key", stats.TopCharKeys)
	}

	if len(stats.TopSpecialKeys) != 10 {
		t.Fatalf("len(TopSpecialKeys) = %d, want 10", len(stats.TopSpecialKeys))
	}
	for _, kc := range stats.TopSpecialKeys {
		if kc.Key != " " && !(len(kc.Key) >= 2 && strings.HasPrefix(kc.Key, "[") && strings.HasSuffix(kc.Key, "]")) {
			t.Fatalf("TopSpecialKeys unexpectedly contained printable char key %q", kc.Key)
		}
	}
	if stats.TopSpecialKeys[0].Key != "[SPACE]" || stats.TopSpecialKeys[1].Key != "[BACKSPACE]" || stats.TopSpecialKeys[2].Key != "[SHIFT]" {
		t.Fatalf("unexpected TopSpecialKeys top 3: %+v", stats.TopSpecialKeys[:3])
	}
}

func TestActiveKPMBucketMetadataAndMouseInclusiveBusiestInsights(t *testing.T) {
	tr := newTestTracker(t)

	// Verify HistoryBucketSeconds across all 5 ranges.
	for _, tc := range []struct {
		rng  string
		want int
	}{
		{"1h", 60},
		{"24h", 60},
		{"7d", 3600},
		{"30d", 3600},
		{"1y", 86400},
	} {
		s := tr.GetStats(tc.rng)
		if s.HistoryBucketSeconds != tc.want {
			t.Fatalf("GetStats(%q).HistoryBucketSeconds = %d, want %d", tc.rng, s.HistoryBucketSeconds, tc.want)
		}
	}

	// 1. Mouse-only activity (no keystrokes, no calls) MUST populate BusiestHour, BusiestDay, and ActiveMinutes.
	tr.invalidateCaches()
	mouseTime := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	if mouseTime.Minute() >= 57 {
		mouseTime = mouseTime.Add(-5 * time.Minute)
	}
	mm1 := mouseTime.Unix()
	mm2 := mouseTime.Add(time.Minute).Unix()
	mm3 := mouseTime.Add(2 * time.Minute).Unix()

	tr.dbMu.Lock()
	_, err := tr.db.Exec(
		`INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', 120), (?, 'scroll', 40), (?, 'clicks_left', 2)`,
		mm1, mm2, mm3,
	)
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert mouse-only rows: %v", err)
	}

	mouseOnlyStats := tr.GetStats("24h")
	if mouseOnlyStats.ActiveMinutes != 3 {
		t.Fatalf("mouse-only ActiveMinutes = %d, want 3", mouseOnlyStats.ActiveMinutes)
	}
	if mouseOnlyStats.BusiestHour != mouseTime.Hour() {
		t.Fatalf("mouse-only BusiestHour = %d, want %d", mouseOnlyStats.BusiestHour, mouseTime.Hour())
	}
	if mouseOnlyStats.BusiestDay != int(mouseTime.Weekday()) {
		t.Fatalf("mouse-only BusiestDay = %d, want %d", mouseOnlyStats.BusiestDay, int(mouseTime.Weekday()))
	}
	if mouseOnlyStats.KPM.ActiveMinutes != 0 || mouseOnlyStats.KPM.ActiveAvg != 0 {
		t.Fatalf("mouse-only KPM = %+v, want ActiveMinutes=0 ActiveAvg=0", mouseOnlyStats.KPM)
	}

	// 2. Add overlapping keystrokes and video calls in another hour with more active minutes (5 > 3).
	tr.invalidateCaches()
	peakTime := time.Now().Add(-1 * time.Hour).Truncate(time.Minute)
	if peakTime.Hour() == mouseTime.Hour() {
		peakTime = time.Now().Add(-2 * time.Hour).Truncate(time.Minute)
	}
	if peakTime.Minute() >= 54 {
		peakTime = peakTime.Add(-10 * time.Minute)
	}
	p1 := peakTime.Unix()
	p2 := peakTime.Add(1 * time.Minute).Unix()
	p3 := peakTime.Add(2 * time.Minute).Unix()
	p4 := peakTime.Add(3 * time.Minute).Unix()
	p5 := peakTime.Add(4 * time.Minute).Unix()
	pInactive := peakTime.Add(5 * time.Minute).Unix()

	tr.dbMu.Lock()
	// p1: 40 keys + mouse + call; p2: 20 keys; p3: call only; p4: call only; p5: mouse only; pInactive: in_call=0
	_, err = tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 30), (?, 'b', 10), (?, 'c', 20)`, p1, p1, p2)
	if err == nil {
		_, err = tr.db.Exec(`INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', 50), (?, 'distance', 80)`, p1, p5)
	}
	if err == nil {
		_, err = tr.db.Exec(
			`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Zoom'), (?, 1, 0, 1, 'Zoom'), (?, 1, 0, 1, 'Zoom'), (?, 0, 0, 0, '')`,
			p1, p3, p4, pInactive,
		)
	}
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert combined activity rows: %v", err)
	}

	combined := tr.GetStats("24h")
	if combined.KPM.ActiveMinutes != 2 {
		t.Fatalf("KPM.ActiveMinutes = %d, want 2", combined.KPM.ActiveMinutes)
	}
	if combined.KPM.Max != 40 {
		t.Fatalf("KPM.Max = %d, want 40", combined.KPM.Max)
	}
	if math.Abs(combined.KPM.ActiveAvg-30.0) > 1e-9 {
		t.Fatalf("KPM.ActiveAvg = %v, want 30.0 (60 / 2)", combined.KPM.ActiveAvg)
	}
	if combined.ActiveMinutes != 8 { // 3 mouseTime + 5 peakTime (p1..p5 deduplicated)
		t.Fatalf("ActiveMinutes = %d, want 8", combined.ActiveMinutes)
	}
	if combined.CallMinutes != 3 {
		t.Fatalf("CallMinutes = %d, want 3", combined.CallMinutes)
	}
	if combined.BusiestHour != peakTime.Hour() {
		t.Fatalf("BusiestHour = %d, want %d", combined.BusiestHour, peakTime.Hour())
	}
}

func TestMouseTimeSeriesHeatmapDetailsAndVideoCallBucketMinutes(t *testing.T) {
	tr := newTestTracker(t)

	now := time.Now().Truncate(time.Minute)
	m1 := now.Add(-10 * time.Minute).Unix()
	m2 := now.Add(-5 * time.Minute).Unix()
	threeHoursAgo := now.Add(-3 * time.Hour).Unix()
	threeDaysAgo := now.AddDate(0, 0, -3).Unix()

	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 15)`, m1)
	if err == nil {
		_, err = tr.db.Exec(`
			INSERT INTO mouse_metrics (minute, metric_name, value) VALUES
				(?, 'distance', 123.6),
				(?, 'clicks_left', 3),
				(?, 'clicks_right', 2),
				(?, 'distance', 50.2),
				(?, 'clicks_right', 1)
		`, m1, m1, m1, m2, m2)
	}
	if err == nil {
		_, err = tr.db.Exec(`
			INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES
				(?, 1, 1, 1, 'Zoom'),
				(?, 1, 0, 1, 'Slack'),
				(?, 1, 1, 1, 'Brave')
		`, m1, threeHoursAgo, threeDaysAgo)
	}
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("seed metrics: %v", err)
	}

	// 1. Verify Mouse.History and Mouse.ClicksHistory align to Stats.History across all ranges.
	for _, rng := range []string{"1h", "24h", "7d", "30d", "1y"} {
		tr.invalidateCaches()
		s := tr.GetStats(rng)
		if len(s.History) == 0 {
			t.Fatalf("GetStats(%q) History empty", rng)
		}
		if len(s.Mouse.History) != len(s.History) || len(s.Mouse.ClicksHistory) != len(s.History) {
			t.Fatalf("GetStats(%q) history len mismatch: keys=%d mouseDist=%d mouseClicks=%d",
				rng, len(s.History), len(s.Mouse.History), len(s.Mouse.ClicksHistory))
		}
		for i := range s.History {
			if s.Mouse.History[i].Time != s.History[i].Time || s.Mouse.ClicksHistory[i].Time != s.History[i].Time {
				t.Fatalf("GetStats(%q) bucket[%d] timestamp mismatch: key=%d dist=%d clicks=%d",
					rng, i, s.History[i].Time, s.Mouse.History[i].Time, s.Mouse.ClicksHistory[i].Time)
			}
		}
		if rng == "1h" {
			distByTS := make(map[int64]int)
			clicksByTS := make(map[int64]int)
			for i, pt := range s.Mouse.History {
				distByTS[pt.Time] = pt.Count
				clicksByTS[pt.Time] = s.Mouse.ClicksHistory[i].Count
			}
			if distByTS[m1] != 124 || distByTS[m2] != 50 {
				t.Fatalf("1h mouse distance buckets: m1=%d (want 124), m2=%d (want 50)", distByTS[m1], distByTS[m2])
			}
			if clicksByTS[m1] != 5 || clicksByTS[m2] != 1 {
				t.Fatalf("1h mouse clicks buckets: m1=%d (want 5), m2=%d (want 1)", clicksByTS[m1], clicksByTS[m2])
			}
		}
	}

	// 2. Verify HeatmapPoint Keys, MousePx, Value, and App.
	hm := tr.GetHeatmap()
	if len(hm) != 2 {
		t.Fatalf("GetHeatmap len = %d, want 2; got %+v", len(hm), hm)
	}
	if hm[0].Timestamp != m1 || hm[0].Keys != 15 || hm[0].MousePx != 123.6 || math.Abs(hm[0].Value-(15+1.236)) > 1e-6 || hm[0].App != "" {
		t.Fatalf("hm[0] = %+v, want ts=%d Keys=15 MousePx=123.6 Value=16.236", hm[0], m1)
	}
	if hm[1].Timestamp != m2 || hm[1].Keys != 0 || hm[1].MousePx != 50.2 || math.Abs(hm[1].Value-0.502) > 1e-6 {
		t.Fatalf("hm[1] = %+v, want ts=%d Keys=0 MousePx=50.2 Value=0.502", hm[1], m2)
	}

	vcHM := tr.GetVideoCallHeatmap()
	if len(vcHM) != 3 {
		t.Fatalf("GetVideoCallHeatmap len = %d, want 3; got %+v", len(vcHM), vcHM)
	}
	if vcHM[0].App != "Brave" || vcHM[1].App != "Slack" || vcHM[2].App != "Zoom" {
		t.Fatalf("GetVideoCallHeatmap apps = [%q, %q, %q], want [Brave, Slack, Zoom]", vcHM[0].App, vcHM[1].App, vcHM[2].App)
	}

	// 3. Verify VideoCallStats.BucketMinutes & BucketSeconds across all ranges.
	for _, tc := range []struct {
		rng       string
		wantStep  int
		wantTotal int
	}{
		{"1h", 60, 1},
		{"24h", 3600, 2},
		{"7d", 86400, 3},
		{"30d", 86400, 3},
		{"1y", 86400, 3},
	} {
		tr.invalidateCaches()
		vc := tr.GetVideoCallStats(tc.rng)
		if vc.BucketSeconds != tc.wantStep {
			t.Fatalf("GetVideoCallStats(%q).BucketSeconds = %d, want %d", tc.rng, vc.BucketSeconds, tc.wantStep)
		}
		if vc.TotalMinutes != tc.wantTotal {
			t.Fatalf("GetVideoCallStats(%q).TotalMinutes = %d, want %d", tc.rng, vc.TotalMinutes, tc.wantTotal)
		}
		if len(vc.BucketMinutes) == 0 {
			t.Fatalf("GetVideoCallStats(%q).BucketMinutes empty", tc.rng)
		}

		sumBuckets := 0
		hasZero := false
		for i, b := range vc.BucketMinutes {
			sumBuckets += b.Count
			if b.Count == 0 {
				hasZero = true
			}
			if i > 0 {
				if tc.wantStep == 86400 {
					prevLocal := time.Unix(vc.BucketMinutes[i-1].Time, 0).In(time.Local)
					wantNext := time.Date(prevLocal.Year(), prevLocal.Month(), prevLocal.Day()+1, 0, 0, 0, 0, time.Local).Unix()
					if b.Time != wantNext {
						t.Fatalf("GetVideoCallStats(%q) day bucket[%d] = %d, want %d", tc.rng, i, b.Time, wantNext)
					}
				} else if b.Time-vc.BucketMinutes[i-1].Time != int64(tc.wantStep) {
					t.Fatalf("GetVideoCallStats(%q) step at %d = %d, want %d",
						tc.rng, i, b.Time-vc.BucketMinutes[i-1].Time, tc.wantStep)
				}
			}
		}
		if sumBuckets != vc.TotalMinutes {
			t.Fatalf("GetVideoCallStats(%q) BucketMinutes sum = %d, want TotalMinutes=%d", tc.rng, sumBuckets, vc.TotalMinutes)
		}
		if !hasZero {
			t.Fatalf("GetVideoCallStats(%q) expected zero-filled idle buckets in BucketMinutes", tc.rng)
		}
	}
}

func TestMultiMachineFederationFilteringFallbackAndSQLSafety(t *testing.T) {
	tr := newTestTracker(t)

	nowMin := time.Now().Add(-10 * time.Minute).Truncate(time.Minute).Unix()
	peerMin := nowMin - 60

	// Local machine data
	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'l', 10), (?, '[BACKSPACE]', 2)`, nowMin, nowMin)
	if err == nil {
		_, err = tr.db.Exec(`INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', 100), (?, 'clicks_left', 3)`, nowMin, nowMin)
	}
	if err == nil {
		_, err = tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Zoom')`, nowMin)
	}
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("seed local db: %v", err)
	}

	// Peer 1: alpha-box.db
	peerAlpha := filepath.Join(tr.dataDir, "alpha-box.db")
	createPeerDB(t, peerAlpha, nowMin, 25, true, false, true, "Zoom")
	// Peer 2: zeta_laptop.db
	peerZeta := filepath.Join(tr.dataDir, "zeta_laptop.db")
	createPeerDB(t, peerZeta, peerMin, 40, true, true, true, "Brave")

	tr.refreshAttached()

	wantMachines := []string{"alpha-box", tr.hostname, "zeta_laptop"}
	slices.Sort(wantMachines)

	allStats := tr.GetStats("24h")
	if allStats.LocalMachine != tr.hostname {
		t.Fatalf("LocalMachine = %q, want %q", allStats.LocalMachine, tr.hostname)
	}
	if !reflect.DeepEqual(allStats.Machines, wantMachines) {
		t.Fatalf("Machines = %v, want %v", allStats.Machines, wantMachines)
	}
	if allStats.SelectedMachine != "all" || allStats.Total != 77 { // 12 + 25 + 40
		t.Fatalf("allStats = selected:%q total:%d, want all / 77", allStats.SelectedMachine, allStats.Total)
	}

	// Filter by local machine
	localStats := tr.GetStatsForMachine("24h", tr.hostname)
	if localStats.SelectedMachine != tr.hostname || localStats.Total != 12 || localStats.Mouse.Distance != 100 || localStats.CallMinutes != 1 {
		t.Fatalf("localStats = %+v, want Selected=%q Total=12 Dist=100 CallMinutes=1", localStats, tr.hostname)
	}

	// Filter by peer 1 (alpha-box)
	alphaStats := tr.GetStatsForMachine("24h", "alpha-box")
	if alphaStats.SelectedMachine != "alpha-box" || alphaStats.Total != 25 || alphaStats.Mouse.Distance != 0 || alphaStats.CallMinutes != 1 {
		t.Fatalf("alphaStats = %+v, want Selected=alpha-box Total=25 Dist=0 CallMinutes=1", alphaStats)
	}

	// Filter by peer 2 (zeta_laptop) across all 4 machine-aware methods
	zetaStats := tr.GetStatsForMachine("24h", "zeta_laptop")
	if zetaStats.SelectedMachine != "zeta_laptop" || zetaStats.Total != 40 || zetaStats.CallMinutes != 1 {
		t.Fatalf("zetaStats = %+v, want Selected=zeta_laptop Total=40 CallMinutes=1", zetaStats)
	}
	zetaHM := tr.GetHeatmapForMachine("zeta_laptop")
	if len(zetaHM) != 1 || zetaHM[0].Keys != 40 || zetaHM[0].Timestamp != peerMin {
		t.Fatalf("zetaHM = %+v, want 1 point at %d with Keys=40", zetaHM, peerMin)
	}
	zetaVC := tr.GetVideoCallStatsForMachine("24h", "zeta_laptop")
	if zetaVC.TotalMinutes != 1 || len(zetaVC.AppBreakdown) != 1 || zetaVC.AppBreakdown[0].App != "Brave" {
		t.Fatalf("zetaVC = %+v, want TotalMinutes=1 App=Brave", zetaVC)
	}
	zetaVCHM := tr.GetVideoCallHeatmapForMachine("zeta_laptop")
	if len(zetaVCHM) != 1 || zetaVCHM[0].App != "Brave" {
		t.Fatalf("zetaVCHM = %+v, want 1 point with App=Brave", zetaVCHM)
	}

	// Unknown and untrusted SQL-injection-like machine parameters MUST fall back to "all" without growing cache unboundedly.
	tr.invalidateCaches()
	for _, untrusted := range []string{
		"",
		"all",
		"nonexistent",
		"main",
		"busygraph",
		"alpha-box.db",
		"'; DROP TABLE keystrokes; --",
		"main.keystrokes UNION SELECT 1,2,3--",
	} {
		s := tr.GetStatsForMachine("24h", untrusted)
		if s.SelectedMachine != "all" || s.Total != 77 {
			t.Fatalf("GetStatsForMachine(%q) = selected:%q total:%d, want all / 77", untrusted, s.SelectedMachine, s.Total)
		}
		_ = tr.GetVideoCallStatsForMachine("24h", untrusted)
		_ = tr.GetHeatmapForMachine(untrusted)
		_ = tr.GetVideoCallHeatmapForMachine(untrusted)
	}
	if got := tr.statsCache.size(); got != 1 {
		t.Fatalf("statsCache size after untrusted machine values = %d, want 1", got)
	}
	if got := tr.vcStatsCache.size(); got != 1 {
		t.Fatalf("vcStatsCache size after untrusted machine values = %d, want 1", got)
	}
}

func TestContextCancellationAndRefCountedSingleflight(t *testing.T) {
	tr := newTestTracker(t)

	nowMin := time.Now().Add(-5 * time.Minute).Truncate(time.Minute).Unix()
	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'a', 42)`, nowMin)
	if err == nil {
		_, err = tr.db.Exec(`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Zoom')`, nowMin)
	}
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	tr.invalidateCaches()

	// 1. Pre-canceled context returns valid empty non-nil structs and never populates caches.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	stCanceled := tr.GetStatsContext(canceledCtx, "7d", "all", true)
	if stCanceled.Total != 0 || stCanceled.TopKeys == nil || stCanceled.History == nil || stCanceled.Calendar == nil || stCanceled.Machines == nil {
		t.Fatalf("unexpected pre-canceled stats: %+v", stCanceled)
	}
	vcCanceled := tr.GetVideoCallStatsContext(canceledCtx, "7d", "all")
	if vcCanceled.TotalMinutes != 0 || vcCanceled.AppBreakdown == nil || vcCanceled.DailyMinutes == nil || vcCanceled.BucketMinutes == nil {
		t.Fatalf("unexpected pre-canceled vcStats: %+v", vcCanceled)
	}
	hmCanceled := tr.GetHeatmapContext(canceledCtx, "all")
	if hmCanceled == nil || len(hmCanceled) != 0 {
		t.Fatalf("unexpected pre-canceled heatmap: %#v", hmCanceled)
	}
	vcHMCanceled := tr.GetVideoCallHeatmapContext(canceledCtx, "all")
	if vcHMCanceled == nil || len(vcHMCanceled) != 0 {
		t.Fatalf("unexpected pre-canceled vc heatmap: %#v", vcHMCanceled)
	}
	if tr.statsCache.size() != 0 || tr.vcStatsCache.size() != 0 || tr.calendarCache.size() != 0 || tr.heatmapCache.size() != 0 {
		t.Fatalf("pre-canceled calls poisoned caches: stats=%d vc=%d cal=%d hm=%d",
			tr.statsCache.size(), tr.vcStatsCache.size(), tr.calendarCache.size(), tr.heatmapCache.size())
	}

	// 2. Ref-counted in-flight cancellation: when ALL waiters (2 -> 1 -> 0) cancel while
	// blocked on dbMu, both callers unblock promptly and cache remains unpoisoned.
	tr.dbMu.Lock()
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())

	done1 := make(chan Stats, 1)
	done2 := make(chan Stats, 1)
	go func() { done1 <- tr.GetStatsContext(ctx1, "7d", "all", true) }()
	go func() { done2 <- tr.GetStatsContext(ctx2, "7d", "all", true) }()

	// Wait briefly so both callers enter singleflight inflight map.
	time.Sleep(15 * time.Millisecond)

	cancel1()
	select {
	case s1 := <-done1:
		if s1.Total != 0 {
			tr.dbMu.Unlock()
			t.Fatalf("canceled waiter 1 got Total=%d, want 0", s1.Total)
		}
	case <-time.After(500 * time.Millisecond):
		tr.dbMu.Unlock()
		t.Fatal("waiter 1 did not return promptly on context cancel")
	}

	// Waiter 2 must still be waiting while its context is active and dbMu is held.
	select {
	case s2 := <-done2:
		tr.dbMu.Unlock()
		t.Fatalf("waiter 2 returned prematurely (%+v) when only waiter 1 canceled", s2)
	case <-time.After(15 * time.Millisecond):
	}

	// Now cancel waiter 2 -> active waiters reaches 0 -> underlying computation cancels.
	cancel2()
	select {
	case s2 := <-done2:
		if s2.Total != 0 {
			tr.dbMu.Unlock()
			t.Fatalf("canceled waiter 2 got Total=%d, want 0", s2.Total)
		}
	case <-time.After(500 * time.Millisecond):
		tr.dbMu.Unlock()
		t.Fatal("waiter 2 did not return promptly on context cancel")
	}
	tr.dbMu.Unlock()

	// Give background goroutine a brief moment to settle cleanup and confirm cache is clean.
	time.Sleep(10 * time.Millisecond)
	if got := tr.statsCache.size(); got != 0 {
		t.Fatalf("statsCache size after all-waiter cancel = %d, want 0", got)
	}

	// Subsequent live request succeeds with full data.
	live7d := tr.GetStatsContext(context.Background(), "7d", "all", true)
	if live7d.Total != 42 {
		t.Fatalf("live 7d Total after prior cancellation = %d, want 42", live7d.Total)
	}

	// 3. Partial waiter cancellation (2 -> 1, then dbMu unlocks): surviving waiter gets full data and caches it.
	tr.dbMu.Lock()
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()

	doneA := make(chan Stats, 1)
	doneB := make(chan Stats, 1)
	go func() { doneA <- tr.GetStatsContext(ctxA, "30d", "all", true) }()
	go func() { doneB <- tr.GetStatsContext(ctxB, "30d", "all", true) }()

	time.Sleep(15 * time.Millisecond)
	cancelA()
	<-doneA
	tr.dbMu.Unlock()

	select {
	case resB := <-doneB:
		if resB.Total != 42 {
			t.Fatalf("surviving waiter B Total = %d, want 42", resB.Total)
		}
	case <-time.After(time.Second):
		t.Fatal("surviving waiter B timed out after dbMu unlock")
	}
}

func TestIncludeCalendarToggleAndSmartFlush(t *testing.T) {
	tr := newTestTracker(t)

	nowMin := time.Now().Add(-10 * time.Minute).Truncate(time.Minute).Unix()
	tr.dbMu.Lock()
	_, err := tr.db.Exec(`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'k', 19)`, nowMin)
	tr.dbMu.Unlock()
	if err != nil {
		t.Fatalf("insert keystrokes: %v", err)
	}
	tr.invalidateCaches()

	// 1. includeCalendar=false skips calendar computation and returns empty non-nil slice.
	noCal := tr.GetStatsContext(context.Background(), "7d", "all", false)
	if noCal.Total != 19 {
		t.Fatalf("noCal.Total = %d, want 19", noCal.Total)
	}
	if noCal.Calendar == nil || len(noCal.Calendar) != 0 {
		t.Fatalf("noCal.Calendar = %#v, want empty non-nil slice", noCal.Calendar)
	}
	if got := tr.calendarCache.size(); got != 0 {
		t.Fatalf("calendarCache size after includeCalendar=false = %d, want 0", got)
	}

	// 2. Subsequent includeCalendar=true for the SAME range ("7d") hits statsCache AND still populates Calendar!
	withCal := tr.GetStatsContext(context.Background(), "7d", "all", true)
	if withCal.Total != 19 {
		t.Fatalf("withCal.Total = %d, want 19", withCal.Total)
	}
	if len(withCal.Calendar) != 1 || withCal.Calendar[0].Count != 19 {
		t.Fatalf("withCal.Calendar = %+v, want 1 day with Count=19", withCal.Calendar)
	}

	// 3. Smart Flush: when pending input buffer is empty and cache is warm, read path does NOT acquire dbMu.
	tr.dbMu.Lock()
	fastDone := make(chan Stats, 1)
	go func() {
		fastDone <- tr.GetStatsContext(context.Background(), "7d", "all", false)
	}()
	select {
	case s := <-fastDone:
		if s.Total != 19 {
			tr.dbMu.Unlock()
			t.Fatalf("warm cached read Total = %d, want 19", s.Total)
		}
	case <-time.After(250 * time.Millisecond):
		tr.dbMu.Unlock()
		t.Fatal("warm cached read blocked on dbMu despite empty pending input buffer")
	}
	tr.dbMu.Unlock()
}

func TestExactParityAcrossAllRangesMachinesAndDirectSQL(t *testing.T) {
	tr := newTestTracker(t)

	// Avoid minute boundary rollover mid-assertion.
	if time.Now().Second() >= 57 {
		time.Sleep(4 * time.Second)
	}

	now := time.Now().Truncate(time.Minute)
	offsets := []time.Duration{
		-5 * time.Minute,
		-52 * time.Minute, // inside partial boundary hour of 1h
		-3*time.Hour - 17*time.Minute,
		-23*time.Hour - 45*time.Minute, // inside partial boundary hour of 24h
		-3 * 24 * time.Hour,
		-7*24*time.Hour + 20*time.Minute, // inside partial boundary hour of 7d
		-18 * 24 * time.Hour,
		-30*24*time.Hour + 25*time.Minute, // inside partial boundary hour of 30d
		-180 * 24 * time.Hour,
		-364 * 24 * time.Hour,
	}

	tr.dbMu.Lock()
	for i, off := range offsets {
		ts := now.Add(off).Unix()
		if _, err := tr.db.Exec(
			`INSERT INTO keystrokes (minute, key_char, count) VALUES (?, 'e', ?), (?, '[SPACE]', ?), (?, '[BACKSPACE]', ?), (?, '[SHIFT]', ?), (?, '[', 1)`,
			ts, 10+i, ts, 4+(i%3), ts, 1+(i%2), ts, 2, ts,
		); err != nil {
			tr.dbMu.Unlock()
			t.Fatalf("seed main keystrokes: %v", err)
		}
		if _, err := tr.db.Exec(
			`INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', ?), (?, 'clicks_left', ?), (?, 'scroll', ?)`,
			ts, 45.4+float64(i)*3.3, ts, float64(1+(i%4)), ts, float64(10*(i%3)),
		); err != nil {
			tr.dbMu.Unlock()
			t.Fatalf("seed main mouse: %v", err)
		}
		if i%2 == 0 {
			if _, err := tr.db.Exec(
				`INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, ?, 1, 'Zoom')`,
				ts, i%4/2,
			); err != nil {
				tr.dbMu.Unlock()
				t.Fatalf("seed main calls: %v", err)
			}
		}
	}
	tr.dbMu.Unlock()

	// Create 2 peer DBs with overlapping and distinct minutes.
	peerAlphaPath := filepath.Join(tr.dataDir, "peer-alpha.db")
	peerBetaPath := filepath.Join(tr.dataDir, "peer-beta.db")
	createPeerDB(t, peerAlphaPath, now.Add(-5*time.Minute).Unix(), 17, true, true, true, "Slack")
	createPeerDB(t, peerBetaPath, now.Add(-5*time.Minute).Unix(), 23, true, false, true, "Zoom")

	// Add multi-range rows to peer-alpha and peer-beta.
	dbAlpha, err := sql.Open("sqlite", peerAlphaPath)
	if err != nil {
		t.Fatalf("open peer-alpha: %v", err)
	}
	for i, off := range offsets {
		ts := now.Add(off).Add(-time.Minute).Unix()
		_, _ = dbAlpha.Exec(`INSERT OR REPLACE INTO keystrokes (minute, key_char, count) VALUES (?, 'a', ?), (?, '[ENTER]', ?)`, ts, 8+i, ts, 2)
		_, _ = dbAlpha.Exec(`INSERT OR REPLACE INTO mouse_metrics (minute, metric_name, value) VALUES (?, 'distance', ?), (?, 'clicks_right', 2)`, ts, 33.4+float64(i))
		if i%3 == 0 {
			_, _ = dbAlpha.Exec(`INSERT OR REPLACE INTO video_calls (minute, in_call, camera_active, microphone_active, app) VALUES (?, 1, 1, 1, 'Meet')`, ts)
		}
	}
	_ = dbAlpha.Close()

	tr.refreshAttached()

	// Also exercise live buffered Increment / Mouse / Flush / TrackVideoCall on top of synced rollup,
	// PLUS an external write to peer-beta AFTER refreshAttached() to verify watermark auto-reload!
	tr.Increment("z")
	tr.Increment("[BACKSPACE]")
	tr.TrackMouseClick("left")
	tr.TrackMouseDelta(3, 4)
	tr.Flush()
	tr.TrackVideoCall(true, true, true, "Teams")

	addPeerCallMinute(t, peerBetaPath, now.Add(-200*24*time.Hour).Unix(), true, true, false, "Webex")

	machines := []string{"all", tr.hostname, "peer-alpha", "peer-beta"}
	ranges := []string{"1h", "24h", "7d", "30d", "1y"}

	for _, m := range machines {
		for _, rng := range ranges {
			tr.invalidateCaches()
			got := tr.GetStatsForMachine(rng, m)
			want := referenceSQLStats(t, tr, rng, m)

			if got.Total != want.Total ||
				got.ActiveMinutes != want.ActiveMinutes ||
				got.CallMinutes != want.CallMinutes ||
				got.BusiestHour != want.BusiestHour ||
				got.BusiestDay != want.BusiestDay ||
				got.KPM.Max != want.KPM.Max ||
				got.KPM.ActiveMinutes != want.KPM.ActiveMinutes ||
				math.Abs(got.KPM.ActiveAvg-want.KPM.ActiveAvg) > 1e-6 ||
				math.Abs(got.KPM.Avg-want.KPM.Avg) > 1e-3 ||
				got.Typing != want.Typing ||
				!reflect.DeepEqual(got.TopKeys, want.TopKeys) ||
				!reflect.DeepEqual(got.TopCharKeys, want.TopCharKeys) ||
				!reflect.DeepEqual(got.TopSpecialKeys, want.TopSpecialKeys) ||
				got.Mouse.ClicksLeft != want.Mouse.ClicksLeft ||
				got.Mouse.ClicksRight != want.Mouse.ClicksRight ||
				got.Mouse.Scroll != want.Mouse.Scroll ||
				math.Abs(got.Mouse.Distance-want.Mouse.Distance) > 1e-6 ||
				!reflect.DeepEqual(got.History, want.History) ||
				!reflect.DeepEqual(got.Mouse.History, want.Mouse.History) ||
				!reflect.DeepEqual(got.Mouse.ClicksHistory, want.Mouse.ClicksHistory) ||
				!reflect.DeepEqual(got.Calendar, want.Calendar) {
				t.Fatalf("Stats parity mismatch for range=%s machine=%s:\ngot:  %+v\nwant: %+v", rng, m, got, want)
			}

			gotVC := tr.GetVideoCallStatsForMachine(rng, m)
			wantVC := referenceSQLVideoCallStats(t, tr, rng, m)
			if !reflect.DeepEqual(gotVC, wantVC) {
				t.Fatalf("VideoCallStats parity mismatch for range=%s machine=%s:\ngot:  %+v\nwant: %+v", rng, m, gotVC, wantVC)
			}
		}
	}
}

func referenceSQLStats(t *testing.T, tr *Tracker, timeRange, machine string) Stats {
	t.Helper()
	tr.dbMu.Lock()
	defer tr.dbMu.Unlock()

	ksTable := "all_keystrokes"
	msTable := "all_mouse_metrics"
	vcTable := "all_video_calls"
	effectiveMachine := "all"
	if machine == tr.hostname {
		effectiveMachine = tr.hostname
		ksTable, msTable, vcTable = "main.keystrokes", "main.mouse_metrics", "main.video_calls"
	} else if alias, ok := tr.attached[machine+".db"]; ok {
		effectiveMachine = machine
		ksTable, msTable, vcTable = alias+".keystrokes", alias+".mouse_metrics", alias+".video_calls"
	}

	now := time.Now()
	nowUnix := now.Unix()
	var startTime, groupBySeconds int64
	var points, historyBucketSeconds int
	switch timeRange {
	case "24h":
		startTime, groupBySeconds, points, historyBucketSeconds = now.Add(-24*time.Hour).Unix(), 60, 24*60, 60
	case "7d":
		startTime, groupBySeconds, points, historyBucketSeconds = now.Add(-7*24*time.Hour).Unix(), 3600, 7*24, 3600
	case "30d":
		startTime, groupBySeconds, points, historyBucketSeconds = now.Add(-30*24*time.Hour).Unix(), 3600, 30*24, 3600
	case "1y":
		startTime, historyBucketSeconds = now.AddDate(-1, 0, 0).Unix(), 86400
	default:
		startTime, groupBySeconds, points, historyBucketSeconds = now.Add(-60*time.Minute).Unix(), 60, 60, 60
	}

	stats := Stats{
		LocalMachine:         tr.hostname,
		Machines:             tr.machinesLocked(),
		SelectedMachine:      effectiveMachine,
		HistoryBucketSeconds: historyBucketSeconds,
		TopKeys:              []KeyCount{},
		TopCharKeys:          []KeyCount{},
		TopSpecialKeys:       []KeyCount{},
		History:              []TimePoint{},
		Calendar:             []TimePoint{},
		Mouse:                MouseStats{History: []TimePoint{}, ClicksHistory: []TimePoint{}},
		BusiestHour:          -1,
		BusiestDay:           -1,
	}

	rows, err := tr.db.Query("SELECT key_char, SUM(count) as total FROM "+ksTable+" WHERE minute >= ? GROUP BY key_char ORDER BY total DESC, key_char ASC", startTime)
	if err != nil {
		t.Fatalf("ref top keys: %v", err)
	}
	for rows.Next() {
		var kc KeyCount
		if err := rows.Scan(&kc.Key, &kc.Count); err == nil && kc.Count > 0 {
			stats.Total += kc.Count
			if len(stats.TopKeys) < 10 {
				stats.TopKeys = append(stats.TopKeys, kc)
			}
			if isCharKey(kc.Key) && len(stats.TopCharKeys) < 10 {
				stats.TopCharKeys = append(stats.TopCharKeys, kc)
			} else if isSpecialKey(kc.Key) && len(stats.TopSpecialKeys) < 10 {
				stats.TopSpecialKeys = append(stats.TopSpecialKeys, kc)
			}
			if kc.Key == "[BACKSPACE]" {
				stats.Typing.Backspaces += kc.Count
			}
			if isPrintableKey(kc.Key) {
				stats.Typing.PrintableChars += kc.Count
			}
		}
	}
	rows.Close()
	if stats.Typing.Backspaces > 0 {
		stats.Typing.CharsPerBackspace = float64(stats.Typing.PrintableChars) / float64(stats.Typing.Backspaces)
	}

	historyMap := map[int64]int{}
	mouseDistMap := map[int64]int{}
	mouseClicksMap := map[int64]int{}
	var bucketTimes []int64

	if timeRange == "1y" {
		rH, _ := tr.db.Query("SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, SUM(count) FROM "+ksTable+" WHERE minute >= ? GROUP BY day ORDER BY day ASC", startTime)
		for rH.Next() {
			var d string
			var c int
			_ = rH.Scan(&d, &c)
			if tl, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
				historyMap[tl.Unix()] = c
			}
		}
		rH.Close()

		rM, _ := tr.db.Query("SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, COALESCE(SUM(CASE WHEN metric_name = 'distance' THEN value ELSE 0 END), 0), COALESCE(SUM(CASE WHEN metric_name IN ('clicks_left', 'clicks_right') THEN value ELSE 0 END), 0) FROM "+msTable+" WHERE minute >= ? AND metric_name IN ('distance', 'clicks_left', 'clicks_right') GROUP BY day ORDER BY day ASC", startTime)
		for rM.Next() {
			var d string
			var dv, cv float64
			_ = rM.Scan(&d, &dv, &cv)
			if tl, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
				mouseDistMap[tl.Unix()] = int(math.Round(dv))
				mouseClicksMap[tl.Unix()] = int(math.Round(cv))
			}
		}
		rM.Close()

		todayMid := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		startLoc := time.Unix(startTime, 0).In(time.Local)
		firstMid := time.Date(startLoc.Year(), startLoc.Month(), startLoc.Day(), 0, 0, 0, 0, time.Local)
		for d := firstMid; !d.After(todayMid); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
			bucketTimes = append(bucketTimes, d.Unix())
		}
	} else {
		rH, _ := tr.db.Query("SELECT CAST(minute / ? AS INTEGER) * ? as b, SUM(count) FROM "+ksTable+" WHERE minute >= ? GROUP BY b", groupBySeconds, groupBySeconds, startTime)
		for rH.Next() {
			var ts int64
			var c int
			_ = rH.Scan(&ts, &c)
			historyMap[ts] = c
		}
		rH.Close()

		rM, _ := tr.db.Query("SELECT CAST(minute / ? AS INTEGER) * ? as b, COALESCE(SUM(CASE WHEN metric_name = 'distance' THEN value ELSE 0 END), 0), COALESCE(SUM(CASE WHEN metric_name IN ('clicks_left', 'clicks_right') THEN value ELSE 0 END), 0) FROM "+msTable+" WHERE minute >= ? AND metric_name IN ('distance', 'clicks_left', 'clicks_right') GROUP BY b", groupBySeconds, groupBySeconds, startTime)
		for rM.Next() {
			var ts int64
			var dv, cv float64
			_ = rM.Scan(&ts, &dv, &cv)
			mouseDistMap[ts] = int(math.Round(dv))
			mouseClicksMap[ts] = int(math.Round(cv))
		}
		rM.Close()

		nowBucket := (nowUnix / groupBySeconds) * groupBySeconds
		for i := 0; i < points; i++ {
			ts := nowBucket - int64(i)*groupBySeconds
			if ts < startTime {
				break
			}
			bucketTimes = append(bucketTimes, ts)
		}
		slices.Reverse(bucketTimes)
	}

	for _, ts := range bucketTimes {
		stats.History = append(stats.History, TimePoint{Time: ts, Count: historyMap[ts]})
		stats.Mouse.History = append(stats.Mouse.History, TimePoint{Time: ts, Count: mouseDistMap[ts]})
		stats.Mouse.ClicksHistory = append(stats.Mouse.ClicksHistory, TimePoint{Time: ts, Count: mouseClicksMap[ts]})
	}

	calStart := now.AddDate(0, 0, -365).Unix()
	rCal, _ := tr.db.Query("SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, SUM(count) FROM "+ksTable+" WHERE minute >= ? GROUP BY day ORDER BY day ASC", calStart)
	for rCal.Next() {
		var d string
		var c int
		_ = rCal.Scan(&d, &c)
		if tl, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
			stats.Calendar = append(stats.Calendar, TimePoint{Time: tl.Unix(), Count: c})
		}
	}
	rCal.Close()

	rMs, _ := tr.db.Query("SELECT metric_name, SUM(value) FROM "+msTable+" WHERE minute >= ? GROUP BY metric_name", startTime)
	for rMs.Next() {
		var name string
		var val float64
		_ = rMs.Scan(&name, &val)
		switch name {
		case "clicks_left":
			stats.Mouse.ClicksLeft = int(math.Round(val))
		case "clicks_right":
			stats.Mouse.ClicksRight = int(math.Round(val))
		case "scroll":
			stats.Mouse.Scroll = int(math.Round(val))
		case "distance":
			stats.Mouse.Distance = val
		}
	}
	rMs.Close()

	mins := float64(nowUnix-startTime) / 60.0
	if mins < 1 {
		mins = 1
	}
	stats.KPM.Avg = float64(stats.Total) / mins
	_ = tr.db.QueryRow("SELECT COALESCE(MAX(m), 0), COUNT(*) FROM (SELECT SUM(count) as m FROM "+ksTable+" WHERE minute >= ? GROUP BY minute HAVING SUM(count) > 0)", startTime).Scan(&stats.KPM.Max, &stats.KPM.ActiveMinutes)
	if stats.KPM.ActiveMinutes > 0 {
		stats.KPM.ActiveAvg = float64(stats.Total) / float64(stats.KPM.ActiveMinutes)
	}

	rAct, _ := tr.db.Query(
		"SELECT CAST(strftime('%H', minute, 'unixepoch', 'localtime') AS INTEGER), CAST(strftime('%w', minute, 'unixepoch', 'localtime') AS INTEGER), COUNT(*) FROM ("+
			"SELECT minute FROM "+ksTable+" WHERE minute >= ? AND count > 0 UNION "+
			"SELECT minute FROM "+msTable+" WHERE minute >= ? AND value > 0 UNION "+
			"SELECT minute FROM "+vcTable+" WHERE minute >= ? AND in_call = 1) GROUP BY 1, 2",
		startTime, startTime, startTime,
	)
	var hc [24]int
	var dc [7]int
	for rAct.Next() {
		var h, d, c int
		_ = rAct.Scan(&h, &d, &c)
		hc[h] += c
		dc[d] += c
		stats.ActiveMinutes += c
	}
	rAct.Close()
	if stats.ActiveMinutes > 0 {
		bh, bhc := 0, -1
		for h, c := range hc {
			if c > bhc {
				bh, bhc = h, c
			}
		}
		bd, bdc := 0, -1
		for d, c := range dc {
			if c > bdc {
				bd, bdc = d, c
			}
		}
		stats.BusiestHour = bh
		stats.BusiestDay = bd
	}

	_ = tr.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0) FROM "+vcTable+" WHERE minute >= ?", startTime).Scan(&stats.CallMinutes)
	days := float64(nowUnix-startTime) / 86400.0
	if days < 1 {
		days = 1
	}
	stats.AvgCallMinutesPerDay = float64(stats.CallMinutes) / days
	return stats
}

func referenceSQLVideoCallStats(t *testing.T, tr *Tracker, timeRange, machine string) VideoCallStats {
	t.Helper()
	tr.dbMu.Lock()
	defer tr.dbMu.Unlock()

	vcTable := "all_video_calls"
	if machine == tr.hostname {
		vcTable = "main.video_calls"
	} else if alias, ok := tr.attached[machine+".db"]; ok {
		vcTable = alias + ".video_calls"
	}

	now := time.Now()
	nowUnix := now.Unix()
	var startTime int64
	var bucketSeconds int
	switch timeRange {
	case "1h":
		startTime, bucketSeconds = now.Add(-60*time.Minute).Unix(), 60
	case "7d":
		startTime, bucketSeconds = now.Add(-7*24*time.Hour).Unix(), 86400
	case "30d":
		startTime, bucketSeconds = now.Add(-30*24*time.Hour).Unix(), 86400
	case "1y":
		startTime, bucketSeconds = now.AddDate(-1, 0, 0).Unix(), 86400
	default:
		startTime, bucketSeconds = now.Add(-24*time.Hour).Unix(), 3600
	}

	stats := emptyVideoCallStats(timeRange)
	stats.BucketSeconds = bucketSeconds

	_ = tr.db.QueryRow(
		"SELECT COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN camera_active = 1 THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN microphone_active = 1 THEN 1 ELSE 0 END), 0) FROM "+vcTable+" WHERE minute >= ?",
		startTime,
	).Scan(&stats.TotalMinutes, &stats.CameraMinutes, &stats.MicrophoneMinutes)

	_ = tr.db.QueryRow(
		"SELECT COALESCE(COUNT(*), 0) FROM (SELECT minute, LAG(minute) OVER (ORDER BY minute) as prev_minute FROM "+vcTable+" WHERE minute >= ? AND in_call = 1) WHERE prev_minute IS NULL OR minute - prev_minute > 300",
		startTime,
	).Scan(&stats.TotalCalls)

	rApp, _ := tr.db.Query("SELECT app, COUNT(*) as m FROM "+vcTable+" WHERE minute >= ? AND in_call = 1 AND app != '' GROUP BY app ORDER BY m DESC, app ASC", startTime)
	for rApp.Next() {
		var a AppCallStats
		_ = rApp.Scan(&a.App, &a.Minutes)
		stats.AppBreakdown = append(stats.AppBreakdown, a)
	}
	rApp.Close()

	dailyMap := map[int64]int{}
	rDay, _ := tr.db.Query("SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, COUNT(*) FROM "+vcTable+" WHERE minute >= ? AND in_call = 1 GROUP BY day ORDER BY day ASC", startTime)
	for rDay.Next() {
		var d string
		var m int
		_ = rDay.Scan(&d, &m)
		if tl, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
			dailyMap[tl.Unix()] = m
			stats.DailyMinutes = append(stats.DailyMinutes, TimePoint{Time: tl.Unix(), Count: m})
		}
	}
	rDay.Close()

	if bucketSeconds == 86400 {
		todayMid := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		startLoc := time.Unix(startTime, 0).In(time.Local)
		firstMid := time.Date(startLoc.Year(), startLoc.Month(), startLoc.Day(), 0, 0, 0, 0, time.Local)
		for d := firstMid; !d.After(todayMid); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
			ts := d.Unix()
			stats.BucketMinutes = append(stats.BucketMinutes, TimePoint{Time: ts, Count: dailyMap[ts]})
		}
	} else {
		step := int64(bucketSeconds)
		bm := map[int64]int{}
		rB, _ := tr.db.Query("SELECT CAST(minute / ? AS INTEGER) * ? as b, COUNT(*) FROM "+vcTable+" WHERE minute >= ? AND in_call = 1 GROUP BY b", step, step, startTime)
		for rB.Next() {
			var ts int64
			var c int
			_ = rB.Scan(&ts, &c)
			bm[ts] = c
		}
		rB.Close()
		nowB := (nowUnix / step) * step
		var firstB int64
		if step == 60 {
			firstB = ((startTime + 59) / 60) * 60
		} else {
			firstB = (startTime / step) * step
		}
		if firstB > nowB {
			firstB = nowB
		}
		for ts := firstB; ts <= nowB; ts += step {
			stats.BucketMinutes = append(stats.BucketMinutes, TimePoint{Time: ts, Count: bm[ts]})
		}
	}
	return stats
}

func seedMillionKeystrokesFederated(tb testing.TB) (*Tracker, string) {
	tb.Helper()

	dataHome := tb.TempDir()
	tb.Setenv("XDG_DATA_HOME", dataHome)
	appDir := filepath.Join(dataHome, "busygraph")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		tb.Fatalf("mkdir %s: %v", appDir, err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		tb.Fatalf("hostname: %v", err)
	}

	nowMin := time.Now().Truncate(time.Minute).Unix()
	// 52,000 minutes * 540s = 28,080,000s (~325 days), well within 1y window.
	// Local DB: 52,000 minute buckets * 10 keys = 520,000 keystroke rows.
	// Peer DB:  52,000 minute buckets * 10 keys = 520,000 keystroke rows (offset by 60s -> 104,000 total distinct active minutes, 1,040,000 keystroke rows).
	startLocal := nowMin - 52000*540
	startPeer := startLocal + 60

	seedDBFile := func(path string, baseMin int64, app string) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			tb.Fatalf("open %s: %v", path, err)
		}
		defer db.Close()

		_, err = db.Exec(`
			PRAGMA journal_mode=OFF;
			PRAGMA synchronous=OFF;
			PRAGMA temp_store=MEMORY;
			PRAGMA cache_size=-64000;
			CREATE TABLE keystrokes (
				minute INTEGER,
				key_char TEXT,
				count INTEGER,
				PRIMARY KEY (minute, key_char)
			) WITHOUT ROWID;
			CREATE TABLE mouse_metrics (
				minute INTEGER,
				metric_name TEXT,
				value REAL,
				PRIMARY KEY (minute, metric_name)
			) WITHOUT ROWID;
			CREATE TABLE video_calls (
				minute INTEGER PRIMARY KEY,
				in_call INTEGER,
				camera_active INTEGER,
				microphone_active INTEGER,
				app TEXT
			);
		`)
		if err != nil {
			tb.Fatalf("schema %s: %v", path, err)
		}

		_, err = db.Exec(`
			BEGIN IMMEDIATE;
			WITH RECURSIVE
				mins(i, m) AS (
					SELECT 0, ?
					UNION ALL
					SELECT i + 1, m + 540 FROM mins WHERE i + 1 < 52000
				),
				keys(k, base) AS (
					VALUES ('e', 14), ('a', 11), ('t', 9), ('o', 8), ('i', 7),
					       ('n', 6), ('[SPACE]', 18), ('[BACKSPACE]', 3), ('[SHIFT]', 4), ('[ENTER]', 2)
				)
			INSERT INTO keystrokes (minute, key_char, count)
			SELECT m, k, base + (i % 5) FROM mins CROSS JOIN keys;

			WITH RECURSIVE
				mins(i, m) AS (
					SELECT 0, ?
					UNION ALL
					SELECT i + 1, m + 540 FROM mins WHERE i + 1 < 52000
				)
			INSERT INTO mouse_metrics (minute, metric_name, value)
			SELECT m, 'distance', 120.5 + (i % 40) FROM mins;

			WITH RECURSIVE
				mins(i, m) AS (
					SELECT 0, ?
					UNION ALL
					SELECT i + 1, m + 4320 FROM mins WHERE i + 1 < 6500
				)
			INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app)
			SELECT m, 1, i % 2, 1, ? FROM mins;
			COMMIT;
		`, baseMin, baseMin, baseMin, app)
		if err != nil {
			tb.Fatalf("seed rows %s: %v", path, err)
		}
	}

	hostPath := filepath.Join(appDir, hostname+".db")
	peerPath := filepath.Join(appDir, "peer-workstation.db")

	var seedWG sync.WaitGroup
	seedWG.Add(2)
	go func() {
		defer seedWG.Done()
		seedDBFile(hostPath, startLocal, "Zoom")
	}()
	go func() {
		defer seedWG.Done()
		seedDBFile(peerPath, startPeer, "Meet")
	}()
	seedWG.Wait()

	tr := NewTracker()
	tb.Cleanup(func() { _ = tr.Close() })
	return tr, peerPath
}

func TestLargeOneMillionKeystrokeStatsLatencyAndPeerReadOnlySafety(t *testing.T) {
	tSeed := time.Now()
	tr, peerPath := seedMillionKeystrokesFederated(t)
	t.Logf("seeded + initialized 1.04M keystroke rows across 2 DBs in %v", time.Since(tSeed))

	peerStatBefore, err := os.Stat(peerPath)
	if err != nil {
		t.Fatalf("stat peer before: %v", err)
	}

	// Clear all TTL caches so GetStatsForMachine and GetVideoCallStatsForMachine
	// execute real uncached computations over 104,000 minute buckets / 1,040,000 keystroke rows.
	tr.invalidateCaches()

	t0 := time.Now()
	stats1y := tr.GetStatsForMachine("1y", "all")
	stats1yDur := time.Since(t0)

	t1 := time.Now()
	vc1y := tr.GetVideoCallStatsForMachine("1y", "all")
	vc1yDur := time.Since(t1)

	t.Logf("1.04M keystroke rows / 104k minute buckets uncached latency: GetStats(1y,all)=%v GetVideoCallStats(1y,all)=%v", stats1yDur, vc1yDur)

	if stats1y.ActiveMinutes != 104000 {
		t.Fatalf("1y ActiveMinutes = %d, want 104000", stats1y.ActiveMinutes)
	}
	if stats1y.Total < 8_000_000 {
		t.Fatalf("1y Total = %d, expected > 8,000,000", stats1y.Total)
	}
	if vc1y.TotalMinutes != 13000 {
		t.Fatalf("1y VideoCall TotalMinutes = %d, want 13000", vc1y.TotalMinutes)
	}
	if stats1yDur >= 100*time.Millisecond {
		t.Fatalf("GetStatsForMachine(1y, all) took %v, want < 100ms", stats1yDur)
	}
	if vc1yDur >= 100*time.Millisecond {
		t.Fatalf("GetVideoCallStatsForMachine(1y, all) took %v, want < 100ms", vc1yDur)
	}

	// Also verify all other ranges complete rapidly on uncached runs.
	for _, rng := range []string{"1h", "24h", "7d", "30d"} {
		tr.invalidateCaches()
		start := time.Now()
		_ = tr.GetStatsContext(context.Background(), rng, "all", false)
		dur := time.Since(start)
		t.Logf("uncached GetStatsContext(%s, all, includeCalendar=false) = %v", rng, dur)
		if dur >= 100*time.Millisecond {
			t.Fatalf("GetStatsContext(%s) took %v, want < 100ms", rng, dur)
		}
	}

	// Verify peer .db file was never modified (size and mtime untouched).
	peerStatAfter, err := os.Stat(peerPath)
	if err != nil {
		t.Fatalf("stat peer after: %v", err)
	}
	if peerStatAfter.Size() != peerStatBefore.Size() || !peerStatAfter.ModTime().Equal(peerStatBefore.ModTime()) {
		t.Fatalf("peer .db modified during read queries: before=(%d, %v) after=(%d, %v)",
			peerStatBefore.Size(), peerStatBefore.ModTime(), peerStatAfter.Size(), peerStatAfter.ModTime())
	}
}

func BenchmarkGetStats1Y_1MKeystrokes(b *testing.B) {
	tr, _ := seedMillionKeystrokesFederated(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.invalidateCaches()
		_ = tr.GetStatsContext(context.Background(), "1y", "all", false)
	}
}

func BenchmarkGetVideoCallStats1Y_1MKeystrokes(b *testing.B) {
	tr, _ := seedMillionKeystrokesFederated(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.invalidateCaches()
		_ = tr.GetVideoCallStatsContext(context.Background(), "1y", "all")
	}
}
