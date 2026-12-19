package tracker

import "testing"

func TestRelativeMouseDistanceIncludesFirstFrameAndLargeMotion(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	tr := NewTracker()
	t.Cleanup(func() { _ = tr.Close() })
	tr.TrackMouseDelta(3, 4)
	tr.TrackMouseDelta(-3, -4)
	tr.TrackMouseDelta(65536, 0)
	tr.Flush()

	var distance float64
	if err := tr.db.QueryRow(`SELECT SUM(value) FROM mouse_metrics WHERE metric_name = 'distance'`).Scan(&distance); err != nil {
		t.Fatal(err)
	}
	if distance != 65546 {
		t.Fatalf("persisted distance = %v, want 65546", distance)
	}
}
