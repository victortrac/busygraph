package tracker

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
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

var errTrackerClosed = errors.New("tracker closed")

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

// contextMutex is a sync.Locker that also supports context-cancelable acquisition.
type contextMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *contextMutex) init() {
	m.once.Do(func() {
		m.ch = make(chan struct{}, 1)
	})
}

func (m *contextMutex) Lock() {
	m.init()
	m.ch <- struct{}{}
}

func (m *contextMutex) Unlock() {
	<-m.ch
}

func (m *contextMutex) LockContext(ctx context.Context) error {
	m.init()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case m.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type keyFlags uint8

const (
	keyFlagPrintable keyFlags = 1 << iota
	keyFlagChar
	keyFlagSpecial
	keyFlagBackspace
)

type keyIDCount struct {
	keyID uint32
	count int
}

type hourKeySlice struct {
	hour   int64
	counts []keyIDCount
}

type keyMinuteEntry struct {
	minute int64
	keys   int
	active bool
}

type mouseMinuteEntry struct {
	minute      int64
	dist        float64
	clicksLeft  float64
	clicksRight float64
	scroll      float64
	active      bool
}

type callMinuteEntry struct {
	minute int64
	inCall bool
	cam    bool
	mic    bool
	app    string
}

type fileStatStamp struct {
	exists  bool
	size    int64
	modNano int64
}

type schemaWatermark struct {
	totalChanges int64
	dataVersion  int64
	dbStat       fileStatStamp
	walStat      fileStatStamp
}

type schemaRollup struct {
	schema    string // "main" or sanitized peer alias
	dbPath    string // file path for peer DBs; empty for "main"
	loaded    bool
	watermark schemaWatermark

	minutes []keyMinuteEntry
	hours   []hourKeySlice
	days    []TimePoint
	mouse   []mouseMinuteEntry
	calls   []callMinuteEntry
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

	// dbMu serializes SQLite writes, reads, rollup maintenance, and attached-DB management.
	dbMu            contextMutex
	db              *sql.DB
	closed          bool
	dataDir         string
	hostname        string
	attached        map[string]string // filename -> SQL alias
	knownPeers      atomic.Pointer[map[string]struct{}]
	machinesSnap    atomic.Pointer[[]string]
	viewRecreations int

	// Per-schema in-memory rollup index (guarded by dbMu).
	keyNames []string
	keyFlags []keyFlags
	keyIDs   map[string]uint32
	rollups  map[string]*schemaRollup

	stopCh    chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error

	// Read-query caches. Cache hits and ref-counted singleflight waiters avoid redundant
	// work during concurrent or frequent dashboard polling.
	statsCache    *ttlCache[Stats]
	vcStatsCache  *ttlCache[VideoCallStats]
	calendarCache *ttlCache[[]TimePoint]
	heatmapCache  *ttlCache[[]HeatmapPoint]
}

type inflightCall[T any] struct {
	done    chan struct{}
	val     T
	err     error
	waiters int
	stale   bool
	cancel  context.CancelFunc
}

// ttlCache is a key->value cache with per-call TTL and ref-counted context-aware
// singleflight deduplication. If all waiting callers cancel their contexts, the
// underlying computation context is canceled immediately and canceled results
// are never cached.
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
	val, _ := c.getOrComputeContext(context.Background(), key, ttl, func(context.Context) (T, error) {
		return fn(), nil
	})
	return val
}

func (c *ttlCache[T]) getOrComputeContext(
	ctx context.Context,
	key string,
	ttl time.Duration,
	fn func(context.Context) (T, error),
) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}

	c.mu.Lock()
	if e, ok := c.m[key]; ok && time.Now().Before(e.expiry) {
		val := e.val
		c.mu.Unlock()
		return val, nil
	}

	call, exists := c.inflight[key]
	if !exists {
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			var zero T
			return zero, err
		}
		workCtx, workCancel := context.WithCancel(context.Background())
		call = &inflightCall[T]{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  workCancel,
		}
		gen := c.gen
		c.inflight[key] = call
		go c.runInflight(key, gen, ttl, workCtx, call, fn)
	} else {
		call.waiters++
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		if call.err != nil {
			var zero T
			return zero, call.err
		}
		return call.val, nil
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		shouldCancel := call.waiters <= 0
		if shouldCancel {
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
		}
		c.mu.Unlock()
		if shouldCancel {
			call.cancel()
		}
		var zero T
		return zero, ctx.Err()
	}
}

func (c *ttlCache[T]) runInflight(
	key string,
	gen uint64,
	ttl time.Duration,
	workCtx context.Context,
	call *inflightCall[T],
	fn func(context.Context) (T, error),
) {
	defer call.cancel()
	var val T
	var err error
	panicked := true
	defer func() {
		c.mu.Lock()
		if panicked {
			call.err = errors.New("inflight computation panicked")
		} else {
			call.val = val
			call.err = err
			if err == nil && workCtx.Err() == nil && !call.stale && c.gen == gen {
				c.m[key] = ttlEntry[T]{val: val, expiry: time.Now().Add(ttl)}
			}
		}
		if c.inflight[key] == call {
			delete(c.inflight, key)
		}
		close(call.done)
		c.mu.Unlock()
	}()

	val, err = fn(workCtx)
	panicked = false
}

func (c *ttlCache[T]) clear() {
	c.mu.Lock()
	c.gen++
	clear(c.m)
	for _, call := range c.inflight {
		call.stale = true
	}
	c.mu.Unlock()
}

func (c *ttlCache[T]) deleteByPrefix(prefixes ...string) {
	c.mu.Lock()
	for k := range c.m {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				delete(c.m, k)
				break
			}
		}
	}
	for k, call := range c.inflight {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				call.stale = true
				break
			}
		}
	}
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

func statsTTLForRange(timeRange string) time.Duration {
	switch timeRange {
	case "7d":
		return 15 * time.Second
	case "30d", "1y":
		return 45 * time.Second
	default: // "1h", "24h"
		return 2 * time.Second
	}
}

func statsBucketSecondsForRange(timeRange string) int {
	switch timeRange {
	case "7d", "30d":
		return 3600
	case "1y":
		return 86400
	default:
		return 60
	}
}

func vcBucketSecondsForRange(timeRange string) int {
	switch timeRange {
	case "1h":
		return 60
	case "7d", "30d", "1y":
		return 86400
	default:
		return 3600
	}
}

// NewTracker creates a new Tracker instance and initializes DB.
func NewTracker() *Tracker {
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

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA cache_size=-32000;",
		"PRAGMA temp_store=MEMORY;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			log.Printf("Failed to set %q: %v", pragma, err)
		}
	}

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
		keyIDs:            make(map[string]uint32, 64),
		rollups:           make(map[string]*schemaRollup),
		stopCh:            make(chan struct{}),
		statsCache:        newTTLCache[Stats](),
		vcStatsCache:      newTTLCache[VideoCallStats](),
		calendarCache:     newTTLCache[[]TimePoint](),
		heatmapCache:      newTTLCache[[]HeatmapPoint](),
	}
	t.dbMu.init()

	// Warm local rollup, create initial views once, and attach any existing peer DBs.
	_, _ = t.ensureSchemaRollupLocked(context.Background(), "main", "")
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
		t.closed = true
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

func (t *Tracker) invalidateLiveRangeCaches() {
	t.statsCache.deleteByPrefix("1h|", "24h|")
	t.vcStatsCache.deleteByPrefix("1h|", "24h|")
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
	if t.closed {
		return
	}
	t.refreshAttachedLocked()
}

func (t *Tracker) refreshAttachedLocked() {
	matches, err := filepath.Glob(filepath.Join(t.dataDir, "*.db"))
	if err != nil {
		log.Printf("Failed to glob data dir: %v", err)
		return
	}

	ownFile := t.hostname + ".db"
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
			delete(t.rollups, alias)
			changed = true
		}
	}

	// Attach new DB files (read-only usage: never write to attached peer schemas)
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
		_, _ = t.ensureSchemaRollupLocked(context.Background(), alias, path)
		changed = true
		log.Printf("Attached %s as %s", fname, alias)
	}

	if changed {
		t.publishPeersLocked()
		t.recreateViews()
		t.invalidateCaches()
	}
}

type schemaSpec struct {
	schema string
	dbPath string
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
	machines := t.machinesLocked()
	t.machinesSnap.Store(&machines)
}

func (t *Tracker) currentMachines() []string {
	if snap := t.machinesSnap.Load(); snap != nil {
		out := make([]string, len(*snap))
		copy(out, *snap)
		return out
	}
	if t.hostname != "" {
		return []string{t.hostname}
	}
	return []string{}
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

// resolveSchemasLocked strictly whitelists machine against t.hostname and t.attached.
// Untrusted strings never reach SQL identifiers; unknown values fall back to "all".
func (t *Tracker) resolveSchemasLocked(machine string) (string, []schemaSpec) {
	if machine != "" && machine != "all" {
		if machine == t.hostname {
			return t.hostname, []schemaSpec{{schema: "main"}}
		}
		for fname, alias := range t.attached {
			peer := strings.TrimSuffix(fname, ".db")
			if peer != "" && peer == machine {
				return peer, []schemaSpec{{
					schema: alias,
					dbPath: filepath.Join(t.dataDir, fname),
				}}
			}
		}
	}

	specs := make([]schemaSpec, 0, 1+len(t.attached))
	specs = append(specs, schemaSpec{schema: "main"})
	if len(t.attached) > 0 {
		fnames := make([]string, 0, len(t.attached))
		for fname := range t.attached {
			fnames = append(fnames, fname)
		}
		slices.Sort(fnames)
		for _, fname := range fnames {
			specs = append(specs, schemaSpec{
				schema: t.attached[fname],
				dbPath: filepath.Join(t.dataDir, fname),
			})
		}
	}
	return "all", specs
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

func classifyKeyFlags(key string) keyFlags {
	var f keyFlags
	if isPrintableKey(key) {
		f |= keyFlagPrintable
	}
	if isCharKey(key) {
		f |= keyFlagChar
	}
	if isSpecialKey(key) {
		f |= keyFlagSpecial
	}
	if key == "[BACKSPACE]" {
		f |= keyFlagBackspace
	}
	return f
}

func (t *Tracker) internKeyLocked(key string) uint32 {
	if id, ok := t.keyIDs[key]; ok {
		return id
	}
	id := uint32(len(t.keyNames))
	t.keyNames = append(t.keyNames, key)
	t.keyFlags = append(t.keyFlags, classifyKeyFlags(key))
	t.keyIDs[key] = id
	return id
}

func floorHour(ts int64) int64 {
	if ts >= 0 {
		return (ts / 3600) * 3600
	}
	return ((ts - 3599) / 3600) * 3600
}

func ceilHour(ts int64) int64 {
	fh := floorHour(ts)
	if fh == ts {
		return ts
	}
	return fh + 3600
}

func statFileStamp(path string) fileStatStamp {
	if path == "" {
		return fileStatStamp{}
	}
	st, err := os.Stat(path)
	if err != nil {
		return fileStatStamp{}
	}
	return fileStatStamp{
		exists:  true,
		size:    st.Size(),
		modNano: st.ModTime().UnixNano(),
	}
}

func (t *Tracker) readSchemaWatermarkLocked(ctx context.Context, schema, dbPath string) (schemaWatermark, error) {
	var wm schemaWatermark
	if schema == "main" {
		if err := t.db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&wm.totalChanges); err != nil {
			return wm, err
		}
	} else if dbPath != "" {
		wm.dbStat = statFileStamp(dbPath)
		wm.walStat = statFileStamp(dbPath + "-wal")
	}
	if err := t.db.QueryRowContext(ctx, "PRAGMA "+schema+".data_version").Scan(&wm.dataVersion); err != nil {
		return wm, err
	}
	return wm, nil
}

func (t *Tracker) ensureRollupsLocked(ctx context.Context, specs []schemaSpec) ([]*schemaRollup, error) {
	out := make([]*schemaRollup, 0, len(specs))
	for _, sp := range specs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := t.ensureSchemaRollupLocked(ctx, sp.schema, sp.dbPath)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (t *Tracker) ensureSchemaRollupLocked(ctx context.Context, schema, dbPath string) (*schemaRollup, error) {
	wm, err := t.readSchemaWatermarkLocked(ctx, schema, dbPath)
	if err != nil {
		return nil, err
	}
	if existing, ok := t.rollups[schema]; ok && existing.loaded && existing.watermark == wm {
		return existing, nil
	}

	built, err := t.loadSchemaRollupLocked(ctx, schema, dbPath, wm)
	if err != nil {
		return nil, err
	}
	t.rollups[schema] = built
	return built, nil
}

func (t *Tracker) loadSchemaRollupLocked(
	ctx context.Context,
	schema, dbPath string,
	wm schemaWatermark,
) (*schemaRollup, error) {
	r := &schemaRollup{
		schema:    schema,
		dbPath:    dbPath,
		loaded:    true,
		watermark: wm,
	}

	// 1. Single clustered scan of <schema>.keystrokes (PRIMARY KEY (minute, key_char) WITHOUT ROWID).
	rowsKS, err := t.db.QueryContext(ctx, "SELECT minute, key_char, count FROM "+schema+".keystrokes")
	if err != nil {
		return nil, err
	}

	var (
		hasMin      bool
		curMin      int64
		curMinKeys  int
		curMinAct   bool
		hasHour     bool
		curHour     int64
		hourAcc     = make([]int, len(t.keyNames)+64)
		touchedIDs  = make([]uint32, 0, 64)
		countsArena = make([]keyIDCount, 0, 1024)
		dayCur      localDayCursor
		needDaySort bool
		rowNum      int
	)

	addMinToDays := func(minute int64, keys int) {
		midUnix, _, _ := dayCur.resolve(minute)
		nDays := len(r.days)
		if nDays > 0 && r.days[nDays-1].Time == midUnix {
			r.days[nDays-1].Count += keys
		} else {
			if nDays > 0 && midUnix < r.days[nDays-1].Time {
				needDaySort = true
			}
			r.days = append(r.days, TimePoint{Time: midUnix, Count: keys})
		}
	}

	flushHour := func() {
		if !hasHour || len(touchedIDs) == 0 {
			touchedIDs = touchedIDs[:0]
			return
		}
		start := len(countsArena)
		for _, id := range touchedIDs {
			cnt := hourAcc[id]
			hourAcc[id] = 0
			if cnt != 0 {
				countsArena = append(countsArena, keyIDCount{keyID: id, count: cnt})
			}
		}
		touchedIDs = touchedIDs[:0]
		end := len(countsArena)
		if end > start {
			r.hours = append(r.hours, hourKeySlice{
				hour:   curHour,
				counts: countsArena[start:end:end],
			})
		}
	}

	for rowsKS.Next() {
		rowNum++
		if (rowNum&4095) == 0 && ctx.Err() != nil {
			rowsKS.Close()
			return nil, ctx.Err()
		}
		var minute int64
		var key string
		var count int
		if err := rowsKS.Scan(&minute, &key, &count); err != nil {
			rowsKS.Close()
			return nil, err
		}

		if !hasMin {
			hasMin = true
			curMin = minute
		} else if minute != curMin {
			r.minutes = append(r.minutes, keyMinuteEntry{
				minute: curMin,
				keys:   curMinKeys,
				active: curMinAct,
			})
			addMinToDays(curMin, curMinKeys)
			curMin = minute
			curMinKeys = 0
			curMinAct = false
		}
		curMinKeys += count
		if count > 0 {
			curMinAct = true
		}

		hr := floorHour(minute)
		if !hasHour {
			hasHour = true
			curHour = hr
		} else if hr != curHour {
			flushHour()
			curHour = hr
		}

		if count != 0 {
			id := t.internKeyLocked(key)
			if int(id) >= len(hourAcc) {
				grow := make([]int, int(id)+64-len(hourAcc))
				hourAcc = append(hourAcc, grow...)
			}
			if hourAcc[id] == 0 {
				touchedIDs = append(touchedIDs, id)
			}
			hourAcc[id] += count
		}
	}
	if err := rowsKS.Err(); err != nil {
		rowsKS.Close()
		return nil, err
	}
	rowsKS.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if hasMin {
		r.minutes = append(r.minutes, keyMinuteEntry{
			minute: curMin,
			keys:   curMinKeys,
			active: curMinAct,
		})
		addMinToDays(curMin, curMinKeys)
	}
	if needDaySort {
		byDay := make(map[int64]int, len(r.days))
		for _, pt := range r.days {
			byDay[pt.Time] += pt.Count
		}
		r.days = r.days[:0]
		for ts, cnt := range byDay {
			r.days = append(r.days, TimePoint{Time: ts, Count: cnt})
		}
		slices.SortFunc(r.days, func(a, b TimePoint) int {
			return cmp.Compare(a.Time, b.Time)
		})
	}
	if hasHour {
		flushHour()
	}

	// 2. Single clustered scan of <schema>.mouse_metrics (PRIMARY KEY (minute, metric_name) WITHOUT ROWID).
	rowsMouse, err := t.db.QueryContext(ctx, "SELECT minute, metric_name, value FROM "+schema+".mouse_metrics")
	if err != nil {
		return nil, err
	}

	var (
		hasMouseMin bool
		curMouse    mouseMinuteEntry
	)
	rowNum = 0
	for rowsMouse.Next() {
		rowNum++
		if (rowNum&4095) == 0 && ctx.Err() != nil {
			rowsMouse.Close()
			return nil, ctx.Err()
		}
		var minute int64
		var name string
		var val float64
		if err := rowsMouse.Scan(&minute, &name, &val); err != nil {
			rowsMouse.Close()
			return nil, err
		}
		if !hasMouseMin {
			hasMouseMin = true
			curMouse = mouseMinuteEntry{minute: minute}
		} else if minute != curMouse.minute {
			r.mouse = append(r.mouse, curMouse)
			curMouse = mouseMinuteEntry{minute: minute}
		}
		if val > 0 {
			curMouse.active = true
		}
		switch name {
		case "distance":
			curMouse.dist += val
		case "clicks_left":
			curMouse.clicksLeft += val
		case "clicks_right":
			curMouse.clicksRight += val
		case "scroll":
			curMouse.scroll += val
		}
	}
	if err := rowsMouse.Err(); err != nil {
		rowsMouse.Close()
		return nil, err
	}
	rowsMouse.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hasMouseMin {
		r.mouse = append(r.mouse, curMouse)
	}

	// 3. Single clustered scan of <schema>.video_calls (minute INTEGER PRIMARY KEY).
	rowsCalls, err := t.db.QueryContext(
		ctx,
		"SELECT minute, COALESCE(in_call, 0), COALESCE(camera_active, 0), COALESCE(microphone_active, 0), COALESCE(app, '') "+
			"FROM "+schema+".video_calls ORDER BY minute ASC",
	)
	if err != nil {
		return nil, err
	}
	rowNum = 0
	for rowsCalls.Next() {
		rowNum++
		if (rowNum&4095) == 0 && ctx.Err() != nil {
			rowsCalls.Close()
			return nil, ctx.Err()
		}
		var minute int64
		var inCall, cam, mic int
		var app string
		if err := rowsCalls.Scan(&minute, &inCall, &cam, &mic, &app); err != nil {
			rowsCalls.Close()
			return nil, err
		}
		r.calls = append(r.calls, callMinuteEntry{
			minute: minute,
			inCall: inCall == 1,
			cam:    cam == 1,
			mic:    mic == 1,
			app:    app,
		})
	}
	if err := rowsCalls.Err(); err != nil {
		rowsCalls.Close()
		return nil, err
	}
	rowsCalls.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return r, nil
}

func (t *Tracker) mainRollupIfSyncedLocked() *schemaRollup {
	r, ok := t.rollups["main"]
	if !ok || !r.loaded {
		return nil
	}
	wm, err := t.readSchemaWatermarkLocked(context.Background(), "main", "")
	if err != nil || wm != r.watermark {
		r.loaded = false
		return nil
	}
	return r
}

func (t *Tracker) refreshMainRollupWatermarkLocked(r *schemaRollup) {
	if r == nil {
		return
	}
	wm, err := t.readSchemaWatermarkLocked(context.Background(), "main", "")
	if err != nil {
		r.loaded = false
		return
	}
	r.watermark = wm
}

func (t *Tracker) applyKeystrokesToRollupLocked(r *schemaRollup, ks map[keystrokeBucket]int) {
	var dayCur localDayCursor
	for bucket, count := range ks {
		if count <= 0 {
			continue
		}
		// Update r.minutes
		nMin := len(r.minutes)
		if nMin == 0 || bucket.minute > r.minutes[nMin-1].minute {
			r.minutes = append(r.minutes, keyMinuteEntry{
				minute: bucket.minute,
				keys:   count,
				active: true,
			})
		} else if r.minutes[nMin-1].minute == bucket.minute {
			r.minutes[nMin-1].keys += count
			r.minutes[nMin-1].active = true
		} else {
			idx, found := slices.BinarySearchFunc(r.minutes, bucket.minute, func(e keyMinuteEntry, target int64) int {
				return cmp.Compare(e.minute, target)
			})
			if found {
				r.minutes[idx].keys += count
				r.minutes[idx].active = true
			} else {
				r.minutes = slices.Insert(r.minutes, idx, keyMinuteEntry{
					minute: bucket.minute,
					keys:   count,
					active: true,
				})
			}
		}

		// Update r.days
		midUnix, _, _ := dayCur.resolve(bucket.minute)
		nDays := len(r.days)
		if nDays == 0 || midUnix > r.days[nDays-1].Time {
			r.days = append(r.days, TimePoint{Time: midUnix, Count: count})
		} else if r.days[nDays-1].Time == midUnix {
			r.days[nDays-1].Count += count
		} else {
			idx, found := slices.BinarySearchFunc(r.days, midUnix, func(e TimePoint, target int64) int {
				return cmp.Compare(e.Time, target)
			})
			if found {
				r.days[idx].Count += count
			} else {
				r.days = slices.Insert(r.days, idx, TimePoint{Time: midUnix, Count: count})
			}
		}

		// Update r.hours
		hr := floorHour(bucket.minute)
		keyID := t.internKeyLocked(bucket.key)
		nHr := len(r.hours)
		if nHr == 0 || hr > r.hours[nHr-1].hour {
			r.hours = append(r.hours, hourKeySlice{
				hour:   hr,
				counts: []keyIDCount{{keyID: keyID, count: count}},
			})
		} else if r.hours[nHr-1].hour == hr {
			r.hours[nHr-1].counts = addKeyIDCount(r.hours[nHr-1].counts, keyID, count)
		} else {
			idx, found := slices.BinarySearchFunc(r.hours, hr, func(e hourKeySlice, target int64) int {
				return cmp.Compare(e.hour, target)
			})
			if found {
				r.hours[idx].counts = addKeyIDCount(r.hours[idx].counts, keyID, count)
			} else {
				r.hours = slices.Insert(r.hours, idx, hourKeySlice{
					hour:   hr,
					counts: []keyIDCount{{keyID: keyID, count: count}},
				})
			}
		}
	}
}

func addKeyIDCount(counts []keyIDCount, keyID uint32, count int) []keyIDCount {
	for i := range counts {
		if counts[i].keyID == keyID {
			counts[i].count += count
			return counts
		}
	}
	return append(counts, keyIDCount{keyID: keyID, count: count})
}

func applyMouseToRollup(r *schemaRollup, minute int64, ms mouseSnapshot) {
	if ms.dist <= 0 && ms.clicksLeft <= 0 && ms.clicksRight <= 0 && ms.scroll <= 0 {
		return
	}
	addTo := func(e *mouseMinuteEntry) {
		if ms.dist > 0 {
			e.dist += ms.dist
			e.active = true
		}
		if ms.clicksLeft > 0 {
			e.clicksLeft += float64(ms.clicksLeft)
			e.active = true
		}
		if ms.clicksRight > 0 {
			e.clicksRight += float64(ms.clicksRight)
			e.active = true
		}
		if ms.scroll > 0 {
			e.scroll += float64(ms.scroll)
			e.active = true
		}
	}

	n := len(r.mouse)
	if n == 0 || minute > r.mouse[n-1].minute {
		entry := mouseMinuteEntry{minute: minute}
		addTo(&entry)
		r.mouse = append(r.mouse, entry)
		return
	}
	if r.mouse[n-1].minute == minute {
		addTo(&r.mouse[n-1])
		return
	}
	idx, found := slices.BinarySearchFunc(r.mouse, minute, func(e mouseMinuteEntry, target int64) int {
		return cmp.Compare(e.minute, target)
	})
	if found {
		addTo(&r.mouse[idx])
	} else {
		entry := mouseMinuteEntry{minute: minute}
		addTo(&entry)
		r.mouse = slices.Insert(r.mouse, idx, entry)
	}
}

func applyVideoCallToRollup(r *schemaRollup, minute int64, inCall, cam, mic bool, app string) {
	mergeInto := func(e *callMinuteEntry) {
		e.inCall = e.inCall || inCall
		e.cam = e.cam || cam
		e.mic = e.mic || mic
		if app != "" {
			e.app = app
		}
	}

	n := len(r.calls)
	if n == 0 || minute > r.calls[n-1].minute {
		r.calls = append(r.calls, callMinuteEntry{
			minute: minute,
			inCall: inCall,
			cam:    cam,
			mic:    mic,
			app:    app,
		})
		return
	}
	if r.calls[n-1].minute == minute {
		mergeInto(&r.calls[n-1])
		return
	}
	idx, found := slices.BinarySearchFunc(r.calls, minute, func(e callMinuteEntry, target int64) int {
		return cmp.Compare(e.minute, target)
	})
	if found {
		mergeInto(&r.calls[idx])
	} else {
		r.calls = slices.Insert(r.calls, idx, callMinuteEntry{
			minute: minute,
			inCall: inCall,
			cam:    cam,
			mic:    mic,
			app:    app,
		})
	}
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

func (t *Tracker) hasPendingInput() bool {
	t.bufMu.Lock()
	pending := len(t.pendingKeystrokes) > 0 ||
		t.mouseDist > 0 ||
		t.mouseClicksLeft > 0 ||
		t.mouseClicksRight > 0 ||
		t.mouseScroll > 0
	t.bufMu.Unlock()
	return pending
}

func (t *Tracker) flushIfPendingContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !t.hasPendingInput() {
		return nil
	}
	if err := t.dbMu.LockContext(ctx); err != nil {
		return err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return errTrackerClosed
	}
	t.flushLocked()
	return nil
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
			if t.hasPendingInput() {
				t.Flush()
			}
		}
	}
}

func (t *Tracker) Flush() {
	if !t.hasPendingInput() {
		return
	}
	t.dbMu.Lock()
	defer t.dbMu.Unlock()
	if t.closed {
		return
	}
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

	hasKS := len(ks) > 0
	hasMS := ms.dist > 0 || ms.clicksLeft > 0 || ms.clicksRight > 0 || ms.scroll > 0
	if !hasKS && !hasMS {
		return
	}

	syncedRollup := t.mainRollupIfSyncedLocked()

	ksOK := true
	if hasKS {
		ksOK = t.flushKeystrokesLocked(ks)
	}
	var mouseBucket int64
	msOK := true
	if hasMS {
		mouseBucket, msOK = t.flushMouseLocked(ms)
	}

	if syncedRollup != nil {
		if ksOK && msOK {
			if hasKS {
				t.applyKeystrokesToRollupLocked(syncedRollup, ks)
			}
			if hasMS {
				applyMouseToRollup(syncedRollup, mouseBucket, ms)
			}
			t.refreshMainRollupWatermarkLocked(syncedRollup)
		} else {
			syncedRollup.loaded = false
		}
	}

	if (hasKS && ksOK) || (hasMS && msOK) {
		t.invalidateLiveRangeCaches()
	}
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

func (t *Tracker) flushKeystrokesLocked(ks map[keystrokeBucket]int) bool {
	if len(ks) == 0 {
		return true
	}

	tx, err := t.db.Begin()
	if err != nil {
		log.Printf("Failed to begin keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return false
	}

	stmt, err := tx.Prepare(`
		INSERT INTO keystrokes (minute, key_char, count) VALUES (?, ?, ?)
		ON CONFLICT(minute, key_char) DO UPDATE SET count = count + excluded.count
	`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to prepare keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return false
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
			return false
		}
		total += count
	}

	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to close keystroke flush statement: %v", err)
		t.restoreKeystrokes(ks)
		return false
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit keystroke flush: %v", err)
		t.restoreKeystrokes(ks)
		return false
	}

	if total > 0 {
		keystrokesTotal.Add(float64(total))
	}
	return true
}

func (t *Tracker) flushMouseLocked(ms mouseSnapshot) (int64, bool) {
	if ms.dist <= 0 && ms.clicksLeft <= 0 && ms.clicksRight <= 0 && ms.scroll <= 0 {
		return 0, true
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
		return bucket, false
	}

	stmt, err := tx.Prepare(`
		INSERT INTO mouse_metrics (minute, metric_name, value) VALUES (?, ?, ?)
		ON CONFLICT(minute, metric_name) DO UPDATE SET value = value + excluded.value
	`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to prepare mouse flush: %v", err)
		t.restoreMouse(ms)
		return bucket, false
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
			return bucket, false
		}
	}

	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		log.Printf("Failed to close mouse flush statement: %v", err)
		t.restoreMouse(ms)
		return bucket, false
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit mouse flush: %v", err)
		t.restoreMouse(ms)
		return bucket, false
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
	return bucket, true
}

// localDayCursor converts monotonically non-decreasing Unix timestamps to local
// calendar midnight, hour (0..23), and weekday (0..6) without invoking SQLite
// strftime(..., 'localtime') per row. Days with a DST transition fall back to
// Go's time.Local lookup per minute so DST offsets remain 100% exact.
type localDayCursor struct {
	valid      bool
	dayStart   int64
	dayEnd     int64
	dow        int
	uniform24h bool
}

func (c *localDayCursor) resolve(ts int64) (midnightUnix int64, hour int, dow int) {
	if c.valid && ts >= c.dayStart && ts < c.dayEnd {
		if c.uniform24h {
			return c.dayStart, int((ts - c.dayStart) / 3600), c.dow
		}
		tm := time.Unix(ts, 0).In(time.Local)
		return c.dayStart, tm.Hour(), c.dow
	}
	tm := time.Unix(ts, 0).In(time.Local)
	y, m, d := tm.Date()
	mid := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	nextMid := time.Date(y, m, d+1, 0, 0, 0, 0, time.Local)
	_, off0 := mid.Zone()
	_, off1 := nextMid.Zone()
	c.dayStart = mid.Unix()
	c.dayEnd = nextMid.Unix()
	c.dow = int(mid.Weekday())
	c.uniform24h = (c.dayEnd-c.dayStart == 86400) && (off0 == off1)
	c.valid = true
	if c.uniform24h && ts >= c.dayStart && ts < c.dayEnd {
		return c.dayStart, int((ts - c.dayStart) / 3600), c.dow
	}
	return c.dayStart, tm.Hour(), int(tm.Weekday())
}

func lowerBoundKeyMinutes(s []keyMinuteEntry, startTime int64) int {
	idx, _ := slices.BinarySearchFunc(s, startTime, func(e keyMinuteEntry, target int64) int {
		return cmp.Compare(e.minute, target)
	})
	return idx
}

func lowerBoundHours(s []hourKeySlice, startHour int64) int {
	idx, _ := slices.BinarySearchFunc(s, startHour, func(e hourKeySlice, target int64) int {
		return cmp.Compare(e.hour, target)
	})
	return idx
}

func lowerBoundMouseMinutes(s []mouseMinuteEntry, startTime int64) int {
	idx, _ := slices.BinarySearchFunc(s, startTime, func(e mouseMinuteEntry, target int64) int {
		return cmp.Compare(e.minute, target)
	})
	return idx
}

func lowerBoundCallMinutes(s []callMinuteEntry, startTime int64) int {
	idx, _ := slices.BinarySearchFunc(s, startTime, func(e callMinuteEntry, target int64) int {
		return cmp.Compare(e.minute, target)
	})
	return idx
}

type schemaCursor struct {
	r       *schemaRollup
	kIdx    int
	mIdx    int
	cIdx    int
	nextMin int64
}

func (c *schemaCursor) updateNext(includeCalls bool) {
	nm := int64(math.MaxInt64)
	if c.kIdx < len(c.r.minutes) {
		nm = c.r.minutes[c.kIdx].minute
	}
	if c.mIdx < len(c.r.mouse) && c.r.mouse[c.mIdx].minute < nm {
		nm = c.r.mouse[c.mIdx].minute
	}
	if includeCalls && c.cIdx < len(c.r.calls) && c.r.calls[c.cIdx].minute < nm {
		nm = c.r.calls[c.cIdx].minute
	}
	c.nextMin = nm
}

func newSchemaCursors(rollups []*schemaRollup, startTime int64, includeCalls bool) []schemaCursor {
	cursors := make([]schemaCursor, len(rollups))
	for i, r := range rollups {
		cIdx := 0
		if includeCalls {
			cIdx = lowerBoundCallMinutes(r.calls, startTime)
		}
		sc := schemaCursor{
			r:    r,
			kIdx: lowerBoundKeyMinutes(r.minutes, startTime),
			mIdx: lowerBoundMouseMinutes(r.mouse, startTime),
			cIdx: cIdx,
		}
		sc.updateNext(includeCalls)
		cursors[i] = sc
	}
	return cursors
}

func lowerBoundDays(s []TimePoint, startDay int64) int {
	idx, _ := slices.BinarySearchFunc(s, startDay, func(e TimePoint, target int64) int {
		return cmp.Compare(e.Time, target)
	})
	return idx
}

func (t *Tracker) GetMenuStats() MenuStats {
	_ = t.flushIfPendingContext(context.Background())

	t.dbMu.Lock()
	defer t.dbMu.Unlock()

	stats := MenuStats{
		Mouse: MouseStats{
			History:       make([]TimePoint, 0),
			ClicksHistory: make([]TimePoint, 0),
		},
	}
	if t.closed {
		return stats
	}

	_, specs := t.resolveSchemasLocked("all")
	rollups, err := t.ensureRollupsLocked(context.Background(), specs)
	if err != nil {
		return stats
	}

	now := time.Now()
	nowUnix := now.Unix()
	startTime := now.Add(-24 * time.Hour).Unix()

	cursors := newSchemaCursors(rollups, startTime, false)
	var sumLeft, sumRight, sumScroll, sumDist float64

	for len(cursors) > 0 {
		nextMin := cursors[0].nextMin
		for i := 1; i < len(cursors); i++ {
			if cursors[i].nextMin < nextMin {
				nextMin = cursors[i].nextMin
			}
		}
		if nextMin == math.MaxInt64 {
			break
		}

		minKeys := 0
		for i := range cursors {
			c := &cursors[i]
			if c.nextMin != nextMin {
				continue
			}
			if c.kIdx < len(c.r.minutes) && c.r.minutes[c.kIdx].minute == nextMin {
				minKeys += c.r.minutes[c.kIdx].keys
				c.kIdx++
			}
			if c.mIdx < len(c.r.mouse) && c.r.mouse[c.mIdx].minute == nextMin {
				me := c.r.mouse[c.mIdx]
				sumLeft += me.clicksLeft
				sumRight += me.clicksRight
				sumScroll += me.scroll
				sumDist += me.dist
				c.mIdx++
			}
			c.updateNext(false)
		}

		if minKeys > 0 {
			stats.Total += minKeys
			stats.KPM.ActiveMinutes++
			if minKeys > stats.KPM.Max {
				stats.KPM.Max = minKeys
			}
		}
	}

	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes
	if stats.KPM.ActiveMinutes > 0 {
		stats.KPM.ActiveAvg = float64(stats.Total) / float64(stats.KPM.ActiveMinutes)
	}

	stats.Mouse.ClicksLeft = int(sumLeft)
	stats.Mouse.ClicksRight = int(sumRight)
	stats.Mouse.Scroll = int(sumScroll)
	stats.Mouse.Distance = sumDist
	return stats
}

func (t *Tracker) emptyStats(timeRange, effectiveMachine string) Stats {
	return Stats{
		LocalMachine:         t.hostname,
		Machines:             t.currentMachines(),
		SelectedMachine:      effectiveMachine,
		HistoryBucketSeconds: statsBucketSecondsForRange(timeRange),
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
}

// GetStats returns dashboard statistics across all machines for the given range.
func (t *Tracker) GetStats(timeRange string) Stats {
	return t.GetStatsContext(context.Background(), timeRange, "all", true)
}

// GetStatsForMachine returns dashboard statistics filtered by machine (or "all").
func (t *Tracker) GetStatsForMachine(timeRange, machine string) Stats {
	return t.GetStatsContext(context.Background(), timeRange, machine, true)
}

// GetStatsContext returns dashboard statistics filtered by machine (or "all"),
// honoring ctx cancellation and optionally omitting the 365-day calendar series.
func (t *Tracker) GetStatsContext(ctx context.Context, timeRange, machine string, includeCalendar bool) Stats {
	if ctx == nil {
		ctx = context.Background()
	}
	timeRange = normalizeRange(timeRange, "1h")
	effectiveMachine := t.normalizeMachine(machine)

	if err := t.flushIfPendingContext(ctx); err != nil {
		return t.emptyStats(timeRange, effectiveMachine)
	}

	cacheKey := timeRange + "|" + effectiveMachine
	ttl := statsTTLForRange(timeRange)
	stats, err := t.statsCache.getOrComputeContext(ctx, cacheKey, ttl, func(workCtx context.Context) (Stats, error) {
		return t.computeStatsContext(workCtx, timeRange, effectiveMachine)
	})
	if err != nil {
		return t.emptyStats(timeRange, effectiveMachine)
	}

	if includeCalendar {
		cal, err := t.calendarCache.getOrComputeContext(ctx, "calendar|"+effectiveMachine, time.Minute, func(workCtx context.Context) ([]TimePoint, error) {
			return t.computeCalendarContext(workCtx, effectiveMachine)
		})
		if err != nil {
			return t.emptyStats(timeRange, effectiveMachine)
		}
		stats.Calendar = cal
	} else {
		stats.Calendar = make([]TimePoint, 0)
	}

	return stats
}

func (t *Tracker) computeStatsContext(ctx context.Context, timeRange, machine string) (Stats, error) {
	timeRange = normalizeRange(timeRange, "1h")
	if err := t.flushIfPendingContext(ctx); err != nil {
		return Stats{}, err
	}

	if err := t.dbMu.LockContext(ctx); err != nil {
		return Stats{}, err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return Stats{}, errTrackerClosed
	}

	effectiveMachine, specs := t.resolveSchemasLocked(machine)
	rollups, err := t.ensureRollupsLocked(ctx, specs)
	if err != nil {
		return Stats{}, err
	}

	now := time.Now()
	nowUnix := now.Unix()

	var startTime int64
	var groupBySeconds int64
	var points int
	var historyBucketSeconds int

	switch timeRange {
	case "24h":
		startTime = now.Add(-24 * time.Hour).Unix()
		groupBySeconds = 60
		points = 24 * 60
		historyBucketSeconds = 60
	case "7d":
		startTime = now.Add(-7 * 24 * time.Hour).Unix()
		groupBySeconds = 3600
		points = 7 * 24
		historyBucketSeconds = 3600
	case "30d":
		startTime = now.Add(-30 * 24 * time.Hour).Unix()
		groupBySeconds = 3600
		points = 30 * 24
		historyBucketSeconds = 3600
	case "1y":
		startTime = now.AddDate(-1, 0, 0).Unix()
		historyBucketSeconds = 86400
	default: // "1h"
		startTime = now.Add(-60 * time.Minute).Unix()
		groupBySeconds = 60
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

	// 1. Keystroke Total, TopKeys / TopCharKeys / TopSpecialKeys, and TypingStats
	// via hourly rollup + at most one partial boundary hour (< 60 minutes) from SQLite.
	boundaryHour := ceilHour(startTime)
	totalsByID := make([]int, len(t.keyNames))

	for _, r := range rollups {
		if startTime < boundaryHour {
			kStart := lowerBoundKeyMinutes(r.minutes, startTime)
			if kStart < len(r.minutes) && r.minutes[kStart].minute < boundaryHour {
				rows, err := t.db.QueryContext(
					ctx,
					"SELECT key_char, SUM(count) FROM "+r.schema+".keystrokes WHERE minute >= ? AND minute < ? GROUP BY key_char",
					startTime, boundaryHour,
				)
				if err != nil {
					return Stats{}, err
				}
				for rows.Next() {
					var key string
					var cnt int
					if err := rows.Scan(&key, &cnt); err != nil {
						rows.Close()
						return Stats{}, err
					}
					if cnt != 0 {
						id := t.internKeyLocked(key)
						if int(id) >= len(totalsByID) {
							totalsByID = append(totalsByID, make([]int, int(id)+1-len(totalsByID))...)
						}
						totalsByID[id] += cnt
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return Stats{}, err
				}
				rows.Close()
			}
		}

		for hIdx := lowerBoundHours(r.hours, boundaryHour); hIdx < len(r.hours); hIdx++ {
			for _, kc := range r.hours[hIdx].counts {
				totalsByID[kc.keyID] += kc.count
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return Stats{}, err
	}

	nonZeroKeys := make([]KeyCount, 0, len(totalsByID))
	for id, cnt := range totalsByID {
		if cnt <= 0 {
			continue
		}
		stats.Total += cnt
		flags := t.keyFlags[id]
		if flags&keyFlagBackspace != 0 {
			stats.Typing.Backspaces += cnt
		}
		if flags&keyFlagPrintable != 0 {
			stats.Typing.PrintableChars += cnt
		}
		nonZeroKeys = append(nonZeroKeys, KeyCount{
			Key:   t.keyNames[id],
			Count: cnt,
		})
	}

	slices.SortFunc(nonZeroKeys, func(a, b KeyCount) int {
		if a.Count != b.Count {
			return cmp.Compare(b.Count, a.Count)
		}
		return cmp.Compare(a.Key, b.Key)
	})

	for _, kc := range nonZeroKeys {
		if len(stats.TopKeys) < 10 {
			stats.TopKeys = append(stats.TopKeys, kc)
		}
		flags := t.keyFlags[t.keyIDs[kc.Key]]
		if flags&keyFlagChar != 0 {
			if len(stats.TopCharKeys) < 10 {
				stats.TopCharKeys = append(stats.TopCharKeys, kc)
			}
		} else if flags&keyFlagSpecial != 0 {
			if len(stats.TopSpecialKeys) < 10 {
				stats.TopSpecialKeys = append(stats.TopSpecialKeys, kc)
			}
		}
	}

	if stats.Typing.Backspaces > 0 {
		stats.Typing.CharsPerBackspace = float64(stats.Typing.PrintableChars) / float64(stats.Typing.Backspaces)
	}

	// 2. Prepare continuous bucket timestamps for History, Mouse.History, and Mouse.ClicksHistory.
	var bucketTimes []int64
	isOneYear := timeRange == "1y"
	if isOneYear {
		todayMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		startLocal := time.Unix(startTime, 0).In(time.Local)
		firstMidnight := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.Local)
		bucketTimes = make([]int64, 0, 367)
		for d := firstMidnight; !d.After(todayMidnight); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
			bucketTimes = append(bucketTimes, d.Unix())
		}
	} else {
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

	numBuckets := len(bucketTimes)
	histCounts := make([]int, numBuckets)
	mouseDistBuckets := make([]float64, numBuckets)
	mouseClickBuckets := make([]float64, numBuckets)

	var firstFixedBucket, lastFixedBucket int64
	if !isOneYear && numBuckets > 0 {
		firstFixedBucket = bucketTimes[0]
		lastFixedBucket = bucketTimes[numBuckets-1]
	}

	// 3. Unified k-way stream merge across all target schemas and tables for:
	// - Keystroke History + KPM (Max, ActiveMinutes, ActiveAvg)
	// - Mouse Totals + Mouse.History + Mouse.ClicksHistory
	// - ActiveMinutes + BusiestHour + BusiestDay (deduplicated across keys/mouse/calls & peers)
	// - CallMinutes + AvgCallMinutesPerDay (deduplicated across peers)
	cursors := newSchemaCursors(rollups, startTime, true)
	var (
		dayCur           localDayCursor
		cachedMidUnix    int64 = math.MinInt64
		cachedMidIdx     int   = -1
		sumClicksLeft    float64
		sumClicksRight   float64
		sumScroll        float64
		sumDist          float64
		hourCounts       [24]int
		dayCounts        [7]int
		totalActiveMins  int
		totalCallMinutes int
		iter             int
	)

	for len(cursors) > 0 {
		iter++
		if (iter&4095) == 0 && ctx.Err() != nil {
			return Stats{}, ctx.Err()
		}

		nextMin := cursors[0].nextMin
		for i := 1; i < len(cursors); i++ {
			if cursors[i].nextMin < nextMin {
				nextMin = cursors[i].nextMin
			}
		}
		if nextMin == math.MaxInt64 {
			break
		}

		var (
			minKeys        int
			keyActive      bool
			minDist        float64
			minClicks      float64
			mouseActive    bool
			callActive     bool
			hadMouseBucket bool
		)

		for i := range cursors {
			c := &cursors[i]
			if c.nextMin != nextMin {
				continue
			}
			if c.kIdx < len(c.r.minutes) && c.r.minutes[c.kIdx].minute == nextMin {
				ke := c.r.minutes[c.kIdx]
				minKeys += ke.keys
				if ke.active {
					keyActive = true
				}
				c.kIdx++
			}
			if c.mIdx < len(c.r.mouse) && c.r.mouse[c.mIdx].minute == nextMin {
				me := c.r.mouse[c.mIdx]
				minDist += me.dist
				minClicks += me.clicksLeft + me.clicksRight
				sumDist += me.dist
				sumClicksLeft += me.clicksLeft
				sumClicksRight += me.clicksRight
				sumScroll += me.scroll
				if me.active {
					mouseActive = true
				}
				hadMouseBucket = true
				c.mIdx++
			}
			if c.cIdx < len(c.r.calls) && c.r.calls[c.cIdx].minute == nextMin {
				ce := c.r.calls[c.cIdx]
				if ce.inCall {
					callActive = true
				}
				c.cIdx++
			}
			c.updateNext(true)
		}

		isActive := keyActive || mouseActive || callActive
		var midUnix int64
		var hour, dow int
		if isOneYear || isActive {
			if dayCur.valid && nextMin >= dayCur.dayStart && nextMin < dayCur.dayEnd && dayCur.uniform24h {
				midUnix = dayCur.dayStart
				hour = int((nextMin - dayCur.dayStart) / 3600)
				dow = dayCur.dow
			} else {
				midUnix, hour, dow = dayCur.resolve(nextMin)
			}
		}

		if minKeys > 0 {
			stats.KPM.ActiveMinutes++
			if minKeys > stats.KPM.Max {
				stats.KPM.Max = minKeys
			}
		}

		if (minKeys != 0 || hadMouseBucket) && numBuckets > 0 {
			var bIdx int
			if isOneYear {
				if midUnix == cachedMidUnix {
					bIdx = cachedMidIdx
				} else if cachedMidIdx >= 0 && cachedMidIdx+1 < numBuckets && bucketTimes[cachedMidIdx+1] == midUnix {
					cachedMidUnix = midUnix
					cachedMidIdx++
					bIdx = cachedMidIdx
				} else {
					idx, found := slices.BinarySearch(bucketTimes, midUnix)
					cachedMidUnix = midUnix
					if found {
						cachedMidIdx = idx
					} else {
						cachedMidIdx = -1
					}
					bIdx = cachedMidIdx
				}
			} else {
				b := (nextMin / groupBySeconds) * groupBySeconds
				if b < firstFixedBucket || b > lastFixedBucket {
					bIdx = -1
				} else {
					bIdx = int((b - firstFixedBucket) / groupBySeconds)
				}
			}
			if bIdx >= 0 {
				histCounts[bIdx] += minKeys
				mouseDistBuckets[bIdx] += minDist
				mouseClickBuckets[bIdx] += minClicks
			}
		}

		if callActive {
			totalCallMinutes++
		}

		if isActive {
			hourCounts[hour]++
			dayCounts[dow]++
			totalActiveMins++
		}
	}

	stats.History = make([]TimePoint, numBuckets)
	stats.Mouse.History = make([]TimePoint, numBuckets)
	stats.Mouse.ClicksHistory = make([]TimePoint, numBuckets)
	for i, ts := range bucketTimes {
		stats.History[i] = TimePoint{Time: ts, Count: histCounts[i]}
		stats.Mouse.History[i] = TimePoint{Time: ts, Count: int(math.Round(mouseDistBuckets[i]))}
		stats.Mouse.ClicksHistory[i] = TimePoint{Time: ts, Count: int(math.Round(mouseClickBuckets[i]))}
	}

	stats.Mouse.ClicksLeft = int(math.Round(sumClicksLeft))
	stats.Mouse.ClicksRight = int(math.Round(sumClicksRight))
	stats.Mouse.Scroll = int(math.Round(sumScroll))
	stats.Mouse.Distance = sumDist

	minutes := float64(nowUnix-startTime) / 60.0
	if minutes < 1 {
		minutes = 1
	}
	stats.KPM.Avg = float64(stats.Total) / minutes
	if stats.KPM.ActiveMinutes > 0 {
		stats.KPM.ActiveAvg = float64(stats.Total) / float64(stats.KPM.ActiveMinutes)
	}

	stats.ActiveMinutes = totalActiveMins
	if totalActiveMins > 0 {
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

	stats.CallMinutes = totalCallMinutes
	days := float64(nowUnix-startTime) / 86400.0
	if days < 1 {
		days = 1
	}
	stats.AvgCallMinutesPerDay = float64(totalCallMinutes) / days

	return stats, nil
}

func (t *Tracker) computeCalendarContext(ctx context.Context, machine string) ([]TimePoint, error) {
	if err := t.flushIfPendingContext(ctx); err != nil {
		return nil, err
	}
	if err := t.dbMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return nil, errTrackerClosed
	}

	_, specs := t.resolveSchemasLocked(machine)
	rollups, err := t.ensureRollupsLocked(ctx, specs)
	if err != nil {
		return nil, err
	}

	calendarStart := time.Now().AddDate(0, 0, -365).Unix()
	startLocal := time.Unix(calendarStart, 0).In(time.Local)
	nextDayMid := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day()+1, 0, 0, 0, 0, time.Local).Unix()

	byDay := make(map[int64]int, 368)
	var dayCur localDayCursor

	for _, r := range rollups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Partial first day [calendarStart, nextDayMid)
		for kIdx := lowerBoundKeyMinutes(r.minutes, calendarStart); kIdx < len(r.minutes); kIdx++ {
			ke := r.minutes[kIdx]
			if ke.minute >= nextDayMid {
				break
			}
			midUnix, _, _ := dayCur.resolve(ke.minute)
			byDay[midUnix] += ke.keys
		}
		// Full remaining days >= nextDayMid from pre-aggregated daily rollup
		for dIdx := lowerBoundDays(r.days, nextDayMid); dIdx < len(r.days); dIdx++ {
			dp := r.days[dIdx]
			byDay[dp.Time] += dp.Count
		}
	}

	calendar := make([]TimePoint, 0, len(byDay))
	for ts, cnt := range byDay {
		calendar = append(calendar, TimePoint{Time: ts, Count: cnt})
	}
	slices.SortFunc(calendar, func(a, b TimePoint) int {
		return cmp.Compare(a.Time, b.Time)
	})

	return calendar, nil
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
	return t.GetHeatmapContext(context.Background(), "all")
}

// GetHeatmapForMachine returns the last-366-days activity heatmap filtered by machine (or "all"), sorted by Timestamp.
func (t *Tracker) GetHeatmapForMachine(machine string) []HeatmapPoint {
	return t.GetHeatmapContext(context.Background(), machine)
}

// GetHeatmapContext returns the last-366-days activity heatmap filtered by machine (or "all"),
// honoring ctx cancellation and sorted by Timestamp.
func (t *Tracker) GetHeatmapContext(ctx context.Context, machine string) []HeatmapPoint {
	if ctx == nil {
		ctx = context.Background()
	}
	effectiveMachine := t.normalizeMachine(machine)
	if err := t.flushIfPendingContext(ctx); err != nil {
		return []HeatmapPoint{}
	}
	res, err := t.heatmapCache.getOrComputeContext(ctx, "keystrokes|"+effectiveMachine, 30*time.Second, func(workCtx context.Context) ([]HeatmapPoint, error) {
		return t.computeHeatmapContext(workCtx, effectiveMachine)
	})
	if err != nil || res == nil {
		return []HeatmapPoint{}
	}
	return res
}

func (t *Tracker) computeHeatmapContext(ctx context.Context, machine string) ([]HeatmapPoint, error) {
	if err := t.flushIfPendingContext(ctx); err != nil {
		return nil, err
	}
	if err := t.dbMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return nil, errTrackerClosed
	}

	_, specs := t.resolveSchemasLocked(machine)
	rollups, err := t.ensureRollupsLocked(ctx, specs)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().AddDate(-1, 0, -1).Unix()
	cursors := newSchemaCursors(rollups, cutoff, false)
	result := make([]HeatmapPoint, 0, 1024)
	iter := 0

	for len(cursors) > 0 {
		iter++
		if (iter&4095) == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		nextMin := cursors[0].nextMin
		for i := 1; i < len(cursors); i++ {
			if cursors[i].nextMin < nextMin {
				nextMin = cursors[i].nextMin
			}
		}
		if nextMin == math.MaxInt64 {
			break
		}

		keysSum := 0
		distSum := 0.0
		for i := range cursors {
			c := &cursors[i]
			if c.nextMin != nextMin {
				continue
			}
			if c.kIdx < len(c.r.minutes) && c.r.minutes[c.kIdx].minute == nextMin {
				keysSum += c.r.minutes[c.kIdx].keys
				c.kIdx++
			}
			if c.mIdx < len(c.r.mouse) && c.r.mouse[c.mIdx].minute == nextMin {
				distSum += c.r.mouse[c.mIdx].dist
				c.mIdx++
			}
			c.updateNext(false)
		}
		if keysSum < 0 {
			keysSum = 0
		}
		if distSum < 0 {
			distSum = 0
		}
		val := float64(keysSum) + distSum/100.0
		if val > 0 {
			result = append(result, HeatmapPoint{
				Timestamp: nextMin,
				Value:     val,
				Keys:      keysSum,
				MousePx:   distSum,
			})
		}
	}

	return result, nil
}

// TrackVideoCall records the current video call state and updates Prometheus gauges.
func (t *Tracker) TrackVideoCall(inCall, cameraActive, micActive bool, app string) {
	videoCallInCall.Set(float64(boolToInt(inCall)))
	videoCallCameraActive.Set(float64(boolToInt(cameraActive)))
	videoCallMicrophoneActive.Set(float64(boolToInt(micActive)))

	if !inCall {
		return
	}

	t.dbMu.Lock()
	defer t.dbMu.Unlock()
	if t.closed {
		return
	}

	syncedRollup := t.mainRollupIfSyncedLocked()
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
		if syncedRollup != nil {
			syncedRollup.loaded = false
		}
		return
	}

	if syncedRollup != nil {
		applyVideoCallToRollup(syncedRollup, bucket, inCall, cameraActive, micActive, app)
		t.refreshMainRollupWatermarkLocked(syncedRollup)
	}
	t.invalidateLiveRangeCaches()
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

func emptyVideoCallStats(timeRange string) VideoCallStats {
	return VideoCallStats{
		AppBreakdown:  make([]AppCallStats, 0),
		DailyMinutes:  make([]TimePoint, 0),
		BucketMinutes: make([]TimePoint, 0),
		BucketSeconds: vcBucketSecondsForRange(timeRange),
		Heatmap:       make([]HeatmapPoint, 0),
	}
}

// GetVideoCallStats returns video call statistics across all machines for the given time range.
func (t *Tracker) GetVideoCallStats(timeRange string) VideoCallStats {
	return t.GetVideoCallStatsContext(context.Background(), timeRange, "all")
}

// GetVideoCallStatsForMachine returns video call statistics filtered by machine (or "all").
func (t *Tracker) GetVideoCallStatsForMachine(timeRange, machine string) VideoCallStats {
	return t.GetVideoCallStatsContext(context.Background(), timeRange, machine)
}

// GetVideoCallStatsContext returns video call statistics filtered by machine (or "all"),
// honoring ctx cancellation.
func (t *Tracker) GetVideoCallStatsContext(ctx context.Context, timeRange, machine string) VideoCallStats {
	if ctx == nil {
		ctx = context.Background()
	}
	timeRange = normalizeRange(timeRange, "24h")
	effectiveMachine := t.normalizeMachine(machine)
	cacheKey := timeRange + "|" + effectiveMachine
	ttl := statsTTLForRange(timeRange)
	stats, err := t.vcStatsCache.getOrComputeContext(ctx, cacheKey, ttl, func(workCtx context.Context) (VideoCallStats, error) {
		return t.computeVideoCallStatsContext(workCtx, timeRange, effectiveMachine)
	})
	if err != nil {
		return emptyVideoCallStats(timeRange)
	}
	return stats
}

func (t *Tracker) computeVideoCallStatsContext(ctx context.Context, timeRange, machine string) (VideoCallStats, error) {
	timeRange = normalizeRange(timeRange, "24h")
	if err := t.dbMu.LockContext(ctx); err != nil {
		return VideoCallStats{}, err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return VideoCallStats{}, errTrackerClosed
	}

	_, specs := t.resolveSchemasLocked(machine)
	rollups, err := t.ensureRollupsLocked(ctx, specs)
	if err != nil {
		return VideoCallStats{}, err
	}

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

	stats := emptyVideoCallStats(timeRange)
	stats.BucketSeconds = bucketSeconds

	cIdxs := make([]int, len(rollups))
	for i, r := range rollups {
		cIdxs[i] = lowerBoundCallMinutes(r.calls, startTime)
	}

	appCounts := make(map[string]int)
	dailyMap := make(map[int64]int)
	step := int64(bucketSeconds)
	var bucketMap map[int64]int
	if bucketSeconds != 86400 {
		bucketMap = make(map[int64]int)
	}

	var (
		dayCur      localDayCursor
		hasPrevCall bool
		prevCallMin int64
		needDaySort bool
		iter        int
	)

	// Single deduplicated forward pass over sorted video_calls across all target schemas.
	for {
		iter++
		if (iter&4095) == 0 && ctx.Err() != nil {
			return VideoCallStats{}, ctx.Err()
		}

		var nextMin int64 = math.MaxInt64
		for i, r := range rollups {
			if cIdxs[i] < len(r.calls) && r.calls[cIdxs[i]].minute < nextMin {
				nextMin = r.calls[cIdxs[i]].minute
			}
		}
		if nextMin == math.MaxInt64 {
			break
		}

		var (
			inCall    bool
			cam       bool
			mic       bool
			mergedApp string
		)
		for i, r := range rollups {
			if cIdxs[i] < len(r.calls) && r.calls[cIdxs[i]].minute == nextMin {
				ce := r.calls[cIdxs[i]]
				inCall = inCall || ce.inCall
				cam = cam || ce.cam
				mic = mic || ce.mic
				if ce.app != "" && (mergedApp == "" || ce.app > mergedApp) {
					mergedApp = ce.app
				}
				cIdxs[i]++
			}
		}

		if cam {
			stats.CameraMinutes++
		}
		if mic {
			stats.MicrophoneMinutes++
		}
		if !inCall {
			continue
		}

		stats.TotalMinutes++
		if !hasPrevCall || nextMin-prevCallMin > 300 {
			stats.TotalCalls++
		}
		hasPrevCall = true
		prevCallMin = nextMin

		if mergedApp != "" {
			appCounts[mergedApp]++
		}

		midUnix, _, _ := dayCur.resolve(nextMin)
		dailyMap[midUnix]++
		nDaily := len(stats.DailyMinutes)
		if nDaily > 0 && stats.DailyMinutes[nDaily-1].Time == midUnix {
			stats.DailyMinutes[nDaily-1].Count++
		} else {
			if nDaily > 0 && midUnix < stats.DailyMinutes[nDaily-1].Time {
				needDaySort = true
			}
			stats.DailyMinutes = append(stats.DailyMinutes, TimePoint{Time: midUnix, Count: 1})
		}

		if bucketSeconds != 86400 {
			b := (nextMin / step) * step
			bucketMap[b]++
		}
	}

	if needDaySort {
		stats.DailyMinutes = stats.DailyMinutes[:0]
		for ts, cnt := range dailyMap {
			stats.DailyMinutes = append(stats.DailyMinutes, TimePoint{Time: ts, Count: cnt})
		}
		slices.SortFunc(stats.DailyMinutes, func(a, b TimePoint) int {
			return cmp.Compare(a.Time, b.Time)
		})
	}

	if len(appCounts) > 0 {
		stats.AppBreakdown = make([]AppCallStats, 0, len(appCounts))
		for app, mins := range appCounts {
			stats.AppBreakdown = append(stats.AppBreakdown, AppCallStats{App: app, Minutes: mins})
		}
		slices.SortFunc(stats.AppBreakdown, func(a, b AppCallStats) int {
			if a.Minutes != b.Minutes {
				return cmp.Compare(b.Minutes, a.Minutes)
			}
			return cmp.Compare(a.App, b.App)
		})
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
		nowBucket := (nowUnix / step) * step
		var firstBucket int64
		if step == 60 {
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

	return stats, nil
}

// GetVideoCallHeatmap returns last-366-days call heatmap data across all machines, sorted by Timestamp.
func (t *Tracker) GetVideoCallHeatmap() []HeatmapPoint {
	return t.GetVideoCallHeatmapContext(context.Background(), "all")
}

// GetVideoCallHeatmapForMachine returns last-366-days call heatmap data filtered by machine (or "all"), sorted by Timestamp.
func (t *Tracker) GetVideoCallHeatmapForMachine(machine string) []HeatmapPoint {
	return t.GetVideoCallHeatmapContext(context.Background(), machine)
}

// GetVideoCallHeatmapContext returns last-366-days call heatmap data filtered by machine (or "all"),
// honoring ctx cancellation and sorted by Timestamp.
func (t *Tracker) GetVideoCallHeatmapContext(ctx context.Context, machine string) []HeatmapPoint {
	if ctx == nil {
		ctx = context.Background()
	}
	effectiveMachine := t.normalizeMachine(machine)
	res, err := t.heatmapCache.getOrComputeContext(ctx, "videocall|"+effectiveMachine, 30*time.Second, func(workCtx context.Context) ([]HeatmapPoint, error) {
		return t.computeVideoCallHeatmapContext(workCtx, effectiveMachine)
	})
	if err != nil || res == nil {
		return []HeatmapPoint{}
	}
	return res
}

func (t *Tracker) computeVideoCallHeatmapContext(ctx context.Context, machine string) ([]HeatmapPoint, error) {
	if err := t.dbMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer t.dbMu.Unlock()
	if t.closed {
		return nil, errTrackerClosed
	}

	_, specs := t.resolveSchemasLocked(machine)
	rollups, err := t.ensureRollupsLocked(ctx, specs)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().AddDate(-1, 0, -1).Unix()
	cIdxs := make([]int, len(rollups))
	for i, r := range rollups {
		cIdxs[i] = lowerBoundCallMinutes(r.calls, cutoff)
	}

	result := make([]HeatmapPoint, 0, 256)
	iter := 0

	for {
		iter++
		if (iter&4095) == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var nextMin int64 = math.MaxInt64
		for i, r := range rollups {
			if cIdxs[i] < len(r.calls) && r.calls[cIdxs[i]].minute < nextMin {
				nextMin = r.calls[cIdxs[i]].minute
			}
		}
		if nextMin == math.MaxInt64 {
			break
		}

		inCall := false
		mergedApp := ""
		for i, r := range rollups {
			if cIdxs[i] < len(r.calls) && r.calls[cIdxs[i]].minute == nextMin {
				ce := r.calls[cIdxs[i]]
				inCall = inCall || ce.inCall
				if ce.app != "" && (mergedApp == "" || ce.app > mergedApp) {
					mergedApp = ce.app
				}
				cIdxs[i]++
			}
		}
		if inCall {
			result = append(result, HeatmapPoint{
				Timestamp: nextMin,
				Value:     1,
				App:       mergedApp,
			})
		}
	}

	return result, nil
}
