package tracker

import (
	"cmp"
	"database/sql"
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	keystrokesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "busygraph_keystrokes_total",
		Help: "Total number of keystrokes recorded.",
	})
	mouseDistanceTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "busygraph_mouse_distance_pixels_total",
		Help: "Total mouse movement distance in pixels.",
	})
	mouseClicksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "busygraph_mouse_clicks_total",
		Help: "Total number of mouse clicks partitioned by button.",
	}, []string{"button"})
	mouseScrollTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "busygraph_mouse_scroll_units_total",
		Help: "Total mouse scroll units recorded.",
	})
	videoCallInCall = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "busygraph_videocall_in_call",
		Help: "Whether a video call is currently active (1 = in call, 0 = not in call).",
	})
	videoCallCameraActive = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "busygraph_videocall_camera_active",
		Help: "Whether the camera is currently active during video call detection (1 = active, 0 = inactive).",
	})
	videoCallMicrophoneActive = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "busygraph_videocall_microphone_active",
		Help: "Whether the microphone is currently active during video call detection (1 = active, 0 = inactive).",
	})
)

func init() {
	mouseClicksTotal.WithLabelValues("left")
	mouseClicksTotal.WithLabelValues("right")
}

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
	LocalMachine         string         `json:"local_machine"`
	Machines             []string       `json:"machines"`
	SelectedMachine      string         `json:"selected_machine"`
	HistoryBucketSeconds int            `json:"history_bucket_seconds"`
	ActiveMinutes        int            `json:"active_minutes"`
	CallMinutes          int            `json:"call_minutes"`
	KPM                  KPMStats       `json:"kpm"`
	Typing               TypingStats    `json:"typing"`
	TopKeys              []KeyCount     `json:"top_keys"`
	TopCharKeys          []KeyCount     `json:"top_char_keys"`
	TopSpecialKeys       []KeyCount     `json:"top_special_keys"`
	History              []TimePoint    `json:"history"`  // Bucketed counts for selected range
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
	PrintableChars    int     `json:"printable_chars"`
}

type MouseStats struct {
	Distance      float64     `json:"distance"`
	ClicksLeft    int         `json:"clicks_left"`
	ClicksRight   int         `json:"clicks_right"`
	Scroll        int         `json:"scroll"`
	History       []TimePoint `json:"history"`
	ClicksHistory []TimePoint `json:"clicks_history"`
}

type KPMStats struct {
	Avg           float64 `json:"avg"`
	Max           int     `json:"max"`
	ActiveMinutes int     `json:"active_minutes"`
	ActiveAvg     float64 `json:"active_avg"`
}

// Tracker maintains the state of keystrokes, mouse activity, and video calls.
type Tracker struct {
	// bufMu guards in-memory input buffers so OS input hooks never block on SQLite.
	// Lock order: dbMu may acquire bufMu briefly; bufMu never acquires dbMu.
	bufMu             sync.Mutex
	pendingKeystrokes map[keystrokeBucket]int
	mouseDist         float64
	mouseClicksLeft   int
	mouseClicksRight  int
	mouseScroll       int
	lastMouseX        int16
	lastMouseY        int16
	hasLastMouse      bool

	// dbMu serializes SQLite writes, reads, and attached-DB view management.
	dbMu            sync.Mutex
	db              *sql.DB
	dataDir         string
	hostname        string
	attached        map[string]string // filename -> SQL alias
	knownPeers      atomic.Pointer[map[string]struct{}]
	viewRecreations int

	stopCh    chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error

	// Read-query caches. Cache hits and singleflight waiters avoid redundant
	// SQLite scans during concurrent or frequent dashboard polling.
	statsCache    *ttlCache[Stats]
	vcStatsCache  *ttlCache[VideoCallStats]
	calendarCache *ttlCache[[]TimePoint]
	heatmapCache  *ttlCache[[]HeatmapPoint]
}

type inflightCall[T any] struct {
	done chan struct{}
	val  T
}

// ttlCache is a key->value cache with per-call TTL and per-key singleflight
// deduplication. Computation runs outside the cache lock so a slow query never
// blocks other keys.
type ttlCache[T any] struct {
	mu       sync.Mutex
	m        map[string]ttlEntry[T]
	inflight map[string]*inflightCall[T]
	gen      uint64
}

type ttlEntry[T any] struct {
	val    T
	expiry time.Time
}

func newTTLCache[T any]() *ttlCache[T] {
	return &ttlCache[T]{
		m:        make(map[string]ttlEntry[T]),
		inflight: make(map[string]*inflightCall[T]),
	}
}

func (c *ttlCache[T]) getOrCompute(key string, ttl time.Duration, fn func() T) T {
	c.mu.Lock()
	if e, ok := c.m[key]; ok && time.Now().Before(e.expiry) {
		c.mu.Unlock()
		return e.val
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.val
	}
	call := &inflightCall[T]{done: make(chan struct{})}
	gen := c.gen
	c.inflight[key] = call
	c.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			delete(c.inflight, key)
			close(call.done)
			c.mu.Unlock()
		}
	}()

	v := fn()

	c.mu.Lock()
	call.val = v
	if c.gen == gen {
		c.m[key] = ttlEntry[T]{val: v, expiry: time.Now().Add(ttl)}
	}
	delete(c.inflight, key)
	close(call.done)
	completed = true
	c.mu.Unlock()
	return v
}

func (c *ttlCache[T]) clear() {
	c.mu.Lock()
	c.gen++
	clear(c.m)
	c.mu.Unlock()
}

func (c *ttlCache[T]) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

type keystrokeBucket struct {
	minute int64
	key    string
}

type mouseSnapshot struct {
	dist        float64
	clicksLeft  int
	clicksRight int
	scroll      int
}

func normalizeRange(timeRange, defaultRange string) string {
	switch timeRange {
	case "1h", "24h", "7d", "30d", "1y":
		return timeRange
	default:
		return defaultRange
	}
}

// NewTracker creates a new Tracker instance and initializes DB.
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
					_ = os.Rename(old, hostPath+suffix)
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
	// cheaper than the default rollback journal. synchronous=NORMAL is safe
	// under WAL and avoids an fsync per transaction. busy_timeout prevents
	// transient SQLITE_BUSY errors from surfacing as failed flushes.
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
		) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS mouse_metrics (
			minute INTEGER,
			metric_name TEXT,
			value REAL,
			PRIMARY KEY (minute, metric_name)
		) WITHOUT ROWID;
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
		stopCh:            make(chan struct{}),
		statsCache:        newTTLCache[Stats](),
		vcStatsCache:      newTTLCache[VideoCallStats](),
		calendarCache:     newTTLCache[[]TimePoint](),
		heatmapCache:      newTTLCache[[]HeatmapPoint](),
	}

	// Create initial views once, then attach any existing peer DBs (which will
	// recreate views only if peers were actually attached).
	t.publishPeersLocked()
	t.recreateViews()
	t.refreshAttachedLocked()

	t.wg.Add(2)
	go t.flushLoop()
	go t.refreshLoop()
	return t
}

// Close stops background loops, flushes buffered metrics, and closes the SQLite DB.
// Calling Close multiple times is safe and returns the result of the first close.
func (t *Tracker) Close() error {
	t.closeOnce.Do(func() {
		close(t.stopCh)
		t.wg.Wait()
		t.Flush()

		t.dbMu.Lock()
		t.closeErr = t.db.Close()
		t.dbMu.Unlock()
	})
	return t.closeErr
}

func (t *Tracker) invalidateCaches() {
	t.statsCache.clear()
	t.vcStatsCache.clear()
	t.calendarCache.clear()
	t.heatmapCache.clear()
}

func (t *Tracker) refreshLoop() {
	defer t.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			select {
			case <-t.stopCh:
				return
			default:
			}
			t.refreshAttached()
		}
	}
}

func (t *Tracker) refreshAttached() {
	t.dbMu.Lock()
	defer t.dbMu.Unlock()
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

	changed := false

	// Detach DBs whose files no longer exist
	for fname, alias := range t.attached {
		if !current[fname] {
			if _, err := t.db.Exec("DETACH DATABASE " + alias); err != nil {
				log.Printf("Failed to detach %s: %v", alias, err)
			}
			delete(t.attached, fname)
			changed = true
		}
	}

	// Attach new DB files
	for fname := range current {
		if _, ok := t.attached[fname]; ok {
			continue
		}
		alias := sanitizeAlias(fname)
		path := filepath.Join(t.dataDir, fname)
		if _, err := t.db.Exec(fmt.Sprintf("ATTACH DATABASE ? AS %s", alias), path); err != nil {
			log.Printf("Failed to attach %s: %v", fname, err)
			continue
		}
		if !hasExpectedTables(t.db, alias) {
			log.Printf("Detaching %s: missing expected tables", fname)
			_, _ = t.db.Exec("DETACH DATABASE " + alias)
			continue
		}
		t.attached[fname] = alias
		changed = true
		log.Printf("Attached %s as %s", fname, alias)
	}

	if changed {
		t.publishPeersLocked()
		t.recreateViews()
		t.invalidateCaches()
	}
}

type machineTables struct {
	keystrokes   string
	mouseMetrics string
	videoCalls   string
}

func (t *Tracker) publishPeersLocked() {
	peers := make(map[string]struct{}, len(t.attached))
	for fname := range t.attached {
		peer := strings.TrimSuffix(fname, ".db")
		if peer != "" {
			peers[peer] = struct{}{}
		}
	}
	t.knownPeers.Store(&peers)
}

func (t *Tracker) normalizeMachine(machine string) string {
	if machine == "" || machine == "all" {
		return "all"
	}
	if machine == t.hostname {
		return t.hostname
	}
	if peers := t.knownPeers.Load(); peers != nil {
		if _, ok := (*peers)[machine]; ok {
			return machine
		}
	}
	return "all"
}

// resolveTablesLocked strictly whitelists machine against t.hostname and t.attached.
// Untrusted strings never reach SQL table identifiers; unknown values fall back to "all".
func (t *Tracker) resolveTablesLocked(machine string) (string, machineTables) {
	all := machineTables{
		keystrokes:   "all_keystrokes",
		mouseMetrics: "all_mouse_metrics",
		videoCalls:   "all_video_calls",
	}
	if machine == "" || machine == "all" {
		return "all", all
	}
	if machine == t.hostname {
		return t.hostname, machineTables{
			keystrokes:   "main.keystrokes",
			mouseMetrics: "main.mouse_metrics",
			videoCalls:   "main.video_calls",
		}
	}
	for fname, alias := range t.attached {
		peer := strings.TrimSuffix(fname, ".db")
		if peer != "" && peer == machine {
			return peer, machineTables{
				keystrokes:   alias + ".keystrokes",
				mouseMetrics: alias + ".mouse_metrics",
				videoCalls:   alias + ".video_calls",
			}
		}
	}
	return "all", all
}

func (t *Tracker) machinesLocked() []string {
	seen := make(map[string]struct{}, 1+len(t.attached))
	machines := make([]string, 0, 1+len(t.attached))
	if t.hostname != "" {
		seen[t.hostname] = struct{}{}
		machines = append(machines, t.hostname)
	}
	for fname := range t.attached {
		peer := strings.TrimSuffix(fname, ".db")
		if peer == "" {
			continue
		}
		if _, exists := seen[peer]; !exists {
			seen[peer] = struct{}{}
			machines = append(machines, peer)
		}
	}
	slices.Sort(machines)
	return machines
}

func isBracketedToken(key string) bool {
	return len(key) >= 2 && strings.HasPrefix(key, "[") && strings.HasSuffix(key, "]")
}

func isPrintableKey(key string) bool {
	if key == "" {
		return false
	}
	switch key {
	case " ", "[SPACE]", "[ENTER]", "[TAB]":
		return true
	}
	return !isBracketedToken(key)
}

func isCharKey(key string) bool {
	return key != "" && key != " " && !isBracketedToken(key)
}

func isSpecialKey(key string) bool {
	return key == " " || isBracketedToken(key)
}

func (t *Tracker) recreateViews() {
	t.viewRecreations++

	aliases := make([]string, 0, len(t.attached))
	for _, alias := range t.attached {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)

	tableCols := map[string]string{
		"keystrokes":    "minute, key_char, count",
		"mouse_metrics": "minute, metric_name, value",
		"video_calls":   "minute, in_call, camera_active, microphone_active, app",
	}

	for _, table := range []string{"keystrokes", "mouse_metrics"} {
		_, _ = t.db.Exec("DROP VIEW IF EXISTS all_" + table)
		cols := tableCols[table]
		parts := make([]string, 0, 1+len(aliases))
		parts = append(parts, "SELECT "+cols+" FROM main."+table)
		for _, alias := range aliases {
			parts = append(parts, "SELECT "+cols+" FROM "+alias+"."+table)
		}
		query := "CREATE TEMP VIEW all_" + table + " AS " + strings.Join(parts, " UNION ALL ")
		if _, err := t.db.Exec(query); err != nil {
			log.Printf("Failed to create view all_%s: %v", table, err)
		}
	}

	// Deduplicate overlapping call minutes across federated peers so concurrent
	// machines in the same call (or idle laptops detecting a call) never
	// double-count TotalMinutes, CameraMinutes, MicrophoneMinutes, DailyMinutes,
	// AvgCallMinutesPerDay, or GetVideoCallHeatmap.
	_, _ = t.db.Exec("DROP VIEW IF EXISTS all_video_calls")
	vcCols := tableCols["video_calls"]
	var vcQuery string
	if len(aliases) == 0 {
		vcQuery = "CREATE TEMP VIEW all_video_calls AS SELECT " + vcCols + " FROM main.video_calls"
	} else {
		parts := make([]string, 0, 1+len(aliases))
		parts = append(parts, "SELECT "+vcCols+" FROM main.video_calls")
		for _, alias := range aliases {
			parts = append(parts, "SELECT "+vcCols+" FROM "+alias+".video_calls")
		}
		vcQuery = "CREATE TEMP VIEW all_video_calls AS " +
			"SELECT minute, MAX(in_call) AS in_call, MAX(camera_active) AS camera_active, " +
			"MAX(microphone_active) AS microphone_active, COALESCE(MAX(NULLIF(app, '')), '') AS app " +
			"FROM (" + strings.Join(parts, " UNION ALL ") + ") GROUP BY minute"
	}
	if _, err := t.db.Exec(vcQuery); err != nil {
		log.Printf("Failed to create view all_video_calls: %v", err)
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
	h := fnv.New32a()
	_, _ = h.Write([]byte(filename))
	return fmt.Sprintf("db_%s_%08x", b.String(), h.Sum32())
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

func (t *Tracker) TrackMouseClick(button string) {
	t.bufMu.Lock()
	switch button {
	case "left":
		t.mouseClicksLeft++
	case "right":
		t.mouseClicksRight++
	}
	t.bufMu.Unlock()
}

func (t *Tracker) TrackMouseScroll(amount int16) {
	n := int(amount)
	if n < 0 {
		n = -n
	}
	t.bufMu.Lock()
	t.mouseScroll += n
	t.bufMu.Unlock()
}

func (t *Tracker) TrackMouseMove(x, y int16) {
	t.bufMu.Lock()
	if t.hasLastMouse {
		dx := float64(x) - float64(t.lastMouseX)
		dy := float64(y) - float64(t.lastMouseY)
		t.mouseDist += math.Hypot(dx, dy)
	}
	t.lastMouseX = x
	t.lastMouseY = y
	t.hasLastMouse = true
	t.bufMu.Unlock()
}

// TrackMouseDelta records relative motion directly, without a shared virtual
// cursor that can overflow or race when multiple mice are connected.
func (t *Tracker) TrackMouseDelta(dx, dy int32) {
	dist := math.Hypot(float64(dx), float64(dy))
	t.bufMu.Lock()
	t.mouseDist += dist
	t.bufMu.Unlock()
}

// Increment increases the buffered keystroke counter for a specific key.
func (t *Tracker) Increment(key string) {
	bucket := time.Now().Truncate(time.Minute).Unix()
	t.bufMu.Lock()
	t.pendingKeystrokes[keystrokeBucket{minute: bucket, key: key}]++
	t.bufMu.Unlock()
}

func (t *Tracker) flushLoop() {
	defer t.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			select {
			case <-t.stopCh:
				return
			default:
			}
			t.Flush()
		}
	}
}

func (t *Tracker) Flush() {
	t.dbMu.Lock()
	defer t.dbMu.Unlock()
	t.flushLocked()
}

func (t *Tracker) flushLocked() {
	var ks map[keystrokeBucket]int
	var ms mouseSnapshot

	t.bufMu.Lock()
	if len(t.pendingKeystrokes) > 0 {
		ks = t.pendingKeystrokes
		t.pendingKeystrokes = make(map[keystrokeBucket]int)
	}
	ms = mouseSnapshot{
		dist:        t.mouseDist,
		clicksLeft:  t.mouseClicksLeft,
		clicksRight: t.mouseClicksRight,
		scroll:      t.mouseScroll,
	}
	t.mouseDist = 0
	t.mouseClicksLeft = 0
	t.mouseClicksRight = 0
	t.mouseScroll = 0
	t.bufMu.Unlock()

	t.flushKeystrokesLocked(ks)
	t.flushMouseLocked(ms)
}

func (t *Tracker) restoreKeystrokes(ks map[keystrokeBucket]int) {
	if len(ks) == 0 {
		return
	}
	t.bufMu.Lock()
	for bucket, count := range ks {
		t.pendingKeystrokes[bucket] += count
	}
	t.bufMu.Unlock()
}

func (t *Tracker) restoreMouse(ms mouseSnapshot) {
	if ms.dist == 0 && ms.clicksLeft == 0 && ms.clicksRight == 0 && ms.scroll == 0 {
		return
	}
	t.bufMu.Lock()
	t.mouseDist += ms.dist
	t.mouseClicksLeft += ms.clicksLeft
	t.mouseClicksRight += ms.clicksRight
	t.mouseScroll += ms.scroll
	t.bufMu.Unlock()
}

func (t *Tracker) flushKeystrokesLocked(ks map[keystrokeBucket]int) {
	if len(ks) == 0 {
		return
	}

	tx, err := t.db.Begin()
	if err != nil {
		log.Printf("Failed to begin keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return
	}

	stmt, err := tx.Prepare(`
		INSERT INTO keystrokes (minute, key_char, count) VALUES (?, ?, ?)
		ON CONFLICT(minute, key_char) DO UPDATE SET count = count + excluded.count
	`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to prepare keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return
	}

	total := 0
	for bucket, count := range ks {
		if count <= 0 {
			continue
		}
		if _, err := stmt.Exec(bucket.minute, bucket.key, count); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			log.Printf("Failed to flush keystroke %q: %v", bucket.key, err)
			t.restoreKeystrokes(ks)
			return
		}
		total += count
	}

	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to close keystroke flush statement: %v", err)
		t.restoreKeystrokes(ks)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return
	}

	if total > 0 {
		keystrokesTotal.Add(float64(total))
	}
}

func (t *Tracker) flushMouseLocked(ms mouseSnapshot) {
	if ms.dist <= 0 && ms.clicksLeft <= 0 && ms.clicksRight <= 0 && ms.scroll <= 0 {
		return
	}

	bucket := time.Now().Truncate(time.Minute).Unix()
	type metricItem struct {
		name string
		val  float64
	}
	items := [4]metricItem{
		{name: "clicks_left", val: float64(ms.clicksLeft)},
		{name: "clicks_right", val: float64(ms.clicksRight)},
		{name: "scroll", val: float64(ms.scroll)},
		{name: "distance", val: ms.dist},
	}

	tx, err := t.db.Begin()
	if err != nil {
		log.Printf("Failed to begin mouse flush: %v", err)
		t.restoreMouse(ms)
		return
	}

	stmt, err := tx.Prepare(`
		INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, ?, ?)
		ON CONFLICT(minute, metric_name) DO UPDATE SET value = value + excluded.value
	`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to prepare mouse flush: %v", err)
		t.restoreMouse(ms)
		return
	}

	for _, item := range items {
		if item.val <= 0 {
			continue
		}
		if _, err := stmt.Exec(bucket, item.name, item.val); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			log.Printf("Failed to flush mouse metric %s: %v", item.name, err)
			t.restoreMouse(ms)
			return
		}
	}

	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to close mouse flush statement: %v", err)
		t.restoreMouse(ms)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit mouse flush: %v", err)
		t.restoreMouse(ms)
		return
	}

	if ms.dist > 0 {
		mouseDistanceTotal.Add(ms.dist)
	}
	if ms.clicksLeft > 0 {
		mouseClicksTotal.WithLabelValues("left").Add(float64(ms.clicksLeft))
	}
	if ms.clicksRight > 0 {
		mouseClicksTotal.WithLabelValues("right").Add(float64(ms.clicksRight))
	}
	if ms.scroll > 0 {
		mouseScrollTotal.Add(float64(ms.scroll))
	}
}

func (t *Tracker) GetMenuStats() MenuStats {
	t.Flush()

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	now := time.Now()
	nowUnix := now.Unix()
	startTime := now.Add(-24 * time.Hour).Unix()

	stats := MenuStats{
		Mouse: MouseStats{
			History:       make([]TimePoint, 0),
			ClicksHistory: make([]TimePoint, 0),
		},
	}

	_ = t.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM all_keystrokes WHERE minute >= ?`, startTime).Scan(&stats.Total)

	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes

	err := t.db.QueryRow(`
		SELECT COALESCE(MAX(minute_total), 0), COUNT(*) FROM (
			SELECT SUM(count) as minute_total
			FROM all_keystrokes
			WHERE minute >= ?
			GROUP BY minute
			HAVING SUM(count) > 0
		)
	`, startTime).Scan(&stats.KPM.Max, &stats.KPM.ActiveMinutes)
	if err != nil {
		stats.KPM.Max = 0
		stats.KPM.ActiveMinutes = 0
	}
	if stats.KPM.ActiveMinutes > 0 {
		stats.KPM.ActiveAvg = float64(stats.Total) / float64(stats.KPM.ActiveMinutes)
	}

	rowsMouse, err := t.db.Query(`
		SELECT metric_name, SUM(value)
		FROM all_mouse_metrics
		WHERE minute >= ?
		GROUP BY metric_name
	`, startTime)
	if err == nil {
		for rowsMouse.Next() {
			var name string
			var val float64
			if err := rowsMouse.Scan(&name, &val); err == nil {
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
		rowsMouse.Close()
	}

	return stats
}

// GetStats returns dashboard statistics across all machines for the given range.
func (t *Tracker) GetStats(timeRange string) Stats {
	return t.GetStatsForMachine(timeRange, "all")
}

// GetStatsForMachine returns dashboard statistics filtered by machine (or "all").
// Results are cached briefly so frequent polling and concurrent requests collapse onto one computation.
func (t *Tracker) GetStatsForMachine(timeRange, machine string) Stats {
	timeRange = normalizeRange(timeRange, "1h")
	effectiveMachine := t.normalizeMachine(machine)
	cacheKey := timeRange + "|" + effectiveMachine
	return t.statsCache.getOrCompute(cacheKey, 2*time.Second, func() Stats {
		return t.computeStats(timeRange, effectiveMachine)
	})
}

func (t *Tracker) computeStats(timeRange, machine string) Stats {
	timeRange = normalizeRange(timeRange, "1h")
	t.Flush()

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	effectiveMachine, tables := t.resolveTablesLocked(machine)

	now := time.Now()
	nowUnix := now.Unix()

	// Determine range config
	var startTime int64
	var groupBySeconds int64
	var points int
	var historyBucketSeconds int

	switch timeRange {
	case "24h":
		startTime = now.Add(-24 * time.Hour).Unix()
		groupBySeconds = 60 // 1 minute
		points = 24 * 60
		historyBucketSeconds = 60
	case "7d":
		startTime = now.Add(-7 * 24 * time.Hour).Unix()
		groupBySeconds = 3600 // 1 hour
		points = 7 * 24
		historyBucketSeconds = 3600
	case "30d":
		startTime = now.Add(-30 * 24 * time.Hour).Unix()
		groupBySeconds = 3600 // 1 hour
		points = 30 * 24
		historyBucketSeconds = 3600
	case "1y":
		startTime = now.AddDate(-1, 0, 0).Unix()
		historyBucketSeconds = 86400
	default: // "1h"
		startTime = now.Add(-60 * time.Minute).Unix()
		groupBySeconds = 60 // 1 minute
		points = 60
		historyBucketSeconds = 60
	}

	stats := Stats{
		Total:                0,
		LocalMachine:         t.hostname,
		Machines:             t.machinesLocked(),
		SelectedMachine:      effectiveMachine,
		HistoryBucketSeconds: historyBucketSeconds,
		TopKeys:              make([]KeyCount, 0),
		TopCharKeys:          make([]KeyCount, 0),
		TopSpecialKeys:       make([]KeyCount, 0),
		History:              make([]TimePoint, 0),
		Calendar:             make([]TimePoint, 0),
		Mouse: MouseStats{
			History:       make([]TimePoint, 0),
			ClicksHistory: make([]TimePoint, 0),
		},
		BusiestHour: -1,
		BusiestDay:  -1,
	}

	// 1 & 2 & 7. Keystroke Total, TopKeys / TopCharKeys / TopSpecialKeys, and TypingStats in one scan
	rows, err := t.db.Query(
		"SELECT key_char, SUM(count) as total FROM "+tables.keystrokes+
			" WHERE minute >= ? GROUP BY key_char ORDER BY total DESC, key_char ASC",
		startTime,
	)
	if err == nil {
		for rows.Next() {
			var kc KeyCount
			if err := rows.Scan(&kc.Key, &kc.Count); err == nil && kc.Count > 0 {
				stats.Total += kc.Count
				if len(stats.TopKeys) < 10 {
					stats.TopKeys = append(stats.TopKeys, kc)
				}
				if isCharKey(kc.Key) {
					if len(stats.TopCharKeys) < 10 {
						stats.TopCharKeys = append(stats.TopCharKeys, kc)
					}
				} else if isSpecialKey(kc.Key) {
					if len(stats.TopSpecialKeys) < 10 {
						stats.TopSpecialKeys = append(stats.TopSpecialKeys, kc)
					}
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
	}

	if stats.Typing.Backspaces > 0 {
		stats.Typing.CharsPerBackspace = float64(stats.Typing.PrintableChars) / float64(stats.Typing.Backspaces)
	} else {
		stats.Typing.CharsPerBackspace = 0
	}

	// 3. History & Mouse Time-Series (aligned to identical bucket timestamps)
	historyMap := make(map[int64]int)
	mouseDistMap := make(map[int64]int)
	mouseClicksMap := make(map[int64]int)
	var bucketTimes []int64

	if timeRange == "1y" {
		// Group and fill gaps by local calendar midnight (matching computeCalendarLocked).
		rowsHist, err := t.db.Query(
			"SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, SUM(count) FROM "+tables.keystrokes+
				" WHERE minute >= ? GROUP BY day ORDER BY day ASC",
			startTime,
		)
		if err == nil {
			for rowsHist.Next() {
				var dayStr string
				var cnt int
				if err := rowsHist.Scan(&dayStr, &cnt); err == nil {
					if tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local); err == nil {
						historyMap[tLocal.Unix()] = cnt
					}
				}
			}
			rowsHist.Close()
		}

		rowsMouseHist, err := t.db.Query(
			"SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, "+
				"COALESCE(SUM(CASE WHEN metric_name = 'distance' THEN value ELSE 0 END), 0), "+
				"COALESCE(SUM(CASE WHEN metric_name IN ('clicks_left', 'clicks_right') THEN value ELSE 0 END), 0) "+
				"FROM "+tables.mouseMetrics+
				" WHERE minute >= ? AND metric_name IN ('distance', 'clicks_left', 'clicks_right') "+
				"GROUP BY day ORDER BY day ASC",
			startTime,
		)
		if err == nil {
			for rowsMouseHist.Next() {
				var dayStr string
				var distVal, clicksVal float64
				if err := rowsMouseHist.Scan(&dayStr, &distVal, &clicksVal); err == nil {
					if tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local); err == nil {
						ts := tLocal.Unix()
						mouseDistMap[ts] = int(math.Round(distVal))
						mouseClicksMap[ts] = int(math.Round(clicksVal))
					}
				}
			}
			rowsMouseHist.Close()
		}

		todayMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		startLocal := time.Unix(startTime, 0).In(time.Local)
		firstMidnight := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.Local)
		bucketTimes = make([]int64, 0, 367)
		for d := firstMidnight; !d.After(todayMidnight); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
			bucketTimes = append(bucketTimes, d.Unix())
		}
	} else {
		var rowsHist *sql.Rows
		if groupBySeconds == 60 {
			rowsHist, err = t.db.Query(
				"SELECT minute, SUM(count) FROM "+tables.keystrokes+" WHERE minute >= ? GROUP BY minute ORDER BY minute ASC",
				startTime,
			)
		} else {
			rowsHist, err = t.db.Query(
				"SELECT CAST(minute / ? AS INTEGER) * ? as bucket, SUM(count) FROM "+tables.keystrokes+
					" WHERE minute >= ? GROUP BY bucket ORDER BY bucket ASC",
				groupBySeconds, groupBySeconds, startTime,
			)
		}
		if err == nil {
			for rowsHist.Next() {
				var ts int64
				var cnt int
				if err := rowsHist.Scan(&ts, &cnt); err == nil {
					historyMap[ts] = cnt
				}
			}
			rowsHist.Close()
		}

		var rowsMouseHist *sql.Rows
		if groupBySeconds == 60 {
			rowsMouseHist, err = t.db.Query(
				"SELECT minute, "+
					"COALESCE(SUM(CASE WHEN metric_name = 'distance' THEN value ELSE 0 END), 0), "+
					"COALESCE(SUM(CASE WHEN metric_name IN ('clicks_left', 'clicks_right') THEN value ELSE 0 END), 0) "+
					"FROM "+tables.mouseMetrics+
					" WHERE minute >= ? AND metric_name IN ('distance', 'clicks_left', 'clicks_right') "+
					"GROUP BY minute ORDER BY minute ASC",
				startTime,
			)
		} else {
			rowsMouseHist, err = t.db.Query(
				"SELECT CAST(minute / ? AS INTEGER) * ? as bucket, "+
					"COALESCE(SUM(CASE WHEN metric_name = 'distance' THEN value ELSE 0 END), 0), "+
					"COALESCE(SUM(CASE WHEN metric_name IN ('clicks_left', 'clicks_right') THEN value ELSE 0 END), 0) "+
					"FROM "+tables.mouseMetrics+
					" WHERE minute >= ? AND metric_name IN ('distance', 'clicks_left', 'clicks_right') "+
					"GROUP BY bucket ORDER BY bucket ASC",
				groupBySeconds, groupBySeconds, startTime,
			)
		}
		if err == nil {
			for rowsMouseHist.Next() {
				var ts int64
				var distVal, clicksVal float64
				if err := rowsMouseHist.Scan(&ts, &distVal, &clicksVal); err == nil {
					mouseDistMap[ts] = int(math.Round(distVal))
					mouseClicksMap[ts] = int(math.Round(clicksVal))
				}
			}
			rowsMouseHist.Close()
		}

		bucketTimes = make([]int64, 0, points)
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

	stats.History = make([]TimePoint, len(bucketTimes))
	stats.Mouse.History = make([]TimePoint, len(bucketTimes))
	stats.Mouse.ClicksHistory = make([]TimePoint, len(bucketTimes))
	for i, ts := range bucketTimes {
		stats.History[i] = TimePoint{Time: ts, Count: historyMap[ts]}
		stats.Mouse.History[i] = TimePoint{Time: ts, Count: mouseDistMap[ts]}
		stats.Mouse.ClicksHistory[i] = TimePoint{Time: ts, Count: mouseClicksMap[ts]}
	}

	// 4. Calendar (Fixed to 365 days). Cached for a minute per machine; t.dbMu is already held.
	stats.Calendar = t.calendarCache.getOrCompute("calendar|"+effectiveMachine, time.Minute, func() []TimePoint {
		return t.computeCalendarLocked(now, tables.keystrokes)
	})

	// 5. Mouse Stats
	rowsMouse, err := t.db.Query(
		"SELECT metric_name, SUM(value) FROM "+tables.mouseMetrics+" WHERE minute >= ? GROUP BY metric_name",
		startTime,
	)
	if err == nil {
		for rowsMouse.Next() {
			var name string
			var val float64
			if err := rowsMouse.Scan(&name, &val); err == nil {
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
		}
		rowsMouse.Close()
	}

	// 6. KPM Stats
	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes

	err = t.db.QueryRow(
		"SELECT COALESCE(MAX(minute_total), 0), COUNT(*) FROM ("+
			"SELECT SUM(count) as minute_total FROM "+tables.keystrokes+
			" WHERE minute >= ? GROUP BY minute HAVING SUM(count) > 0"+
			")",
		startTime,
	).Scan(&stats.KPM.Max, &stats.KPM.ActiveMinutes)
	if err != nil {
		stats.KPM.Max = 0
		stats.KPM.ActiveMinutes = 0
	}
	if stats.KPM.ActiveMinutes > 0 {
		stats.KPM.ActiveAvg = float64(stats.Total) / float64(stats.KPM.ActiveMinutes)
	}

	// 8. Activity Insights: single active-minute scan for ActiveMinutes, BusiestHour, and BusiestDay.
	rowsActive, err := t.db.Query(
		"SELECT "+
			"CAST(strftime('%H', minute, 'unixepoch', 'localtime') AS INTEGER) AS hour, "+
			"CAST(strftime('%w', minute, 'unixepoch', 'localtime') AS INTEGER) AS dow, "+
			"COUNT(*) AS active_minutes "+
			"FROM ("+
			"SELECT minute FROM "+tables.keystrokes+" WHERE minute >= ? AND count > 0 "+
			"UNION "+
			"SELECT minute FROM "+tables.mouseMetrics+" WHERE minute >= ? AND value > 0 "+
			"UNION "+
			"SELECT minute FROM "+tables.videoCalls+" WHERE minute >= ? AND in_call = 1"+
			") GROUP BY hour, dow",
		startTime, startTime, startTime,
	)
	if err == nil {
		var hourCounts [24]int
		var dayCounts [7]int
		totalActive := 0
		hasActive := false
		for rowsActive.Next() {
			var hour, dow, cnt int
			if err := rowsActive.Scan(&hour, &dow, &cnt); err == nil {
				if hour >= 0 && hour < 24 && dow >= 0 && dow < 7 && cnt > 0 {
					hourCounts[hour] += cnt
					dayCounts[dow] += cnt
					totalActive += cnt
					hasActive = true
				}
			}
		}
		rowsActive.Close()
		stats.ActiveMinutes = totalActive
		if hasActive {
			bestHour, bestHourCnt := 0, -1
			for h, cnt := range hourCounts {
				if cnt > bestHourCnt {
					bestHour, bestHourCnt = h, cnt
				}
			}
			bestDay, bestDayCnt := 0, -1
			for d, cnt := range dayCounts {
				if cnt > bestDayCnt {
					bestDay, bestDayCnt = d, cnt
				}
			}
			stats.BusiestHour = bestHour
			stats.BusiestDay = bestDay
		}
	}

	// 9. Call minutes and average call minutes per day
	var totalCallMinutes int
	err = t.db.QueryRow(
		"SELECT COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0) FROM "+tables.videoCalls+" WHERE minute >= ?",
		startTime,
	).Scan(&totalCallMinutes)
	if err == nil {
		stats.CallMinutes = totalCallMinutes
		days := float64(nowUnix-startTime) / 86400.0
		if days < 1 {
			days = 1
		}
		stats.AvgCallMinutesPerDay = float64(totalCallMinutes) / days
	}

	return stats
}

// computeCalendarLocked returns daily keystroke totals for the last 365 days.
// Callers must hold t.dbMu (it queries t.db directly).
func (t *Tracker) computeCalendarLocked(now time.Time, keystrokesTable string) []TimePoint {
	calendar := make([]TimePoint, 0)
	calendarStart := now.AddDate(0, 0, -365).Unix()
	rows, err := t.db.Query(
		"SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, SUM(count) FROM "+keystrokesTable+
			" WHERE minute >= ? GROUP BY day ORDER BY day ASC",
		calendarStart,
	)
	if err != nil {
		return calendar
	}
	defer rows.Close()
	for rows.Next() {
		var dayStr string
		var cnt int
		if err := rows.Scan(&dayStr, &cnt); err == nil {
			if tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local); err == nil {
				calendar = append(calendar, TimePoint{Time: tLocal.Unix(), Count: cnt})
			}
		}
	}
	return calendar
}

type HeatmapPoint struct {
	Timestamp int64   `json:"ts"`
	Value     float64 `json:"value"`
	Keys      int     `json:"keys,omitempty"`
	MousePx   float64 `json:"mouse_px,omitempty"`
	App       string  `json:"app,omitempty"`
}

// GetHeatmap returns the last-366-days activity heatmap across all machines, sorted by Timestamp.
func (t *Tracker) GetHeatmap() []HeatmapPoint {
	return t.GetHeatmapForMachine("all")
}

// GetHeatmapForMachine returns the last-366-days activity heatmap filtered by machine (or "all"), sorted by Timestamp.
func (t *Tracker) GetHeatmapForMachine(machine string) []HeatmapPoint {
	effectiveMachine := t.normalizeMachine(machine)
	return t.heatmapCache.getOrCompute("keystrokes|"+effectiveMachine, 30*time.Second, func() []HeatmapPoint {
		return t.computeHeatmap(effectiveMachine)
	})
}

func (t *Tracker) computeHeatmap(machine string) []HeatmapPoint {
	t.Flush()

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	_, tables := t.resolveTablesLocked(machine)
	cutoff := time.Now().AddDate(-1, 0, -1).Unix()

	type hmAccum struct {
		keys    int
		mousePx float64
	}
	data := make(map[int64]hmAccum)

	// Keystroke counts per minute bucket
	rows, err := t.db.Query("SELECT minute, SUM(count) FROM "+tables.keystrokes+" WHERE minute >= ? GROUP BY minute", cutoff)
	if err != nil {
		log.Printf("Failed to query heatmap keystrokes: %v", err)
		return []HeatmapPoint{}
	}
	for rows.Next() {
		var ts int64
		var cnt int
		if err := rows.Scan(&ts, &cnt); err == nil && cnt > 0 {
			acc := data[ts]
			acc.keys += cnt
			data[ts] = acc
		}
	}
	rows.Close()

	// Mouse distance per minute bucket
	rowsMouse, err := t.db.Query(
		"SELECT minute, SUM(value) FROM "+tables.mouseMetrics+" WHERE minute >= ? AND metric_name = 'distance' GROUP BY minute",
		cutoff,
	)
	if err == nil {
		for rowsMouse.Next() {
			var ts int64
			var val float64
			if err := rowsMouse.Scan(&ts, &val); err == nil && val > 0 {
				acc := data[ts]
				acc.mousePx += val
				data[ts] = acc
			}
		}
		rowsMouse.Close()
	}

	result := make([]HeatmapPoint, 0, len(data))
	for ts, acc := range data {
		val := float64(acc.keys) + acc.mousePx/100.0
		if val <= 0 {
			continue
		}
		result = append(result, HeatmapPoint{
			Timestamp: ts,
			Value:     val,
			Keys:      acc.keys,
			MousePx:   acc.mousePx,
		})
	}
	slices.SortFunc(result, func(a, b HeatmapPoint) int {
		return cmp.Compare(a.Timestamp, b.Timestamp)
	})
	return result
}

// TrackVideoCall records the current video call state and updates Prometheus gauges.
func (t *Tracker) TrackVideoCall(inCall, cameraActive, micActive bool, app string) {
	videoCallInCall.Set(float64(boolToInt(inCall)))
	videoCallCameraActive.Set(float64(boolToInt(cameraActive)))
	videoCallMicrophoneActive.Set(float64(boolToInt(micActive)))

	if !inCall {
		return // Only persist to DB when in a call
	}

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	bucket := time.Now().Truncate(time.Minute).Unix()

	_, err := t.db.Exec(`
		INSERT INTO video_calls (minute, in_call, camera_active, microphone_active, app)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(minute) DO UPDATE SET
			in_call = MAX(in_call, excluded.in_call),
			camera_active = MAX(camera_active, excluded.camera_active),
			microphone_active = MAX(microphone_active, excluded.microphone_active),
			app = COALESCE(NULLIF(excluded.app, ''), app)
	`, bucket, boolToInt(inCall), boolToInt(cameraActive), boolToInt(micActive), app)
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

// VideoCallStats contains aggregated video call statistics.
type VideoCallStats struct {
	TotalMinutes      int            `json:"total_minutes"`      // Total minutes in calls
	TotalCalls        int            `json:"total_calls"`        // Estimated number of calls
	CameraMinutes     int            `json:"camera_minutes"`     // Minutes with camera on
	MicrophoneMinutes int            `json:"microphone_minutes"` // Minutes with mic on
	AppBreakdown      []AppCallStats `json:"app_breakdown"`      // Per-app breakdown
	DailyMinutes      []TimePoint    `json:"daily_minutes"`      // Minutes per day
	BucketMinutes     []TimePoint    `json:"bucket_minutes"`     // Continuous zero-filled buckets for range
	BucketSeconds     int            `json:"bucket_seconds"`     // Bucket width in seconds (60, 3600, or 86400)
	Heatmap           []HeatmapPoint `json:"heatmap"`            // Kept empty; use GetVideoCallHeatmap()
}

type AppCallStats struct {
	App     string `json:"app"`
	Minutes int    `json:"minutes"`
}

// GetVideoCallStats returns video call statistics across all machines for the given time range.
func (t *Tracker) GetVideoCallStats(timeRange string) VideoCallStats {
	return t.GetVideoCallStatsForMachine(timeRange, "all")
}

// GetVideoCallStatsForMachine returns video call statistics filtered by machine (or "all"),
// cached briefly to absorb frequent dashboard polling.
func (t *Tracker) GetVideoCallStatsForMachine(timeRange, machine string) VideoCallStats {
	timeRange = normalizeRange(timeRange, "24h")
	effectiveMachine := t.normalizeMachine(machine)
	cacheKey := timeRange + "|" + effectiveMachine
	return t.vcStatsCache.getOrCompute(cacheKey, 2*time.Second, func() VideoCallStats {
		return t.computeVideoCallStats(timeRange, effectiveMachine)
	})
}

func (t *Tracker) computeVideoCallStats(timeRange, machine string) VideoCallStats {
	timeRange = normalizeRange(timeRange, "24h")

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	_, tables := t.resolveTablesLocked(machine)

	now := time.Now()
	nowUnix := now.Unix()
	var startTime int64
	var bucketSeconds int

	switch timeRange {
	case "1h":
		startTime = now.Add(-60 * time.Minute).Unix()
		bucketSeconds = 60
	case "7d":
		startTime = now.Add(-7 * 24 * time.Hour).Unix()
		bucketSeconds = 86400
	case "30d":
		startTime = now.Add(-30 * 24 * time.Hour).Unix()
		bucketSeconds = 86400
	case "1y":
		startTime = now.AddDate(-1, 0, 0).Unix()
		bucketSeconds = 86400
	default: // "24h"
		startTime = now.Add(-24 * time.Hour).Unix()
		bucketSeconds = 3600
	}

	stats := VideoCallStats{
		AppBreakdown:  make([]AppCallStats, 0),
		DailyMinutes:  make([]TimePoint, 0),
		BucketMinutes: make([]TimePoint, 0),
		BucketSeconds: bucketSeconds,
		Heatmap:       make([]HeatmapPoint, 0),
	}

	// Combined query for total, camera, and microphone minutes (single table scan)
	_ = t.db.QueryRow(
		"SELECT "+
			"COALESCE(SUM(CASE WHEN in_call = 1 THEN 1 ELSE 0 END), 0), "+
			"COALESCE(SUM(CASE WHEN camera_active = 1 THEN 1 ELSE 0 END), 0), "+
			"COALESCE(SUM(CASE WHEN microphone_active = 1 THEN 1 ELSE 0 END), 0) "+
			"FROM "+tables.videoCalls+" WHERE minute >= ?",
		startTime,
	).Scan(&stats.TotalMinutes, &stats.CameraMinutes, &stats.MicrophoneMinutes)

	// Estimate number of calls using window function (count gaps > 5 minutes as separate calls)
	_ = t.db.QueryRow(
		"SELECT COALESCE(COUNT(*), 0) FROM ("+
			"SELECT minute, LAG(minute) OVER (ORDER BY minute) as prev_minute "+
			"FROM "+tables.videoCalls+" WHERE minute >= ? AND in_call = 1"+
			") WHERE prev_minute IS NULL OR minute - prev_minute > 300",
		startTime,
	).Scan(&stats.TotalCalls)

	// Per-app breakdown
	rows, err := t.db.Query(
		"SELECT app, COUNT(*) as minutes FROM "+tables.videoCalls+
			" WHERE minute >= ? AND in_call = 1 AND app != '' GROUP BY app ORDER BY minutes DESC, app ASC",
		startTime,
	)
	if err == nil {
		for rows.Next() {
			var appStats AppCallStats
			if err := rows.Scan(&appStats.App, &appStats.Minutes); err == nil {
				stats.AppBreakdown = append(stats.AppBreakdown, appStats)
			}
		}
		rows.Close()
	}

	// Daily minutes (for calendar view and 7d/30d/1y BucketMinutes)
	dailyMap := make(map[int64]int)
	rowsDaily, err := t.db.Query(
		"SELECT strftime('%Y-%m-%d', minute, 'unixepoch', 'localtime') as day, COUNT(*) as minutes FROM "+tables.videoCalls+
			" WHERE minute >= ? AND in_call = 1 GROUP BY day ORDER BY day ASC",
		startTime,
	)
	if err == nil {
		for rowsDaily.Next() {
			var dayStr string
			var minutes int
			if err := rowsDaily.Scan(&dayStr, &minutes); err == nil {
				if tLocal, err := time.ParseInLocation("2006-01-02", dayStr, time.Local); err == nil {
					ts := tLocal.Unix()
					dailyMap[ts] = minutes
					stats.DailyMinutes = append(stats.DailyMinutes, TimePoint{
						Time:  ts,
						Count: minutes,
					})
				}
			}
		}
		rowsDaily.Close()
	}

	if bucketSeconds == 86400 {
		todayMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		startLocal := time.Unix(startTime, 0).In(time.Local)
		firstMidnight := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.Local)
		for d := firstMidnight; !d.After(todayMidnight); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
			ts := d.Unix()
			stats.BucketMinutes = append(stats.BucketMinutes, TimePoint{
				Time:  ts,
				Count: dailyMap[ts],
			})
		}
	} else {
		step := int64(bucketSeconds)
		bucketMap := make(map[int64]int)
		rowsBuckets, err := t.db.Query(
			"SELECT CAST(minute / ? AS INTEGER) * ? AS bucket, COUNT(*) FROM "+tables.videoCalls+
				" WHERE minute >= ? AND in_call = 1 GROUP BY bucket ORDER BY bucket ASC",
			step, step, startTime,
		)
		if err == nil {
			for rowsBuckets.Next() {
				var ts int64
				var cnt int
				if err := rowsBuckets.Scan(&ts, &cnt); err == nil {
					bucketMap[ts] = cnt
				}
			}
			rowsBuckets.Close()
		}

		nowBucket := (nowUnix / step) * step
		var firstBucket int64
		if step == 60 {
			// minute rows are stored at 60s resolution, so the earliest minute >= startTime is ceil(startTime/60)*60.
			firstBucket = ((startTime + 59) / 60) * 60
		} else {
			firstBucket = (startTime / step) * step
		}
		if firstBucket > nowBucket {
			firstBucket = nowBucket
		}
		for ts := firstBucket; ts <= nowBucket; ts += step {
			stats.BucketMinutes = append(stats.BucketMinutes, TimePoint{
				Time:  ts,
				Count: bucketMap[ts],
			})
		}
	}

	return stats
}

// GetVideoCallHeatmap returns last-366-days call heatmap data across all machines, sorted by Timestamp.
func (t *Tracker) GetVideoCallHeatmap() []HeatmapPoint {
	return t.GetVideoCallHeatmapForMachine("all")
}

// GetVideoCallHeatmapForMachine returns last-366-days call heatmap data filtered by machine (or "all"), sorted by Timestamp.
func (t *Tracker) GetVideoCallHeatmapForMachine(machine string) []HeatmapPoint {
	effectiveMachine := t.normalizeMachine(machine)
	return t.heatmapCache.getOrCompute("videocall|"+effectiveMachine, 30*time.Second, func() []HeatmapPoint {
		return t.computeVideoCallHeatmap(effectiveMachine)
	})
}

func (t *Tracker) computeVideoCallHeatmap(machine string) []HeatmapPoint {
	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	_, tables := t.resolveTablesLocked(machine)
	cutoff := time.Now().AddDate(-1, 0, -1).Unix()
	result := make([]HeatmapPoint, 0)

	rows, err := t.db.Query(
		"SELECT minute, in_call, COALESCE(app, '') FROM "+tables.videoCalls+
			" WHERE minute >= ? AND in_call = 1 ORDER BY minute ASC",
		cutoff,
	)
	if err != nil {
		log.Printf("Failed to query video call heatmap: %v", err)
		return result
	}
	defer rows.Close()

	for rows.Next() {
		var ts int64
		var inCall int
		var app string
		if err := rows.Scan(&ts, &inCall, &app); err == nil {
			result = append(result, HeatmapPoint{
				Timestamp: ts,
				Value:     float64(inCall),
				App:       app,
			})
		}
	}

	slices.SortFunc(result, func(a, b HeatmapPoint) int {
		return cmp.Compare(a.Timestamp, b.Timestamp)
	})
	return result
}
