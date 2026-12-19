package videocall

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// detector is the main implementation that combines all detection methods
type detector struct {
	mu          sync.RWMutex
	lifecycleMu sync.Mutex
	state       CallState
	stopCh      chan struct{}
	doneCh      chan struct{}
	running     bool
	callback    StateCallback
}

var detectCallState = defaultDetectCallState

const (
	idlePollBackoffFactor = 6
	subprocessTimeout     = 2 * time.Second
)

// NewDetector creates a new video call detector
func NewDetector() Detector {
	return &detector{
		stopCh: make(chan struct{}),
	}
}

// SetCallback sets the callback for state updates
func (d *detector) SetCallback(cb StateCallback) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.callback = cb
}

// GetState returns the current call state
func (d *detector) GetState() CallState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	s := d.state
	if len(s.CameraUsers) > 0 {
		s.CameraUsers = append([]string(nil), s.CameraUsers...)
	}
	if len(s.MicrophoneUsers) > 0 {
		s.MicrophoneUsers = append([]string(nil), s.MicrophoneUsers...)
	}
	return s
}

// IsInCall returns true if any call indicators are active
func (d *detector) IsInCall() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state.InCall
}

// Start begins periodic polling for call state
func (d *detector) Start(pollInterval time.Duration) {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()

	if d.running {
		return
	}
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	d.stopCh = stopCh
	d.doneCh = doneCh
	d.running = true

	// Do an initial check
	d.update()

	go func() {
		defer close(doneCh)
		timer := time.NewTimer(nextPollInterval(pollInterval, d.IsInCall()))
		defer timer.Stop()

		for {
			select {
			case <-stopCh:
				return
			case <-timer.C:
				select {
				case <-stopCh:
					return
				default:
				}
				d.update()
				timer.Reset(nextPollInterval(pollInterval, d.IsInCall()))
			}
		}
	}()
}

func nextPollInterval(activeInterval time.Duration, inCall bool) time.Duration {
	if inCall {
		return activeInterval
	}
	return activeInterval * idlePollBackoffFactor
}

// Stop halts the polling loop and waits for the polling goroutine to exit.
func (d *detector) Stop() {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()

	if !d.running {
		return
	}
	close(d.stopCh)
	<-d.doneCh
	d.running = false
}

// update refreshes the call state by checking all sources
func (d *detector) update() {
	cameraActive, micActive, callApps := detectCallState()

	// Determine if we're in a call:
	// - A video call app/browser tab is detected (browser on meet.google.com, Zoom CptHost, etc.)
	// - OR camera is active (strong signal)
	inCall := len(callApps) > 0 || cameraActive

	// Only attribute users to hardware that is actually active.
	var cameraUsers, micUsers []string
	if cameraActive && len(callApps) > 0 {
		cameraUsers = append([]string(nil), callApps...)
	}
	if micActive && len(callApps) > 0 {
		micUsers = append([]string(nil), callApps...)
	}

	// Preserve the primary app name for tracking even when camera/mic are muted.
	app := ""
	if len(callApps) > 0 {
		app = callApps[0]
	}

	d.mu.Lock()
	d.state = CallState{
		InCall:           inCall,
		CameraActive:     cameraActive,
		MicrophoneActive: micActive,
		CameraUsers:      cameraUsers,
		MicrophoneUsers:  micUsers,
		LastChecked:      time.Now(),
	}
	cb := d.callback
	d.mu.Unlock()

	// Call the callback to persist state
	if cb != nil {
		cb(inCall, cameraActive, micActive, app)
	}
}

// knownVideoCallApps is the list of known video call applications
var knownVideoCallApps = map[string]bool{
	"Zoom":     true,
	"Teams":    true,
	"Slack":    true,
	"Discord":  true,
	"FaceTime": true,
	"Skype":    true,
	"Webex":    true,
	// Browsers (could be Google Meet, etc.)
	"Brave":   true,
	"Chrome":  true,
	"Firefox": true,
	"Safari":  true,
	"Arc":     true,
	"Edge":    true,
}

// alsaMicrophoneActiveAt inspects <asoundRoot>/card*/pcm*c/sub*/status and
// returns true iff any ALSA capture substream reports "state: RUNNING".
func alsaMicrophoneActiveAt(asoundRoot string) bool {
	matches, err := filepath.Glob(filepath.Join(asoundRoot, "card*", "pcm*c", "sub*", "status"))
	if err != nil {
		return false
	}
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), "state: RUNNING") {
			return true
		}
	}
	return false
}

// parseSourceOutputs parses `pactl list source-outputs` stanza-by-stanza,
// ignoring corked streams and desktop monitor / peak-meter streams.
func parseSourceOutputs(output string) ([]string, bool) {
	result := make([]string, 0)
	seen := make(map[string]bool)
	active := false

	type stanza struct {
		corked        bool
		appName       string
		appID         string
		mediaName     string
		procBinary    string
		streamMonitor string
	}

	var current *stanza
	flush := func() {
		if current == nil {
			return
		}
		s := current
		current = nil
		if s.corked || isMonitorSourceOutput(s.mediaName, s.appID, s.appName, s.procBinary, s.streamMonitor) {
			return
		}
		active = true
		rawApp := s.appName
		if rawApp == "" || strings.EqualFold(rawApp, "WEBRTC VoiceEngine") {
			if s.procBinary != "" {
				rawApp = s.procBinary
			}
		}
		mapped := mapLinuxProcessToApp(rawApp)
		if mapped != "" && !seen[mapped] {
			seen[mapped] = true
			result = append(result, mapped)
		}
	}

	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Source Output #") {
			flush()
			current = &stanza{}
			continue
		}
		if current == nil {
			continue
		}
		if strings.HasPrefix(trimmed, "Corked:") {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, "Corked:"))
			if strings.EqualFold(val, "yes") {
				current.corked = true
			}
			continue
		}
		if k, v, ok := strings.Cut(trimmed, "="); ok {
			key := strings.TrimSpace(k)
			val := strings.Trim(strings.TrimSpace(v), "\"")
			switch key {
			case "application.name":
				current.appName = val
			case "application.id":
				current.appID = val
			case "media.name":
				current.mediaName = val
			case "application.process.binary":
				current.procBinary = val
			case "stream.monitor":
				current.streamMonitor = val
			}
		}
	}
	flush()

	return result, active
}

func isMonitorSourceOutput(mediaName, appID, appName, procBinary, streamMonitor string) bool {
	if strings.Contains(strings.ToLower(mediaName), "peak detect") {
		return true
	}
	if strings.EqualFold(appID, "org.PulseAudio.pavucontrol") {
		return true
	}
	if strings.EqualFold(appName, "PulseAudio Volume Control") || strings.EqualFold(procBinary, "pavucontrol") {
		return true
	}
	if strings.EqualFold(streamMonitor, "true") {
		return true
	}
	if strings.EqualFold(appName, "PulseAudio") || strings.EqualFold(appName, "PipeWire") || strings.EqualFold(appName, "WirePlumber") {
		return true
	}
	return false
}

// mapLinuxProcessToApp maps Linux process names to user-friendly app names
func mapLinuxProcessToApp(proc string) string {
	procLower := strings.ToLower(proc)

	switch {
	// Browsers
	case strings.Contains(procLower, "brave"):
		return "Brave"
	case strings.Contains(procLower, "chrome") || strings.Contains(procLower, "chromium"):
		return "Chrome"
	case strings.Contains(procLower, "firefox"):
		return "Firefox"
	case strings.Contains(procLower, "edge"):
		return "Edge"

	// Video call apps
	case strings.Contains(procLower, "zoom"):
		return "Zoom"
	case strings.Contains(procLower, "teams"):
		return "Teams"
	case strings.Contains(procLower, "slack"):
		return "Slack"
	case strings.Contains(procLower, "discord"):
		return "Discord"
	case strings.Contains(procLower, "skype"):
		return "Skype"
	case strings.Contains(procLower, "webex"):
		return "Webex"

	// System processes to ignore
	case procLower == "pulseaudio" || procLower == "pipewire" ||
		procLower == "wireplumber" || procLower == "":
		return ""

	default:
		return proc
	}
}

// isVideoCallURL checks if a URL is a known active video call page.
// Browser URL inspection is gated behind cameraActive || micActive on macOS.
func isVideoCallURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	withScheme := trimmed
	if !strings.Contains(withScheme, "://") {
		withScheme = "https://" + withScheme
	}
	u, err := url.Parse(withScheme)
	if err != nil {
		return false
	}

	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(strings.Trim(u.Path, "/"))
	lowerURL := strings.ToLower(trimmed)

	// Google Meet: require a non-empty room/path segment that isn't "landing".
	if host == "meet.google.com" {
		if path == "" {
			return false
		}
		firstSeg, _, _ := strings.Cut(path, "/")
		return firstSeg != "" && firstSeg != "landing"
	}

	// Zoom web client
	if (host == "zoom.us" || strings.HasSuffix(host, ".zoom.us")) &&
		(strings.HasPrefix(path, "j/") || strings.HasPrefix(path, "wc/")) {
		return true
	}

	// Microsoft Teams
	if (host == "teams.microsoft.com" || strings.HasSuffix(host, ".teams.microsoft.com") || host == "teams.live.com") &&
		strings.Contains(lowerURL, "meeting") {
		return true
	}

	// Webex
	if (host == "webex.com" || strings.HasSuffix(host, ".webex.com")) &&
		(strings.HasPrefix(path, "meet/") || strings.HasPrefix(path, "join/")) {
		return true
	}

	// Slack huddle (in browser)
	if (host == "slack.com" || strings.HasSuffix(host, ".slack.com")) &&
		strings.Contains(lowerURL, "huddle") {
		return true
	}

	// Discord (web) - only evaluated when cameraActive || micActive is true.
	if (host == "discord.com" || strings.HasSuffix(host, ".discord.com")) &&
		strings.HasPrefix(path, "channels/") {
		return true
	}

	return false
}
