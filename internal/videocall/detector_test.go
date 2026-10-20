package videocall

import (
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
	if callbackApp != "Zoom" {
		t.Fatalf("callback app = %q, want Zoom", callbackApp)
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
