package videocall

import (
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateUsesSingleDetectionPass(t *testing.T) {
	oldDetectCallState := detectCallState
	defer func() {
		detectCallState = oldDetectCallState
	}()

	calls := 0
	detectCallState = func() (bool, bool, []string) {
		calls++
		return true, true, []string{"Zoom"}
	}

	d := NewDetector()
	var callbackApp string
	d.SetCallback(func(inCall, cameraActive, micActive bool, app string) {
		if !inCall || !cameraActive || !micActive {
			t.Fatalf("callback state = (%v, %v, %v), want all true", inCall, cameraActive, micActive)
		}
		callbackApp = app
	})

	d.(*detector).update()

	if calls != 1 {
		t.Fatalf("detectCallState called %d times, want 1", calls)
	}

	state := d.GetState()
	if !state.InCall || !state.CameraActive || !state.MicrophoneActive {
		t.Fatalf("state = %+v, want active call with camera and microphone", state)
	}
	if !reflect.DeepEqual(state.CameraUsers, []string{"Zoom"}) {
		t.Fatalf("CameraUsers = %v, want [Zoom]", state.CameraUsers)
	}
	if !reflect.DeepEqual(state.MicrophoneUsers, []string{"Zoom"}) {
		t.Fatalf("MicrophoneUsers = %v, want [Zoom]", state.MicrophoneUsers)
	}
	if callbackApp != "Zoom" {
		t.Fatalf("callback app = %q, want Zoom", callbackApp)
	}
}

func TestUpdateUserAttributionRequiresActiveHardware(t *testing.T) {
	oldDetectCallState := detectCallState
	defer func() {
		detectCallState = oldDetectCallState
	}()

	d := NewDetector()
	var cbApp string
	d.SetCallback(func(inCall, cameraActive, micActive bool, app string) {
		cbApp = app
	})

	// Case 1: Mic-only call (cameraActive=false, micActive=true) -> CameraUsers empty.
	detectCallState = func() (bool, bool, []string) {
		return false, true, []string{"Firefox"}
	}
	d.(*detector).update()
	state := d.GetState()
	if !state.InCall || state.CameraActive || !state.MicrophoneActive {
		t.Fatalf("mic-only state = %+v, want InCall=true CameraActive=false MicrophoneActive=true", state)
	}
	if len(state.CameraUsers) != 0 {
		t.Fatalf("CameraUsers = %v, want empty when cameraActive=false", state.CameraUsers)
	}
	if !reflect.DeepEqual(state.MicrophoneUsers, []string{"Firefox"}) {
		t.Fatalf("MicrophoneUsers = %v, want [Firefox]", state.MicrophoneUsers)
	}
	if cbApp != "Firefox" {
		t.Fatalf("callback app = %q, want Firefox", cbApp)
	}

	// Case 2: Camera-only call (cameraActive=true, micActive=false) -> MicrophoneUsers empty.
	detectCallState = func() (bool, bool, []string) {
		return true, false, []string{"Chrome"}
	}
	d.(*detector).update()
	state = d.GetState()
	if !state.InCall || !state.CameraActive || state.MicrophoneActive {
		t.Fatalf("camera-only state = %+v, want InCall=true CameraActive=true MicrophoneActive=false", state)
	}
	if !reflect.DeepEqual(state.CameraUsers, []string{"Chrome"}) {
		t.Fatalf("CameraUsers = %v, want [Chrome]", state.CameraUsers)
	}
	if len(state.MicrophoneUsers) != 0 {
		t.Fatalf("MicrophoneUsers = %v, want empty when micActive=false", state.MicrophoneUsers)
	}
	if cbApp != "Chrome" {
		t.Fatalf("callback app = %q, want Chrome", cbApp)
	}

	// Case 3: Muted call (cameraActive=false, micActive=false, e.g. Zoom CptHost) -> both empty, app preserved.
	detectCallState = func() (bool, bool, []string) {
		return false, false, []string{"Zoom"}
	}
	d.(*detector).update()
	state = d.GetState()
	if !state.InCall || state.CameraActive || state.MicrophoneActive {
		t.Fatalf("muted-call state = %+v, want InCall=true CameraActive=false MicrophoneActive=false", state)
	}
	if len(state.CameraUsers) != 0 || len(state.MicrophoneUsers) != 0 {
		t.Fatalf("expected empty CameraUsers and MicrophoneUsers, got %v and %v", state.CameraUsers, state.MicrophoneUsers)
	}
	if cbApp != "Zoom" {
		t.Fatalf("callback app = %q, want Zoom", cbApp)
	}
}

func TestStartBacksOffPollingWhenIdle(t *testing.T) {
	oldDetectCallState := detectCallState
	defer func() {
		detectCallState = oldDetectCallState
	}()

	var calls atomic.Int32
	detectCallState = func() (bool, bool, []string) {
		calls.Add(1)
		return false, false, nil
	}

	d := NewDetector()
	d.Start(50 * time.Millisecond)
	time.Sleep(125 * time.Millisecond)
	d.Stop()

	if got := calls.Load(); got != 1 {
		t.Fatalf("detectCallState called %d times while idle, want only initial poll", got)
	}
}

func TestStopWaitsForPollingGoroutineAndRestartsCleanly(t *testing.T) {
	oldDetectCallState := detectCallState
	defer func() {
		detectCallState = oldDetectCallState
	}()

	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	enteredPoll := make(chan struct{}, 1)
	releasePoll := make(chan struct{})
	var blockNext atomic.Bool

	detectCallState = func() (bool, bool, []string) {
		cur := inFlight.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		if blockNext.CompareAndSwap(true, false) {
			enteredPoll <- struct{}{}
			<-releasePoll
		}
		inFlight.Add(-1)
		return true, false, []string{"Zoom"}
	}

	d := NewDetector()
	d.Start(10 * time.Millisecond)

	blockNext.Store(true)
	<-enteredPoll

	stopDone := make(chan struct{})
	go func() {
		d.Stop()
		close(stopDone)
	}()

	// Stop must still be waiting while the polling goroutine is mid-update.
	select {
	case <-stopDone:
		t.Fatal("Stop returned before in-flight poll exited")
	case <-time.After(25 * time.Millisecond):
	}

	close(releasePoll)
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop timed out waiting for polling goroutine")
	}

	// Restart and stop again to ensure zero concurrent loops.
	d.Start(10 * time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	d.Stop()

	if got := maxConcurrent.Load(); got > 1 {
		t.Fatalf("max concurrent detectCallState calls = %d, want 1", got)
	}
}

func TestParseSourceOutputsSkipsCorkedAndMonitors(t *testing.T) {
	corkedAndMonitorOnly := `
Source Output #11
	Driver: PipeWire
	Corked: yes
	Properties:
		media.name = "AudioStream"
		application.name = "Firefox"

Source Output #12
	Driver: PipeWire
	Corked: no
	Properties:
		media.name = "Peak detect"
		application.name = "PulseAudio Volume Control"
		application.id = "org.PulseAudio.pavucontrol"

Source Output #13
	Driver: PipeWire
	Corked: no
	Properties:
		media.name = "Desktop loopback"
		application.name = "ScreenMon"
		stream.monitor = "true"
`
	users, active := parseSourceOutputs(corkedAndMonitorOnly)
	if active {
		t.Fatalf("active = true for corked/monitor-only stanzas, want false (users=%v)", users)
	}
	if len(users) != 0 {
		t.Fatalf("users = %v, want empty", users)
	}

	withUncorkedCall := corkedAndMonitorOnly + `
Source Output #14
	Driver: PipeWire
	Corked: no
	Properties:
		media.name = "AudioStream"
		application.name = "Firefox"

Source Output #15
	Driver: PipeWire
	Corked: no
	Properties:
		media.name = "WEBRTC VoiceEngine"
		application.name = "WEBRTC VoiceEngine"
		application.process.binary = "brave"
`
	users, active = parseSourceOutputs(withUncorkedCall)
	if !active {
		t.Fatal("active = false when uncorked non-monitor source-outputs exist, want true")
	}
	want := []string{"Firefox", "Brave"}
	if !reflect.DeepEqual(users, want) {
		t.Fatalf("users = %v, want %v", users, want)
	}
}

func TestAlsaMicrophoneActiveAt(t *testing.T) {
	root := t.TempDir()

	writeStatus := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	if alsaMicrophoneActiveAt(root) {
		t.Fatal("expected false for empty asound root")
	}

	// Running playback stream (pcm0p) and closed/prepared capture streams (pcm0c) must NOT trigger mic active.
	writeStatus("card0/pcm0p/sub0/status", "state: RUNNING\nowner_pid   : 100\n")
	writeStatus("card0/pcm0c/sub0/status", "closed\n")
	writeStatus("card1/pcm0c/sub0/status", "state: PREPARED\nowner_pid   : 200\n")

	if alsaMicrophoneActiveAt(root) {
		t.Fatal("expected false when only playback is RUNNING and capture is closed/PREPARED")
	}

	// Active capture substream must return true.
	writeStatus("card1/pcm0c/sub1/status", "state: RUNNING\nowner_pid   : 201\n")
	if !alsaMicrophoneActiveAt(root) {
		t.Fatal("expected true when a capture substream has state: RUNNING")
	}
}

func TestIsVideoCallURL(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://meet.google.com", false},
		{"https://meet.google.com/", false},
		{"https://meet.google.com/?authuser=0", false},
		{"https://meet.google.com/landing", false},
		{"https://meet.google.com/landing?hs=197", false},
		{"https://meet.google.com/abc-defg-hij", true},
		{"https://meet.google.com/abc-defg-hij?authuser=1", true},
		{"https://us02web.zoom.us/j/81234567890", true},
		{"https://zoom.us/wc/81234567890/start", true},
		{"https://zoom.us/", false},
		{"https://teams.microsoft.com/l/meetup-join/19%3ameeting_xyz", true},
		{"https://company.webex.com/meet/room", true},
		{"https://app.slack.com/huddle/T123/C456", true},
		{"https://discord.com/channels/12345/67890", true},
		{"https://discord.com/", false},
	}

	for _, tc := range cases {
		if got := isVideoCallURL(tc.url); got != tc.want {
			t.Fatalf("isVideoCallURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}
