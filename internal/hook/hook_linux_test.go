//go:build linux

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	evdev "github.com/holoplot/go-evdev"
)

type fakeInputDevice struct {
	events chan *evdev.InputEvent
	closed chan struct{}
	once   sync.Once
	mouse  bool
}

func newFakeDevice(mouse bool) *fakeInputDevice {
	return &fakeInputDevice{events: make(chan *evdev.InputEvent, 10), closed: make(chan struct{}), mouse: mouse}
}

func (d *fakeInputDevice) ReadOne() (*evdev.InputEvent, error) {
	select {
	case event := <-d.events:
		return event, nil
	case <-d.closed:
		return nil, os.ErrClosed
	}
}

func (d *fakeInputDevice) Close() error {
	d.once.Do(func() { close(d.closed) })
	return nil
}

func (d *fakeInputDevice) Name() (string, error) { return "test device", nil }
func (d *fakeInputDevice) CapableTypes() []evdev.EvType {
	return []evdev.EvType{evdev.EV_KEY, evdev.EV_REL}
}
func (d *fakeInputDevice) CapableEvents(kind evdev.EvType) []evdev.EvCode {
	if kind == evdev.EV_KEY {
		if d.mouse {
			return []evdev.EvCode{evdev.BTN_LEFT, evdev.BTN_RIGHT}
		}
		return []evdev.EvCode{evdev.KEY_A, evdev.KEY_B}
	}
	return nil
}

type recordedActivity struct {
	keys   chan string
	clicks chan string
	scroll chan int16
	motion chan [2]int32
}

func newRecordedActivity() *recordedActivity {
	return &recordedActivity{
		keys: make(chan string, 10), clicks: make(chan string, 10),
		scroll: make(chan int16, 10), motion: make(chan [2]int32, 10),
	}
}

func (r *recordedActivity) Increment(key string)          { r.keys <- key }
func (r *recordedActivity) TrackMouseClick(button string) { r.clicks <- button }
func (r *recordedActivity) TrackMouseScroll(amount int16) { r.scroll <- amount }
func (r *recordedActivity) TrackMouseDelta(dx, dy int32)  { r.motion <- [2]int32{dx, dy} }

func receive[T comparable](t *testing.T, ch <-chan T, want T) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("activity = %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %v", want)
	}
}

func deviceNode(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureReopensReusedEventPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	deviceNode(t, path)
	first, second := newFakeDevice(false), newFakeDevice(false)
	current := first
	opens := 0
	c := newInputCapture(dir, func(string) (inputDevice, error) {
		opens++
		return current, nil
	})
	defer c.closeDevices()
	activity := newRecordedActivity()
	c.scan(activity)
	first.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_A, Value: 1}
	receive(t, activity.keys, "a")
	c.scan(activity)
	if opens != 1 {
		t.Fatalf("unchanged device was opened %d times", opens)
	}

	// Bluetooth reconnects can reuse event0 for a different kernel device.
	deviceNode(t, filepath.Join(dir, "replacement"))
	if err := os.Rename(filepath.Join(dir, "replacement"), path); err != nil {
		t.Fatal(err)
	}
	current = second
	c.scan(activity)
	receive(t, first.closed, struct{}{})
	second.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_B, Value: 1}
	receive(t, activity.keys, "b")
	if opens != 2 {
		t.Fatalf("reconnected device open count = %d, want 2", opens)
	}
}

func TestCaptureRetriesFailedDevice(t *testing.T) {
	dir := t.TempDir()
	deviceNode(t, filepath.Join(dir, "event0"))
	dev := newFakeDevice(false)
	canOpen := false
	c := newInputCapture(dir, func(string) (inputDevice, error) {
		if !canOpen {
			return nil, os.ErrPermission
		}
		return dev, nil
	})
	defer c.closeDevices()
	activity := newRecordedActivity()
	c.scan(activity)
	canOpen = true
	c.scan(activity)
	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_A, Value: 1}
	receive(t, activity.keys, "a")
}

func TestReadFailureReleasesDeviceForRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	deviceNode(t, path)
	dev := newFakeDevice(false)
	c := newInputCapture(dir, func(string) (inputDevice, error) { return dev, nil })
	defer c.closeDevices()
	activity := newRecordedActivity()
	c.scan(activity)
	dev.Close() // Simulate ENODEV from a disconnected device.
	c.wg.Wait()

	dev = newFakeDevice(false)
	c.scan(activity)
	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_B, Value: 1}
	receive(t, activity.keys, "b")
}

func TestRetiredReaderCannotRemoveReplacement(t *testing.T) {
	c := newInputCapture(t.TempDir(), nil)
	retired := &watchedDevice{dev: newFakeDevice(false)}
	replacement := &watchedDevice{dev: newFakeDevice(false)}
	c.devices["event0"] = replacement
	retired.close()
	c.wg.Add(1)
	c.readDevice("event0", retired, kindKeyboard, newRecordedActivity())
	if c.devices["event0"] != replacement {
		t.Fatal("old reader removed the replacement device")
	}
	replacement.close()
}

func TestCaptureFindsDeviceAfterStartingEmptyAndStops(t *testing.T) {
	dir := t.TempDir()
	dev := newFakeDevice(true)
	c := newInputCapture(dir, func(string) (inputDevice, error) { return dev, nil })
	activity := newRecordedActivity()
	done := make(chan struct{})
	go func() {
		c.run(activity)
		close(done)
	}()
	defer func() {
		c.stopOnce.Do(func() { close(c.done) })
		receive(t, done, struct{}{})
	}()
	deviceNode(t, filepath.Join(dir, "event0"))
	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_LEFT, Value: 1}
	receive(t, activity.clicks, "left")
}

func TestMouseFramesRecordRelativeMotionClicksAndScroll(t *testing.T) {
	dev := newFakeDevice(true)
	activity := newRecordedActivity()
	dev.events <- &evdev.InputEvent{Type: evdev.EV_REL, Code: evdev.REL_X, Value: 3}
	dev.events <- &evdev.InputEvent{Type: evdev.EV_REL, Code: evdev.REL_Y, Value: 4}
	dev.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}
	dev.events <- &evdev.InputEvent{Type: evdev.EV_REL, Code: evdev.REL_WHEEL, Value: -1}
	dev.events <- &evdev.InputEvent{Type: evdev.EV_REL, Code: evdev.REL_HWHEEL, Value: 2}
	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_RIGHT, Value: 1}
	dev.Close()
	// Process the queued events before the fake device reports its disconnect.
	done := make(chan error, 1)
	go func() { done <- readLoop(&queuedDevice{dev}, kindMouse, activity) }()
	receive(t, activity.motion, [2]int32{3, 4})
	receive(t, activity.scroll, int16(-1))
	receive(t, activity.scroll, int16(2))
	receive(t, activity.clicks, "right")
	if err := <-done; !errors.Is(err, os.ErrClosed) {
		t.Fatalf("readLoop error = %v, want closed device", err)
	}
}

type fakeTouchpadDevice struct {
	*fakeInputDevice
	types []evdev.EvType
	keys  []evdev.EvCode
}

func newFakeTouchpad(keys ...evdev.EvCode) *fakeTouchpadDevice {
	return &fakeTouchpadDevice{
		fakeInputDevice: &fakeInputDevice{
			events: make(chan *evdev.InputEvent, 64),
			closed: make(chan struct{}),
		},
		types: []evdev.EvType{evdev.EV_KEY, evdev.EV_ABS},
		keys:  keys,
	}
}

func (d *fakeTouchpadDevice) CapableTypes() []evdev.EvType { return d.types }
func (d *fakeTouchpadDevice) CapableEvents(kind evdev.EvType) []evdev.EvCode {
	if kind == evdev.EV_KEY {
		return d.keys
	}
	return nil
}

func TestClassifyDeviceTouchpadAndSensors(t *testing.T) {
	touchpadBtnTouch := newFakeTouchpad(evdev.BTN_TOUCH)
	if got := classifyDevice(touchpadBtnTouch); got != kindMouse {
		t.Fatalf("classifyDevice(BTN_TOUCH + EV_ABS) = %v, want %v", got, kindMouse)
	}

	clickpad := newFakeTouchpad(evdev.BTN_LEFT, evdev.BTN_TOUCH)
	if got := classifyDevice(clickpad); got != kindMouse {
		t.Fatalf("classifyDevice(BTN_LEFT + BTN_TOUCH + EV_ABS) = %v, want %v", got, kindMouse)
	}

	accelOnly := &fakeTouchpadDevice{
		fakeInputDevice: newFakeDevice(false),
		types:           []evdev.EvType{evdev.EV_ABS},
	}
	if got := classifyDevice(accelOnly); got != 0 {
		t.Fatalf("classifyDevice(EV_ABS without buttons) = %v, want 0", got)
	}
}

func TestTouchpadAbsMotionNoJumpOnTouchDownOrLift(t *testing.T) {
	tp := newFakeTouchpad(evdev.BTN_TOUCH, evdev.BTN_LEFT)
	activity := newRecordedActivity()

	// Frame 1: Initial finger placement at (1200, 800) — must NOT emit a huge jump delta.
	tp.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_TOUCH, Value: 1}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 1200}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 800}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 2: Smooth glide to (1215, 790) -> delta (15, -10).
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 1215}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 790}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 3: Horizontal-only glide (Y deduplicated by kernel) to (1222, 790) -> delta (7, 0).
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 1222}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 4: Finger lift with centroid shift artifact -> must NOT emit delta.
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 1300}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_TOUCH, Value: 0}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 5: Hover/noise while finger is up -> must NOT emit delta or set baseline.
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 9999}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 6: Second touch at far corner (100, 2500), with ABS arriving before BTN_TOUCH in frame!
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 100}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 2500}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_TOUCH, Value: 1}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 7: Move from (100, 2500) to (104, 2506) -> delta (4, 6) only!
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 104}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 2506}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	done := make(chan error, 1)
	go func() { done <- readLoop(&queuedTouchpad{tp}, kindMouse, activity) }()

	receive(t, activity.motion, [2]int32{15, -10})
	receive(t, activity.motion, [2]int32{7, 0})
	receive(t, activity.motion, [2]int32{4, 6})

	if err := <-done; !errors.Is(err, os.ErrClosed) {
		t.Fatalf("readLoop error = %v, want closed device", err)
	}
	select {
	case extra := <-activity.motion:
		t.Fatalf("unexpected extra touchpad motion delta: %v", extra)
	default:
	}
}

type queuedTouchpad struct{ *fakeTouchpadDevice }

func (d *queuedTouchpad) ReadOne() (*evdev.InputEvent, error) {
	select {
	case ev := <-d.events:
		return ev, nil
	default:
		return nil, os.ErrClosed
	}
}

func TestNumpadKeycodesRecorded(t *testing.T) {
	dev := newFakeDevice(false)
	dev.events = make(chan *evdev.InputEvent, 32)
	activity := newRecordedActivity()
	activity.keys = make(chan string, 32)

	cases := []struct {
		code evdev.EvCode
		want string
	}{
		{evdev.KEY_KP0, "0"},
		{evdev.KEY_KP1, "1"},
		{evdev.KEY_KP2, "2"},
		{evdev.KEY_KP3, "3"},
		{evdev.KEY_KP4, "4"},
		{evdev.KEY_KP5, "5"},
		{evdev.KEY_KP6, "6"},
		{evdev.KEY_KP7, "7"},
		{evdev.KEY_KP8, "8"},
		{evdev.KEY_KP9, "9"},
		{evdev.KEY_KPENTER, "[ENTER]"},
		{evdev.KEY_KPPLUS, "+"},
		{evdev.KEY_KPMINUS, "-"},
		{evdev.KEY_KPASTERISK, "*"},
		{evdev.KEY_KPSLASH, "/"},
		{evdev.KEY_KPDOT, "."},
	}
	for _, tc := range cases {
		dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: tc.code, Value: 1}
	}

	done := make(chan error, 1)
	go func() { done <- readLoop(&queuedDevice{dev}, kindKeyboard, activity) }()

	for _, tc := range cases {
		receive(t, activity.keys, tc.want)
	}
	if err := <-done; !errors.Is(err, os.ErrClosed) {
		t.Fatalf("readLoop error = %v, want closed device", err)
	}
}

func TestInotifyHotplugDiscoversLateDeviceFast(t *testing.T) {
	dir := t.TempDir()
	tp := newFakeTouchpad(evdev.BTN_TOUCH)
	c := newInputCapture(dir, func(string) (inputDevice, error) { return tp, nil })
	activity := newRecordedActivity()

	done := make(chan struct{})
	go func() {
		c.run(activity)
		close(done)
	}()

	// Ensure initial startup scan has already run on the empty directory so
	// discovery must come from inotify rather than the 30s safety sweep.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	deviceNode(t, filepath.Join(dir, "event3"))

	tp.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_TOUCH, Value: 1}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 400}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 400}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 412}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 408}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	receive(t, activity.motion, [2]int32{12, 8})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("inotify hotplug took %v, expected < 1s", elapsed)
	}

	stopStart := time.Now()
	c.stopOnce.Do(func() { close(c.done) })
	receive(t, done, struct{}{})
	if stopElapsed := time.Since(stopStart); stopElapsed > time.Second {
		t.Fatalf("stopping inotify capture took %v, expected clean immediate wakeup", stopElapsed)
	}
}

func TestTouchpadMTSlotTrackingWithoutBtnTouch(t *testing.T) {
	tp := newFakeTouchpad(evdev.BTN_LEFT)
	activity := newRecordedActivity()

	// Frame 1: Contact starts on slot 0 via ABS_MT_TRACKING_ID -> sets baseline, no jump.
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_MT_SLOT, Value: 0}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_MT_TRACKING_ID, Value: 7}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 800}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 600}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 2: Consecutive frame moves to (810, 595) -> delta (10, -5).
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_X, Value: 810}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 595}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	// Frame 3: Contact lifts (ABS_MT_TRACKING_ID = -1).
	tp.events <- &evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_MT_TRACKING_ID, Value: -1}
	tp.events <- &evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT}

	done := make(chan error, 1)
	go func() { done <- readLoop(&queuedTouchpad{tp}, kindMouse, activity) }()

	receive(t, activity.motion, [2]int32{10, -5})
	if err := <-done; !errors.Is(err, os.ErrClosed) {
		t.Fatalf("readLoop error = %v, want closed device", err)
	}
}

func TestInotifyAttribRetriesInitialPermissionError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event5")
	dev := newFakeDevice(false)
	var allow atomic.Bool
	c := newInputCapture(dir, func(string) (inputDevice, error) {
		if !allow.Load() {
			return nil, os.ErrPermission
		}
		return dev, nil
	})
	activity := newRecordedActivity()

	done := make(chan struct{})
	go func() {
		c.run(activity)
		close(done)
	}()
	defer func() {
		c.stopOnce.Do(func() { close(c.done) })
		receive(t, done, struct{}{})
	}()

	time.Sleep(30 * time.Millisecond)
	deviceNode(t, path)
	time.Sleep(30 * time.Millisecond)

	// Simulate udev applying permissions after node creation (triggers IN_ATTRIB).
	allow.Store(true)
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}

	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_A, Value: 1}
	receive(t, activity.keys, "a")
}

type queuedDevice struct{ *fakeInputDevice }

func (d *queuedDevice) ReadOne() (*evdev.InputEvent, error) {
	select {
	case ev := <-d.events:
		return ev, nil
	default:
		return nil, os.ErrClosed
	}
}
