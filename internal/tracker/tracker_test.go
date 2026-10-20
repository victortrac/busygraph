package tracker

import (
	"reflect"
	"testing"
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

func TestGetMenuStatsIncludesBufferedKeystrokes(t *testing.T) {
	tr := newTestTracker(t)

	tr.Increment("a")
	tr.Increment("a")
	tr.Increment("b")

	stats := tr.GetMenuStats()
	if stats.Total != 3 {
		t.Fatalf("GetMenuStats total = %d, want 3", stats.Total)
	}
	if stats.KPM.Max != 3 {
		t.Fatalf("GetMenuStats max KPM = %d, want 3", stats.KPM.Max)
	}
}

func newTestTracker(t *testing.T) *Tracker {
	t.Helper()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	return NewTracker()
}

func persistedKeystrokeCount(t *testing.T, tr *Tracker) int {
	t.Helper()

	var count int
	if err := tr.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM keystrokes`).Scan(&count); err != nil {
		t.Fatalf("query persisted keystrokes: %v", err)
	}
	return count
}

func persistedKeystrokeCountsByKey(t *testing.T, tr *Tracker) map[string]int {
	t.Helper()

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
