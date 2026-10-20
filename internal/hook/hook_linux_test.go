//go:build linux

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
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
	dev.events <- &evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_RIGHT, Value: 1}
	dev.Close()
	// Process the queued events before the fake device reports its disconnect.
	done := make(chan error, 1)
	go func() { done <- readLoop(&queuedDevice{dev}, kindMouse, activity) }()
	receive(t, activity.motion, [2]int32{3, 4})
	receive(t, activity.scroll, int16(-1))
	receive(t, activity.clicks, "right")
	if err := <-done; !errors.Is(err, os.ErrClosed) {
		t.Fatalf("readLoop error = %v, want closed device", err)
	}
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
