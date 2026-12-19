//go:build linux

package hook

import (
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	evdev "github.com/holoplot/go-evdev"
	"github.com/victortrac/busygraph/internal/tracker"
)

var capture = newInputCapture("/dev/input", func(path string) (inputDevice, error) {
	// Nonblocking files let Close interrupt an idle device's pending read.
	return evdev.OpenWithFlags(path, os.O_RDONLY|syscall.O_NONBLOCK)
})

// keycodeMap maps evdev key codes to the string labels used by the tracker.
// Modifiers are intentionally excluded (matching gohook behavior where they
// return an empty string and get skipped).
var keycodeMap = map[evdev.EvCode]string{
	evdev.KEY_A: "a", evdev.KEY_B: "b", evdev.KEY_C: "c", evdev.KEY_D: "d",
	evdev.KEY_E: "e", evdev.KEY_F: "f", evdev.KEY_G: "g", evdev.KEY_H: "h",
	evdev.KEY_I: "i", evdev.KEY_J: "j", evdev.KEY_K: "k", evdev.KEY_L: "l",
	evdev.KEY_M: "m", evdev.KEY_N: "n", evdev.KEY_O: "o", evdev.KEY_P: "p",
	evdev.KEY_Q: "q", evdev.KEY_R: "r", evdev.KEY_S: "s", evdev.KEY_T: "t",
	evdev.KEY_U: "u", evdev.KEY_V: "v", evdev.KEY_W: "w", evdev.KEY_X: "x",
	evdev.KEY_Y: "y", evdev.KEY_Z: "z",

	evdev.KEY_1: "1", evdev.KEY_2: "2", evdev.KEY_3: "3", evdev.KEY_4: "4",
	evdev.KEY_5: "5", evdev.KEY_6: "6", evdev.KEY_7: "7", evdev.KEY_8: "8",
	evdev.KEY_9: "9", evdev.KEY_0: "0",

	evdev.KEY_MINUS:      "-",
	evdev.KEY_EQUAL:      "=",
	evdev.KEY_LEFTBRACE:  "[",
	evdev.KEY_RIGHTBRACE: "]",
	evdev.KEY_SEMICOLON:  ";",
	evdev.KEY_APOSTROPHE: "'",
	evdev.KEY_GRAVE:      "`",
	evdev.KEY_BACKSLASH:  "\\",
	evdev.KEY_COMMA:      ",",
	evdev.KEY_DOT:        ".",
	evdev.KEY_SLASH:      "/",

	evdev.KEY_ENTER:     "[ENTER]",
	evdev.KEY_TAB:       "[TAB]",
	evdev.KEY_BACKSPACE: "[BACKSPACE]",
	evdev.KEY_SPACE:     "[SPACE]",
	evdev.KEY_ESC:       "[ESC]",

	evdev.KEY_F1: "[F1]", evdev.KEY_F2: "[F2]", evdev.KEY_F3: "[F3]",
	evdev.KEY_F4: "[F4]", evdev.KEY_F5: "[F5]", evdev.KEY_F6: "[F6]",
	evdev.KEY_F7: "[F7]", evdev.KEY_F8: "[F8]", evdev.KEY_F9: "[F9]",
	evdev.KEY_F10: "[F10]", evdev.KEY_F11: "[F11]", evdev.KEY_F12: "[F12]",

	evdev.KEY_INSERT:   "[INSERT]",
	evdev.KEY_DELETE:   "[DELETE]",
	evdev.KEY_HOME:     "[HOME]",
	evdev.KEY_END:      "[END]",
	evdev.KEY_PAGEUP:   "[PAGEUP]",
	evdev.KEY_PAGEDOWN: "[PAGEDOWN]",
	evdev.KEY_UP:       "[UP]",
	evdev.KEY_DOWN:     "[DOWN]",
	evdev.KEY_LEFT:     "[LEFT]",
	evdev.KEY_RIGHT:    "[RIGHT]",

	evdev.KEY_KP0:        "0",
	evdev.KEY_KP1:        "1",
	evdev.KEY_KP2:        "2",
	evdev.KEY_KP3:        "3",
	evdev.KEY_KP4:        "4",
	evdev.KEY_KP5:        "5",
	evdev.KEY_KP6:        "6",
	evdev.KEY_KP7:        "7",
	evdev.KEY_KP8:        "8",
	evdev.KEY_KP9:        "9",
	evdev.KEY_KPENTER:    "[ENTER]",
	evdev.KEY_KPPLUS:     "+",
	evdev.KEY_KPMINUS:    "-",
	evdev.KEY_KPASTERISK: "*",
	evdev.KEY_KPSLASH:    "/",
	evdev.KEY_KPDOT:      ".",
}

type deviceKind int

const (
	kindKeyboard deviceKind = 1 << iota
	kindMouse
)

type inputDevice interface {
	ReadOne() (*evdev.InputEvent, error)
	Close() error
	Name() (string, error)
	CapableTypes() []evdev.EvType
	CapableEvents(evdev.EvType) []evdev.EvCode
}

type activityTracker interface {
	Increment(string)
	TrackMouseClick(string)
	TrackMouseScroll(int16)
	TrackMouseDelta(int32, int32)
}

type watchedDevice struct {
	info os.FileInfo
	dev  inputDevice // nil for devices without keyboard or mouse capabilities
	once sync.Once
}

func (d *watchedDevice) close() {
	d.once.Do(func() {
		if d.dev != nil {
			d.dev.Close()
		}
	})
}

type inputCapture struct {
	dir      string
	open     func(string) (inputDevice, error)
	mu       sync.Mutex
	devices  map[string]*watchedDevice
	failures map[string]string
	wg       sync.WaitGroup
	done     chan struct{}
	stopOnce sync.Once
}

func newInputCapture(dir string, open func(string) (inputDevice, error)) *inputCapture {
	return &inputCapture{
		dir: dir, open: open,
		devices: make(map[string]*watchedDevice), failures: make(map[string]string),
		done: make(chan struct{}),
	}
}

// Start watches for new and reconnected devices for the lifetime of the app.
func Start(t *tracker.Tracker) {
	capture.run(t)
}

func (c *inputCapture) run(t activityTracker) {
	log.Println("Starting evdev input capture with device discovery...")
	defer c.closeDevices()

	notifyCh, cleanupNotify, fallbackInterval := c.startWatcher()
	defer cleanupNotify()

	ticker := time.NewTicker(fallbackInterval)
	defer ticker.Stop()

	c.scan(t)

	for {
		select {
		case <-c.done:
			return
		case <-notifyCh:
			// Coalesce rapid device-node create + udev permission bursts.
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-c.done:
				timer.Stop()
				return
			case <-timer.C:
			}
			select {
			case <-notifyCh:
			default:
			}
			c.scan(t)
		case <-ticker.C:
			c.scan(t)
		}
	}
}

func (c *inputCapture) startWatcher() (<-chan struct{}, func(), time.Duration) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		log.Printf("inotify init failed, falling back to polling: %v", err)
		return nil, func() {}, 2 * time.Second
	}
	const mask = syscall.IN_CREATE | syscall.IN_ATTRIB | syscall.IN_MOVED_TO | syscall.IN_DELETE
	if _, err := syscall.InotifyAddWatch(fd, c.dir, mask); err != nil {
		_ = syscall.Close(fd)
		log.Printf("inotify watch on %s failed, falling back to polling: %v", c.dir, err)
		return nil, func() {}, 2 * time.Second
	}

	f := os.NewFile(uintptr(fd), "inotify")
	notifyCh := make(chan struct{}, 1)
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			}
			if err != nil {
				return
			}
		}
	}()

	cleanup := func() {
		_ = f.Close()
		readerWG.Wait()
	}
	return notifyCh, cleanup, 30 * time.Second
}

// scan compares file identities as event numbers can be reused on reconnect.
func (c *inputCapture) scan(t activityTracker) {
	matches, err := filepath.Glob(filepath.Join(c.dir, "event*"))
	if err != nil {
		log.Printf("Failed to list input devices: %v", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for path, d := range c.devices {
		info, err := os.Stat(path)
		if err != nil || !os.SameFile(info, d.info) {
			delete(c.devices, path)
			d.close()
		}
	}
	for _, path := range matches {
		if _, ok := c.devices[path]; ok {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		dev, err := c.open(path)
		if err != nil {
			if c.failures[path] != err.Error() {
				log.Printf("Cannot open input device %s (will retry): %v", path, err)
				if os.IsPermission(err) {
					log.Println("Input capture requires membership in the 'input' group; log out and back in after adding it.")
				}
				c.failures[path] = err.Error()
			}
			continue
		}
		delete(c.failures, path)
		// Avoid remembering a stale identity if the node changed during open.
		if current, err := os.Stat(path); err != nil || !os.SameFile(info, current) {
			dev.Close()
			continue
		}
		kind := classifyDevice(dev)
		d := &watchedDevice{info: info}
		c.devices[path] = d
		if kind == 0 {
			dev.Close()
			continue
		}
		d.dev = dev
		name, _ := dev.Name()
		log.Printf("Opened %s: %s (keyboard=%v mouse=%v)",
			path, name, kind&kindKeyboard != 0, kind&kindMouse != 0)
		c.wg.Add(1)
		go c.readDevice(path, d, kind, t)
	}
}

func (c *inputCapture) readDevice(path string, d *watchedDevice, kind deviceKind, t activityTracker) {
	defer c.wg.Done()
	err := readLoop(d.dev, kind, t)
	c.mu.Lock()
	defer c.mu.Unlock()
	d.close()
	// A replacement reader may already own the same path.
	if c.devices[path] == d {
		delete(c.devices, path)
		log.Printf("Input device %s disconnected (will rescan): %v", path, err)
	}
}

func (c *inputCapture) closeDevices() {
	c.mu.Lock()
	for path, d := range c.devices {
		delete(c.devices, path)
		d.close()
	}
	c.mu.Unlock()
	c.wg.Wait()
}

// Stop also works when no devices are currently connected.
func Stop() {
	capture.stopOnce.Do(func() { close(capture.done) })
}

// classifyDevice checks capabilities to determine whether dev is a keyboard,
// mouse, or both. Returns 0 if neither.
func classifyDevice(dev inputDevice) deviceKind {
	var kind deviceKind

	capableTypes := dev.CapableTypes()
	hasType := func(t evdev.EvType) bool {
		for _, ct := range capableTypes {
			if ct == t {
				return true
			}
		}
		return false
	}

	if hasType(evdev.EV_KEY) {
		codes := dev.CapableEvents(evdev.EV_KEY)
		codeSet := make(map[evdev.EvCode]bool, len(codes))
		for _, c := range codes {
			codeSet[c] = true
		}

		// Keyboard: has letter keys
		if codeSet[evdev.KEY_A] {
			kind |= kindKeyboard
		}
		// Mouse / touchpad: has mouse or touch buttons and relative or absolute axes
		if (codeSet[evdev.BTN_LEFT] || codeSet[evdev.BTN_TOUCH]) && (hasType(evdev.EV_REL) || hasType(evdev.EV_ABS)) {
			kind |= kindMouse
		}
	}

	return kind
}

// readLoop reads events from a single device until it is closed.
func readLoop(dev inputDevice, kind deviceKind, t activityTracker) error {
	// Per-SYN-frame accumulators for relative mouse movement.
	var dx, dy int32

	// Touchpad absolute-position tracking across consecutive active-touch frames.
	var (
		btnTouch           bool
		currentSlot        int32
		activeSlots        = make(map[int32]bool)
		resetAbs           bool
		hasAbsX, hasAbsY   bool
		lastAbsX, lastAbsY int32
		gotAbsX, gotAbsY   bool
		frameAbsX          int32
		frameAbsY          int32
	)

	for {
		ev, err := dev.ReadOne()
		if err != nil {
			return err
		}

		switch ev.Type {
		case evdev.EV_KEY:
			if kind&kindMouse != 0 && ev.Code == evdev.BTN_TOUCH {
				switch ev.Value {
				case 1:
					btnTouch = true
					resetAbs = true
				case 0:
					btnTouch = false
					clear(activeSlots)
					resetAbs = true
				}
				continue
			}

			if ev.Value != 1 { // only key press, not repeat (2) or release (0)
				continue
			}

			if kind&kindMouse != 0 {
				switch ev.Code {
				case evdev.BTN_LEFT:
					t.TrackMouseClick("left")
					continue
				case evdev.BTN_RIGHT:
					t.TrackMouseClick("right")
					continue
				}
			}

			if kind&kindKeyboard != 0 {
				if label, ok := keycodeMap[ev.Code]; ok {
					t.Increment(label)
				}
			}

		case evdev.EV_REL:
			if kind&kindMouse == 0 {
				continue
			}
			switch ev.Code {
			case evdev.REL_X:
				dx += ev.Value
			case evdev.REL_Y:
				dy += ev.Value
			case evdev.REL_WHEEL, evdev.REL_HWHEEL:
				t.TrackMouseScroll(int16(ev.Value))
			}

		case evdev.EV_ABS:
			if kind&kindMouse == 0 {
				continue
			}
			switch ev.Code {
			case evdev.ABS_MT_SLOT:
				currentSlot = ev.Value
			case evdev.ABS_MT_TRACKING_ID:
				if ev.Value >= 0 {
					activeSlots[currentSlot] = true
				} else {
					delete(activeSlots, currentSlot)
				}
				resetAbs = true
			case evdev.ABS_X:
				frameAbsX = ev.Value
				gotAbsX = true
			case evdev.ABS_Y:
				frameAbsY = ev.Value
				gotAbsY = true
			}

		case evdev.EV_SYN:
			// SYN_REPORT marks the end of an input frame.
			if ev.Code == evdev.SYN_REPORT {
				touchHeld := btnTouch || len(activeSlots) > 0
				if resetAbs || !touchHeld {
					hasAbsX, hasAbsY = false, false
				}
				if touchHeld {
					if gotAbsX {
						if !resetAbs && hasAbsX {
							dx += frameAbsX - lastAbsX
						}
						lastAbsX = frameAbsX
						hasAbsX = true
					}
					if gotAbsY {
						if !resetAbs && hasAbsY {
							dy += frameAbsY - lastAbsY
						}
						lastAbsY = frameAbsY
						hasAbsY = true
					}
				}
				resetAbs = false
				gotAbsX, gotAbsY = false, false

				if dx != 0 || dy != 0 {
					t.TrackMouseDelta(dx, dy)
					dx, dy = 0, 0
				}
			}
		}
	}
}
