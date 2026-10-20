package tracker

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	keystrokesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "busygraph_keystrokes_total",
		Help: "The total number of keystrokes detected, partitioned by key",
	}, []string{"key"})
)

type KeyCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

type TimePoint struct {
	Time  int64 `json:"time"` // Unix timestamp
	Count int   `json:"count"`
}

type VideoCallState struct {
	InCall           bool     `json:"in_call"`
	CameraActive     bool     `json:"camera_active"`
	MicrophoneActive bool     `json:"microphone_active"`
	CameraUsers      []string `json:"camera_users"`
	MicrophoneUsers  []string `json:"microphone_users"`
}

type Stats struct {
	Total                int            `json:"total"`
	KPM                  KPMStats       `json:"kpm"`
	Typing               TypingStats    `json:"typing"`
	TopKeys              []KeyCount     `json:"top_keys"`
	History              []TimePoint    `json:"history"`  // Last 60 minutes
	Calendar             []TimePoint    `json:"calendar"` // Daily counts for the last year
	Mouse                MouseStats     `json:"mouse"`
	VideoCall            VideoCallState `json:"video_call"`
	BusiestHour          int            `json:"busiest_hour"` // 0-23, -1 if no data
	BusiestDay           int            `json:"busiest_day"`  // 0=Sunday..6=Saturday, -1 if no data
	AvgCallMinutesPerDay float64        `json:"avg_call_minutes_per_day"`
}

type MenuStats struct {
	Total int        `json:"total"`
	KPM   KPMStats   `json:"kpm"`
	Mouse MouseStats `json:"mouse"`
}

type TypingStats struct {
	CharsPerBackspace float64 `json:"chars_per_backspace"`
	Backspaces        int     `json:"backspaces"`
}

// Tracker maintains the state of keystrokes
type Tracker struct {
	mu                sync.Mutex
	db                *sql.DB
	dataDir           string
	hostname          string
	attached          map[string]string // filename -> SQL alias
	pendingKeystrokes map[keystrokeBucket]int

	// Read-query caches. The dashboard polls the stats endpoints every few
	// seconds from one or more clients; these aggregate queries are expensive
	// (full-history scans with per-row localtime conversion) and the underlying
	// data changes slowly, so we memoize results with short TTLs. Cache hits
	// avoid both the SQLite work and the global mutex, so they never block
	// keystroke recording.
	statsCache    *ttlCache[Stats]
	vcStatsCache  *ttlCache[VideoCallStats]
	calendarCache *ttlCache[[]TimePoint]
	heatmapCache  *ttlCache[[]HeatmapPoint]
}

// ttlCache is a tiny key->value cache with per-call TTL. Computation runs
// outside the cache lock so a slow query never blocks other keys.
type ttlCache[T any] struct {
	mu sync.Mutex
	m  map[string]ttlEntry[T]
}

type ttlEntry[T any] struct {
	val    T
	expiry time.Time
}

func newTTLCache[T any]() *ttlCache[T] {
	return &ttlCache[T]{m: make(map[string]ttlEntry[T])}
}

func (c *ttlCache[T]) getOrCompute(key string, ttl time.Duration, fn func() T) T {
	c.mu.Lock()
	if e, ok := c.m[key]; ok && time.Now().Before(e.expiry) {
		c.mu.Unlock()
		return e.val
	}
	c.mu.Unlock()

	v := fn()

	c.mu.Lock()
	c.m[key] = ttlEntry[T]{val: v, expiry: time.Now().Add(ttl)}
	c.mu.Unlock()
	return v
}

type keystrokeBucket struct {
	minute int64
	key    string
}

// NewTracker creates a new Tracker instance and initializes DB
func NewTracker() *Tracker {
	// Determine data directory
	dataDir := os.Getenv("XDG_DATA_HOME")
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("Failed to get user home directory: %v", err)
		}
		dataDir = filepath.Join(home, ".local", "share")
	}

	appDir := filepath.Join(dataDir, "busygraph")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		log.Fatalf("Failed to create data directory %s: %v", appDir, err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		log.Fatalf("Failed to get hostname: %v", err)
	}

	// Migration: rename legacy busygraph.db to <hostname>.db
	legacyPath := filepath.Join(appDir, "busygraph.db")
	hostPath := filepath.Join(appDir, hostname+".db")
	if _, err := os.Stat(legacyPath); err == nil {
		if _, err := os.Stat(hostPath); os.IsNotExist(err) {
			log.Printf("Migrating %s -> %s", legacyPath, hostPath)
			if err := os.Rename(legacyPath, hostPath); err != nil {
				log.Fatalf("Failed to migrate database: %v", err)
			}
			// Also migrate sidecar files
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				old := legacyPath + suffix
				if _, err := os.Stat(old); err == nil {
					os.Rename(old, hostPath+suffix)
				}
			}
		}
	}

	db, err := sql.Open("sqlite", hostPath)
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}

	// Pin to 1 connection so ATTACH and TEMP VIEWs are visible to all queries.
	db.SetMaxOpenConns(1)

	// WAL keeps readers from blocking the periodic writer and is markedly
	// cheaper than the default rollback journal (which fsyncs and rewrites a
	// journal file on every commit). synchronous=NORMAL is safe under WAL and
	// avoids an fsync per transaction. busy_timeout prevents transient
	// SQLITE_BUSY errors from surfacing as failed flushes.
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			log.Printf("Failed to set %q: %v", pragma, err)
		}
	}

	// Create tables
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS keystrokes (
			minute INTEGER,
			key_char TEXT,
			count INTEGER,
			PRIMARY KEY (minute, key_char)
		);
		CREATE TABLE IF NOT EXISTS mouse_metrics (
			minute INTEGER,
			metric_name TEXT,
			value REAL,
			PRIMARY KEY (minute, metric_name)
		);
		CREATE TABLE IF NOT EXISTS video_calls (
			minute INTEGER PRIMARY KEY,
			in_call INTEGER,
			camera_active INTEGER,
			microphone_active INTEGER,
			app TEXT
		);
	`)
	if err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}

	t := &Tracker{
		db:                db,
		dataDir:           appDir,
		hostname:          hostname,
		attached:          make(map[string]string),
		pendingKeystrokes: make(map[keystrokeBucket]int),
		statsCache:        newTTLCache[Stats](),
		vcStatsCache:      newTTLCache[VideoCallStats](),
		calendarCache:     newTTLCache[[]TimePoint](),
		heatmapCache:      newTTLCache[[]HeatmapPoint](),
	}

	t.refreshAttachedLocked()

	go t.flushLoop()
	go t.refreshLoop()
	return t
}

func (t *Tracker) refreshLoop() {
	ticker := time.NewTicker(30 * time.Second)
	for range ticker.C {
		t.refreshAttached()
	}
}

func (t *Tracker) refreshAttached() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refreshAttachedLocked()
}

func (t *Tracker) refreshAttachedLocked() {
	matches, err := filepath.Glob(filepath.Join(t.dataDir, "*.db"))
	if err != nil {
		log.Printf("Failed to glob data dir: %v", err)
		return
	}

	ownFile := t.hostname + ".db"
	// Build set of current DB files (excluding own and legacy)
	current := make(map[string]bool)
	for _, m := range matches {
		base := filepath.Base(m)
		if base == ownFile || base == "busygraph.db" {
			continue
		}
		current[base] = true
	}

	// Detach DBs whose files no longer exist
	for fname, alias := range t.attached {
		if !current[fname] {
			_, err := t.db.Exec("DETACH DATABASE " + alias)
			if err != nil {
				log.Printf("Failed to detach %s: %v", alias, err)
			}
			delete(t.attached, fname)
		}
	}

	// Attach new DB files
	changed := false
	for fname := range current {
		if _, ok := t.attached[fname]; ok {
			continue
		}
		alias := sanitizeAlias(fname)
		path := filepath.Join(t.dataDir, fname)
		_, err := t.db.Exec(fmt.Sprintf("ATTACH DATABASE ? AS %s", alias), path)
		if err != nil {
			log.Printf("Failed to attach %s: %v", fname, err)
			continue
		}
		if !hasExpectedTables(t.db, alias) {
			log.Printf("Detaching %s: missing expected tables", fname)
			t.db.Exec("DETACH DATABASE " + alias)
			continue
		}
		t.attached[fname] = alias
		changed = true
		log.Printf("Attached %s as %s", fname, alias)
	}

	if changed || len(t.attached) == 0 {
		t.recreateViews()
	}
}

func (t *Tracker) recreateViews() {
	tables := []string{"keystrokes", "mouse_metrics", "video_calls"}
	for _, table := range tables {
		t.db.Exec("DROP VIEW IF EXISTS all_" + table)

		parts := []string{"SELECT * FROM main." + table}
		for _, alias := range t.attached {
			parts = append(parts, "SELECT * FROM "+alias+"."+table)
		}

		query := "CREATE TEMP VIEW all_" + table + " AS " + strings.Join(parts, " UNION ALL ")
		_, err := t.db.Exec(query)
		if err != nil {
			log.Printf("Failed to create view all_%s: %v", table, err)
		}
	}
}

func sanitizeAlias(filename string) string {
	name := strings.TrimSuffix(filename, ".db")
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "db_" + b.String()
}

func hasExpectedTables(db *sql.DB, alias string) bool {
	rows, err := db.Query(
		fmt.Sprintf("SELECT name FROM %s.sqlite_master WHERE type='table' AND name IN ('keystrokes','mouse_metrics','video_calls')", alias),
	)
	if err != nil {
		return false
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	return count == 3
}

// Mouse buffering
var (
	mouseDist        float64
	mouseClicksLeft  int
	mouseClicksRight int
	mouseScroll      int
	lastMouseX       int16 = -1
	lastMouseY       int16 = -1
)

func (t *Tracker) TrackMouseClick(button string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if button == "left" {
		mouseClicksLeft++
	} else if button == "right" {
		mouseClicksRight++
	}
}

func (t *Tracker) TrackMouseScroll(amount int16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if amount < 0 {
		mouseScroll += int(-amount)
	} else {
		mouseScroll += int(amount)
	}
}

func (t *Tracker) TrackMouseMove(x, y int16) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if lastMouseX != -1 {
		dx := float64(x - lastMouseX)
		dy := float64(y - lastMouseY)
		dist := math.Sqrt(dx*dx + dy*dy)
		mouseDist += dist
	}
	lastMouseX = x
	lastMouseY = y
}

// TrackMouseDelta records relative motion directly, without a shared virtual
// cursor that can overflow or race when multiple mice are connected.
func (t *Tracker) TrackMouseDelta(dx, dy int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	mouseDist += math.Hypot(float64(dx), float64(dy))
}

func (t *Tracker) flushLoop() {
	ticker := time.NewTicker(5 * time.Second)
	for range ticker.C {
		t.Flush()
	}
}

func (t *Tracker) Flush() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.flushKeystrokesLocked()
	t.flushMouseMetricsLocked()
}

func (t *Tracker) flushMouseMetrics() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.flushMouseMetricsLocked()
}

func (t *Tracker) flushMouseMetricsLocked() {
	bucket := time.Now().Truncate(time.Minute).Unix()

	// Flush logic
	metrics := map[string]float64{
		"clicks_left":  float64(mouseClicksLeft),
		"clicks_right": float64(mouseClicksRight),
		"scroll":       float64(mouseScroll),
		"distance":     mouseDist,
	}

	// Reset buffers
	mouseClicksLeft = 0
	mouseClicksRight = 0
	mouseScroll = 0
	mouseDist = 0

	for name, val := range metrics {
		if val > 0 {
			_, err := t.db.Exec(`
				INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, ?, ?)
				ON CONFLICT(minute, metric_name) DO UPDATE SET value = value + ?
			`, bucket, name, val, val)
			if err != nil {
				log.Printf("Failed to flush mouse metric %s: %v", name, err)
			}
		}
	}
}

func (t *Tracker) flushKeystrokesLocked() {
	if len(t.pendingKeystrokes) == 0 {
		return
	}

	tx, err := t.db.Begin()
	if err != nil {
		log.Printf("Failed to begin keystroke flush: %v", err)
		return
	}

	stmt, err := tx.Prepare(`
		INSERT INTO keystrokes (minute, key_char, count) VALUES (?, ?, ?)
		ON CONFLICT(minute, key_char) DO UPDATE SET count = count + excluded.count
	`)
	if err != nil {
		tx.Rollback()
		log.Printf("Failed to prepare keystroke flush: %v", err)
		return
	}

	for bucket, count := range t.pendingKeystrokes {
		if _, err := stmt.Exec(bucket.minute, bucket.key, count); err != nil {
			stmt.Close()
			tx.Rollback()
			log.Printf("Failed to flush keystroke %q: %v", bucket.key, err)
			return
		}
	}

	if err := stmt.Close(); err != nil {
		tx.Rollback()
		log.Printf("Failed to close keystroke flush statement: %v", err)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit keystroke flush: %v", err)
		return
	}

	clear(t.pendingKeystrokes)
}

// Increment increases the keystroke counter for a specific key
func (t *Tracker) Increment(key string) {
	// Update Prometheus (in-memory, ephemeral)
	keystrokesTotal.WithLabelValues(key).Inc()

	t.mu.Lock()
	defer t.mu.Unlock()

	bucket := time.Now().Truncate(time.Minute).Unix()
	t.pendingKeystrokes[keystrokeBucket{minute: bucket, key: key}]++
}

func (t *Tracker) GetMenuStats() MenuStats {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.flushKeystrokesLocked()
	t.flushMouseMetricsLocked()

	now := time.Now()
	nowUnix := now.Unix()
	startTime := now.Add(-24 * time.Hour).Unix()

	var stats MenuStats

	t.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM all_keystrokes WHERE minute >= ?`, startTime).Scan(&stats.Total)

	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes

	err := t.db.QueryRow(`
		SELECT COALESCE(MAX(minute_total), 0) FROM (
			SELECT SUM(count) as minute_total
			FROM all_keystrokes
			WHERE minute >= ?
			GROUP BY minute
		)
	`, startTime).Scan(&stats.KPM.Max)
	if err != nil {
		stats.KPM.Max = 0
	}

	rowsMouse, err := t.db.Query(`
		SELECT metric_name, SUM(value)
		FROM all_mouse_metrics
		WHERE minute >= ?
		GROUP BY metric_name
	`, startTime)
	if err == nil {
		defer rowsMouse.Close()
		for rowsMouse.Next() {
			var name string
			var val float64
			rowsMouse.Scan(&name, &val)
			switch name {
			case "clicks_left":
				stats.Mouse.ClicksLeft = int(val)
			case "clicks_right":
				stats.Mouse.ClicksRight = int(val)
			case "scroll":
				stats.Mouse.Scroll = int(val)
			case "distance":
				stats.Mouse.Distance = val
			}
		}
	}

	return stats
}

// GetStats returns dashboard statistics for the given range. Results are cached
// for a couple of seconds so frequent polling (and multiple dashboard clients)
// collapse onto a single computation. Live video-call state is added by the
// caller after this returns, so it is never stale.
func (t *Tracker) GetStats(timeRange string) Stats {
	return t.statsCache.getOrCompute(timeRange, 2*time.Second, func() Stats {
		return t.computeStats(timeRange)
	})
}

func (t *Tracker) computeStats(timeRange string) Stats {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.flushKeystrokesLocked()

	stats := Stats{
		Total:       0,
		TopKeys:     make([]KeyCount, 0),
		History:     make([]TimePoint, 0),
		Calendar:    make([]TimePoint, 0),
		BusiestHour: -1,
		BusiestDay:  -1,
	}

	now := time.Now()
	nowUnix := now.Unix()

	// Determine range config
	var startTime int64
	var groupBySeconds int64
	var points int

	switch timeRange {
	case "24h":
		startTime = now.Add(-24 * time.Hour).Unix()
		groupBySeconds = 60 // 1 minute
		points = 24 * 60
	case "7d":
		startTime = now.Add(-7 * 24 * time.Hour).Unix()
		groupBySeconds = 3600 // 1 hour
		points = 7 * 24
	case "30d":
		startTime = now.Add(-30 * 24 * time.Hour).Unix()
		groupBySeconds = 3600 // 1 hour
		points = 30 * 24
	case "1y":
		startTime = now.AddDate(-1, 0, 0).Unix()
		groupBySeconds = 86400 // 1 day
		points = 365
	default: // "1h"
		startTime = now.Add(-60 * time.Minute).Unix()
		groupBySeconds = 60 // 1 minute
		points = 60
	}

	// 1. Total (Dynamic)
	t.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM all_keystrokes WHERE minute >= ?`, startTime).Scan(&stats.Total)

	// 2. Top Keys (Dynamic Range)
	rows, err := t.db.Query(`
		SELECT key_char, SUM(count) as total
		FROM all_keystrokes
		WHERE minute >= ?
		GROUP BY key_char
		ORDER BY total DESC
		LIMIT 10
	`, startTime)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var kc KeyCount
			rows.Scan(&kc.Key, &kc.Count)
			stats.TopKeys = append(stats.TopKeys, kc)
		}
	}

	// 3. History (Dynamic Range & Aggregation)
	var query string
	if groupBySeconds == 60 {
		query = `SELECT minute, SUM(count) FROM all_keystrokes WHERE minute >= ? GROUP BY minute ORDER BY minute ASC`
	} else {
		// Aggregate by larger bucket
		// We use integer division to bucket
		query = `
			SELECT CAST(minute / ? AS INTEGER) * ? as bucket, SUM(count)
			FROM all_keystrokes
			WHERE minute >= ?
			GROUP BY bucket
			ORDER BY bucket ASC
		`
	}

	var rowsHist *sql.Rows
	if groupBySeconds == 60 {
		rowsHist, err = t.db.Query(query, startTime)
	} else {
		rowsHist, err = t.db.Query(query, groupBySeconds, groupBySeconds, startTime)
	}

	historyMap := make(map[int64]int)
	if err == nil {
		defer rowsHist.Close()
		for rowsHist.Next() {
			var ts int64
			var cnt int
			rowsHist.Scan(&ts, &cnt)
			historyMap[ts] = cnt
		}
	}

	// Fill gaps
	// Align now to the bucket
	nowBucket := (nowUnix / groupBySeconds) * groupBySeconds
	for i := 0; i < points; i++ {
		ts := nowBucket - int64(i)*groupBySeconds
		if ts < startTime {
			break
		}
		stats.History = append(stats.History, TimePoint{
			Time:  ts,
			Count: historyMap[ts],
		})
	}
	// Reverse
	for i, j := 0, len(stats.History)-1; i < j; i, j = i+1, j-1 {
		stats.History[i], stats.History[j] = stats.History[j], stats.History[i]
	}

	// 4. Calendar (Fixed to 365 days). This is the single most expensive part
	// of GetStats — an unbounded scan with per-row localtime conversion — and
	// it is identical across ranges and changes only slowly (just today's
	// bucket grows). Cache it for a minute so the every-few-seconds polling
	// doesn't recompute a year of history each time. t.mu is already held here,
	// and the cached fn only touches t.db, so there is no re-entrant locking.
	stats.Calendar = t.calendarCache.getOrCompute("calendar", time.Minute, func() []TimePoint {
		return t.computeCalendarLocked(now)
	})

	// 5. Mouse Stats
	// Need to aggregate by metric name over the selected time range
	rowsMouse, err := t.db.Query(`
		SELECT metric_name, SUM(value)
		FROM all_mouse_metrics
		WHERE minute >= ?
		GROUP BY metric_name
	`, startTime)

	if err == nil {
		defer rowsMouse.Close()
		for rowsMouse.Next() {
			var name string
			var val float64
			rowsMouse.Scan(&name, &val)
			switch name {
			case "clicks_left":
				stats.Mouse.ClicksLeft = int(val)
			case "clicks_right":
				stats.Mouse.ClicksRight = int(val)
			case "scroll":
				stats.Mouse.Scroll = int(val)
			case "distance":
				stats.Mouse.Distance = val // Pixels
			}
		}
	}

	// 6. KPM Stats
	// Avg: Total / Minutes in range (simplified)
	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes

	// Max: The highest single minute sum in the range
	err = t.db.QueryRow(`
		SELECT COALESCE(MAX(minute_total), 0) FROM (
			SELECT SUM(count) as minute_total
			FROM all_keystrokes
			WHERE minute >= ?
			GROUP BY minute
		)
	`, startTime).Scan(&stats.KPM.Max)
	if err != nil {
		stats.KPM.Max = 0
	}

	// 7. Typing Stats (Characters per Backspace)
	var backspaceCount int
	err = t.db.QueryRow(`
		SELECT COALESCE(SUM(count), 0)
		FROM all_keystrokes
		WHERE minute >= ? AND key_char = '[BACKSPACE]'
	`, startTime).Scan(&backspaceCount)
	if err != nil {
		backspaceCount = 0
	}
	stats.Typing.Backspaces = backspaceCount

	// Calculate chars per backspace (non-backspace chars / backspaces)
	nonBackspaceChars := stats.Total - backspaceCount
	if backspaceCount > 0 {
		stats.Typing.CharsPerBackspace = float64(nonBackspaceChars) / float64(backspaceCount)
	} else {
		stats.Typing.CharsPerBackspace = 0 // No backspaces yet
	}

	// 8. Activity Insights

	// Busiest hour of day
	var busiestHour int
	err = t.db.QueryRow(`
		SELECT strftime('%H', minute, 'unixepoch', 'localtime') as hour, COUNT(*) as active_minutes
		FROM (
			SELECT DISTINCT minute FROM all_keystrokes WHERE minute >= ?
			UNION
			SELECT minute FROM all_video_calls WHERE minute >= ? AND in_call = 1
		)
		GROUP BY hour
		ORDER BY active_minutes DESC
		LIMIT 1
	`, startTime, startTime).Scan(&busiestHour, new(int))
	if err == nil {
		stats.BusiestHour = busiestHour
	}

	// Busiest day of week
	var busiestDay int
	err = t.db.QueryRow(`
		SELECT strftime('%w', minute, 'unixepoch', 'localtime') as dow, COUNT(*) as active_minutes
		FROM (
			SELECT DISTINCT minute FROM all_keystrokes WHERE minute >= ?
			UNION
			SELECT minute FROM all_video_calls WHERE minute >= ? AND in_call = 1
		)
		GROUP BY dow
		ORDER BY active_minutes DESC
		LIMIT 1
	`, startTime, startTime).Scan(&busiestDay, new(int))
	if err == nil {
		stats.BusiestDay = busiestDay
	}

	// Avg call minutes per day
	var totalCallMinutes int
	err = t.db.QueryRow(`
		SELECT COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0)
		FROM all_video_calls WHERE minute >= ?
	`, startTime).Scan(&totalCallMinutes)
	if err == nil {
		days := float64(nowUnix-startTime) / 86400.0
		if days < 1 {
			days = 1
		}
		stats.AvgCallMinutesPerDay = float64(totalCallMinutes) / days
	}

	return stats
}

// computeCalendarLocked returns daily keystroke totals for the last 365 days.
// Callers must hold t.mu (it queries t.db directly).
func (t *Tracker) computeCalendarLocked(now time.Time) []TimePoint {
	calendar := make([]TimePoint, 0)
	calendarStart := now.AddDate(0, 0, -365).Unix()
	rows, err := t.db.Query(`
		SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, SUM(count)
		FROM all_keystrokes
		WHERE minute >= ?
		GROUP BY day
		ORDER BY day ASC
	`, calendarStart)
	if err != nil {
		return calendar
	}
	defer rows.Close()
	for rows.Next() {
		var dayStr string
		var cnt int
		rows.Scan(&dayStr, &cnt)

		// Parse the local date string to get a timestamp for Local Midnight
		tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local)
		if err == nil {
			calendar = append(calendar, TimePoint{Time: tLocal.Unix(), Count: cnt})
		}
	}
	return calendar
}

type HeatmapPoint struct {
	Timestamp int64   `json:"ts"`
	Value     float64 `json:"value"`
}

// GetHeatmap returns the full-history activity heatmap. It is an unbounded scan
// and the dashboard only refreshes it every 30s, so we cache it for 30s.
func (t *Tracker) GetHeatmap() []HeatmapPoint {
	return t.heatmapCache.getOrCompute("keystrokes", 30*time.Second, t.computeHeatmap)
}

func (t *Tracker) computeHeatmap() []HeatmapPoint {
	t.mu.Lock()
	defer t.mu.Unlock()

	data := make(map[int64]float64)

	// Keystroke counts per minute bucket
	rows, err := t.db.Query(`SELECT minute, SUM(count) FROM all_keystrokes GROUP BY minute`)
	if err != nil {
		log.Printf("Failed to query heatmap keystrokes: %v", err)
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		var val float64
		rows.Scan(&ts, &val)
		data[ts] += val
	}

	// Mouse distance per minute bucket
	rowsMouse, err := t.db.Query(`SELECT minute, SUM(value) FROM all_mouse_metrics WHERE metric_name = 'distance' GROUP BY minute`)
	if err == nil {
		defer rowsMouse.Close()
		for rowsMouse.Next() {
			var ts int64
			var val float64
			rowsMouse.Scan(&ts, &val)
			data[ts] += val / 100.0
		}
	}

	result := make([]HeatmapPoint, 0, len(data))
	for ts, v := range data {
		result = append(result, HeatmapPoint{Timestamp: ts, Value: v})
	}
	return result
}

type MouseStats struct {
	Distance    float64 `json:"distance"`
	ClicksLeft  int     `json:"clicks_left"`
	ClicksRight int     `json:"clicks_right"`
	Scroll      int     `json:"scroll"`
}

type KPMStats struct {
	Avg float64 `json:"avg"`
	Max int     `json:"max"`
}

// TrackVideoCall records the current video call state
func (t *Tracker) TrackVideoCall(inCall, cameraActive, micActive bool, app string) {
	if !inCall {
		return // Only track when in a call
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	bucket := time.Now().Truncate(time.Minute).Unix()

	_, err := t.db.Exec(`
		INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(minute) DO UPDATE SET
			in_call = ?,
			camera_active = MAX(camera_active, ?),
			microphone_active = MAX(microphone_active, ?),
			app = COALESCE(NULLIF(?, ''), app)
	`, bucket,
		boolToInt(inCall), boolToInt(cameraActive), boolToInt(micActive), app,
		boolToInt(inCall), boolToInt(cameraActive), boolToInt(micActive), app)
	if err != nil {
		log.Printf("Failed to track video call: %v", err)
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// VideoCallStats contains aggregated video call statistics
type VideoCallStats struct {
	TotalMinutes      int            `json:"total_minutes"`      // Total minutes in calls
	TotalCalls        int            `json:"total_calls"`        // Estimated number of calls
	CameraMinutes     int            `json:"camera_minutes"`     // Minutes with camera on
	MicrophoneMinutes int            `json:"microphone_minutes"` // Minutes with mic on
	AppBreakdown      []AppCallStats `json:"app_breakdown"`      // Per-app breakdown
	DailyMinutes      []TimePoint    `json:"daily_minutes"`      // Minutes per day
	Heatmap           []HeatmapPoint `json:"heatmap"`            // Call activity heatmap
}

type AppCallStats struct {
	App     string `json:"app"`
	Minutes int    `json:"minutes"`
}

// GetVideoCallStats returns video call statistics for the given time range
// GetVideoCallStats returns video call statistics for the given time range,
// cached briefly to absorb frequent dashboard polling.
func (t *Tracker) GetVideoCallStats(timeRange string) VideoCallStats {
	return t.vcStatsCache.getOrCompute(timeRange, 2*time.Second, func() VideoCallStats {
		return t.computeVideoCallStats(timeRange)
	})
}

func (t *Tracker) computeVideoCallStats(timeRange string) VideoCallStats {
	t.mu.Lock()
	defer t.mu.Unlock()

	stats := VideoCallStats{
		AppBreakdown: make([]AppCallStats, 0),
		DailyMinutes: make([]TimePoint, 0),
		Heatmap:      make([]HeatmapPoint, 0),
	}

	now := time.Now()
	var startTime int64

	switch timeRange {
	case "24h":
		startTime = now.Add(-24 * time.Hour).Unix()
	case "7d":
		startTime = now.Add(-7 * 24 * time.Hour).Unix()
	case "30d":
		startTime = now.Add(-30 * 24 * time.Hour).Unix()
	case "1y":
		startTime = now.AddDate(-1, 0, 0).Unix()
	default: // "1h"
		startTime = now.Add(-60 * time.Minute).Unix()
	}

	// Combined query for total, camera, and microphone minutes (single table scan)
	t.db.QueryRow(`
		SELECT
			COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN camera_active = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN microphone_active = 1 THEN 1 ELSE 0 END), 0)
		FROM all_video_calls WHERE minute >= ?
	`, startTime).Scan(&stats.TotalMinutes, &stats.CameraMinutes, &stats.MicrophoneMinutes)

	// Estimate number of calls using window function (count gaps > 5 minutes as separate calls)
	t.db.QueryRow(`
		SELECT COALESCE(COUNT(*), 0) FROM (
			SELECT minute,
				LAG(minute) OVER (ORDER BY minute) as prev_minute
			FROM all_video_calls
			WHERE minute >= ? AND in_call = 1
		) WHERE prev_minute IS NULL OR minute - prev_minute > 300
	`, startTime).Scan(&stats.TotalCalls)

	// Per-app breakdown
	rows, err := t.db.Query(`
		SELECT app, COUNT(*) as minutes
		FROM all_video_calls
		WHERE minute >= ? AND in_call = 1 AND app != ''
		GROUP BY app
		ORDER BY minutes DESC
	`, startTime)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var appStats AppCallStats
			rows.Scan(&appStats.App, &appStats.Minutes)
			stats.AppBreakdown = append(stats.AppBreakdown, appStats)
		}
	}

	// Daily minutes (for calendar view)
	rowsDaily, err := t.db.Query(`
		SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, COUNT(*) as minutes
		FROM all_video_calls
		WHERE minute >= ? AND in_call = 1
		GROUP BY day
		ORDER BY day ASC
	`, startTime)
	if err == nil {
		defer rowsDaily.Close()
		for rowsDaily.Next() {
			var dayStr string
			var minutes int
			rowsDaily.Scan(&dayStr, &minutes)

			tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local)
			if err == nil {
				stats.DailyMinutes = append(stats.DailyMinutes, TimePoint{
					Time:  tLocal.Unix(),
					Count: minutes,
				})
			}
		}
	}

	// Heatmap (minute-level data)
	rowsHeat, err := t.db.Query(`
		SELECT minute, in_call FROM all_video_calls WHERE minute >= ?
	`, startTime)
	if err == nil {
		defer rowsHeat.Close()
		for rowsHeat.Next() {
			var ts int64
			var inCall int
			rowsHeat.Scan(&ts, &inCall)
			stats.Heatmap = append(stats.Heatmap, HeatmapPoint{
				Timestamp: ts,
				Value:     float64(inCall),
			})
		}
	}

	return stats
}

// GetVideoCallHeatmap returns heatmap data for video calls
// GetVideoCallHeatmap returns full-history call heatmap data, refreshed by the
// dashboard every 30s and cached for the same interval.
func (t *Tracker) GetVideoCallHeatmap() []HeatmapPoint {
	return t.heatmapCache.getOrCompute("videocall", 30*time.Second, t.computeVideoCallHeatmap)
}

func (t *Tracker) computeVideoCallHeatmap() []HeatmapPoint {
	t.mu.Lock()
	defer t.mu.Unlock()

	var result []HeatmapPoint

	rows, err := t.db.Query(`SELECT minute, in_call FROM all_video_calls WHERE in_call = 1`)
	if err != nil {
		log.Printf("Failed to query video call heatmap: %v", err)
		return nil
	}
	defer rows.Close()

	for rows.Next() {
		var ts int64
		var inCall int
		rows.Scan(&ts, &inCall)
		result = append(result, HeatmapPoint{
			Timestamp: ts,
			Value:     float64(inCall),
		})
	}

	return result
}
