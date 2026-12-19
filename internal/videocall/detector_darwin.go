//go:build darwin

package videocall

/*
#cgo LDFLAGS: -framework CoreMediaIO -framework CoreFoundation -framework CoreAudio

#include <CoreMediaIO/CMIOHardware.h>
#include <CoreAudio/CoreAudio.h>
#include <CoreFoundation/CoreFoundation.h>

// Check if any camera device is currently in use
int isCameraInUse() {
    CMIOObjectPropertyAddress prop = {
        kCMIOHardwarePropertyDevices,
        kCMIOObjectPropertyScopeGlobal,
        kCMIOObjectPropertyElementMain
    };

    UInt32 dataSize = 0;
    OSStatus status = CMIOObjectGetPropertyDataSize(
        kCMIOObjectSystemObject,
        &prop,
        0, NULL,
        &dataSize
    );
    if (status != kCMIOHardwareNoError) {
        return 0;
    }

    int deviceCount = dataSize / sizeof(CMIODeviceID);
    if (deviceCount == 0) {
        return 0;
    }

    CMIODeviceID *devices = (CMIODeviceID *)malloc(dataSize);
    if (devices == NULL) {
        return 0;
    }

    status = CMIOObjectGetPropertyData(
        kCMIOObjectSystemObject,
        &prop,
        0, NULL,
        dataSize,
        &dataSize,
        devices
    );
    if (status != kCMIOHardwareNoError) {
        free(devices);
        return 0;
    }

    int inUse = 0;
    CMIOObjectPropertyAddress runningProp = {
        kCMIODevicePropertyDeviceIsRunningSomewhere,
        kCMIOObjectPropertyScopeGlobal,
        kCMIOObjectPropertyElementMain
    };

    for (int i = 0; i < deviceCount; i++) {
        UInt32 isRunning = 0;
        UInt32 propSize = sizeof(isRunning);

        status = CMIOObjectGetPropertyData(
            devices[i],
            &runningProp,
            0, NULL,
            propSize,
            &propSize,
            &isRunning
        );
        if (status == kCMIOHardwareNoError && isRunning) {
            inUse = 1;
            break;
        }
    }

    free(devices);
    return inUse;
}

// Check if any audio input device is currently in use
int isMicrophoneInUse() {
    AudioObjectPropertyAddress prop = {
        kAudioHardwarePropertyDevices,
        kAudioObjectPropertyScopeGlobal,
        kAudioObjectPropertyElementMain
    };

    UInt32 dataSize = 0;
    OSStatus status = AudioObjectGetPropertyDataSize(
        kAudioObjectSystemObject,
        &prop,
        0, NULL,
        &dataSize
    );
    if (status != noErr) {
        return 0;
    }

    int deviceCount = dataSize / sizeof(AudioDeviceID);
    if (deviceCount == 0) {
        return 0;
    }

    AudioDeviceID *devices = (AudioDeviceID *)malloc(dataSize);
    if (devices == NULL) {
        return 0;
    }

    status = AudioObjectGetPropertyData(
        kAudioObjectSystemObject,
        &prop,
        0, NULL,
        &dataSize,
        devices
    );
    if (status != noErr) {
        free(devices);
        return 0;
    }

    int inUse = 0;

    for (int i = 0; i < deviceCount; i++) {
        // Check if this device has input streams
        AudioObjectPropertyAddress inputProp = {
            kAudioDevicePropertyStreams,
            kAudioDevicePropertyScopeInput,
            kAudioObjectPropertyElementMain
        };

        UInt32 streamSize = 0;
        status = AudioObjectGetPropertyDataSize(
            devices[i],
            &inputProp,
            0, NULL,
            &streamSize
        );
        if (status != noErr || streamSize == 0) {
            continue; // Not an input device
        }

        // Check if device is running
        AudioObjectPropertyAddress runningProp = {
            kAudioDevicePropertyDeviceIsRunningSomewhere,
            kAudioDevicePropertyScopeInput,
            kAudioObjectPropertyElementMain
        };

        UInt32 isRunning = 0;
        UInt32 propSize = sizeof(isRunning);

        status = AudioObjectGetPropertyData(
            devices[i],
            &runningProp,
            0, NULL,
            &propSize,
            &isRunning
        );
        if (status == noErr && isRunning) {
            inUse = 1;
            break;
        }
    }

    free(devices);
    return inUse;
}
*/
import "C"

import (
	"context"
	"os/exec"
	"strings"
)

// isCameraActive checks if any camera device is currently in use on macOS
func isCameraActive() bool {
	return C.isCameraInUse() != 0
}

// isMicrophoneActive checks if any microphone is currently in use on macOS
func isMicrophoneActive() bool {
	return C.isMicrophoneInUse() != 0
}

func defaultDetectCallState() (bool, bool, []string) {
	cameraActive := isCameraActive()
	micActive := isMicrophoneActive()
	callApps := detectCallApps(cameraActive || micActive)
	return cameraActive, micActive, callApps
}

// detectCallApps identifies active call apps while avoiding AppleEvents/osascript
// when both camera and microphone are inactive.
func detectCallApps(mediaActive bool) []string {
	if mediaActive {
		if browserCall := detectBrowserCall(); browserCall != "" {
			return []string{browserCall}
		}
	}
	return detectNativeCallApps(mediaActive)
}

// detectBrowserCall checks browser tabs for video call URLs
func detectBrowserCall() string {
	// Check each browser for video call URLs
	// The script checks if app is running and gets URL in one call
	browsers := []struct {
		name   string
		script string
	}{
		{
			name: "Brave",
			script: `if application "Brave Browser" is running then
				tell application "Brave Browser" to get URL of active tab of front window
			end if`,
		},
		{
			name: "Chrome",
			script: `if application "Google Chrome" is running then
				tell application "Google Chrome" to get URL of active tab of front window
			end if`,
		},
		{
			name: "Arc",
			script: `if application "Arc" is running then
				tell application "Arc" to get URL of active tab of front window
			end if`,
		},
		{
			name: "Safari",
			script: `if application "Safari" is running then
				tell application "Safari" to get URL of current tab of front window
			end if`,
		},
		{
			name: "Edge",
			script: `if application "Microsoft Edge" is running then
				tell application "Microsoft Edge" to get URL of active tab of front window
			end if`,
		},
	}

	for _, browser := range browsers {
		ctx, cancel := context.WithTimeout(context.Background(), subprocessTimeout)
		output, err := exec.CommandContext(ctx, "osascript", "-e", browser.script).Output()
		cancel()
		if err != nil {
			continue
		}

		url := strings.TrimSpace(string(output))
		if url != "" && isVideoCallURL(url) {
			return browser.name
		}
	}

	return ""
}

// detectNativeCallApps detects native video call apps that are in a call.
// Window checks using osascript are only run when mediaActive is true.
func detectNativeCallApps(mediaActive bool) []string {
	var result []string

	// Check for Zoom call process (CptHost only runs during active calls)
	if isProcessRunning("CptHost") {
		result = append(result, "Zoom")
	}

	if !mediaActive {
		return result
	}

	// Check for FaceTime call - avconferenced is always running, so check for active FaceTime window
	if isProcessRunning("FaceTime") {
		// FaceTime app must be running AND have a window (indicates active call)
		if hasWindowWithTitle("FaceTime", "") {
			result = append(result, "FaceTime")
		}
	}

	// Check for Teams call
	if isProcessRunning("MSTeams") || isProcessRunning("Microsoft Teams") {
		// Teams is trickier - check window title for "Meeting"
		if hasWindowWithTitle("Microsoft Teams", "Meeting") || hasWindowWithTitle("Microsoft Teams", "Call") {
			result = append(result, "Teams")
		}
	}

	// Check Slack huddle
	if isProcessRunning("Slack") {
		if hasWindowWithTitle("Slack", "Huddle") {
			result = append(result, "Slack")
		}
	}

	return result
}

// isProcessRunning checks if a process with the given name is running
func isProcessRunning(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), subprocessTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "pgrep", "-x", name).Run() == nil
}

// hasWindowWithTitle checks if an app has a window containing the given text
// If titleContains is empty, just checks if any window exists
func hasWindowWithTitle(appName, titleContains string) bool {
	var script string
	if titleContains == "" {
		// Just check if any window exists
		script = `tell application "System Events"
			tell process "` + appName + `"
				return (count of windows) > 0
			end tell
		end tell`
	} else {
		script = `tell application "System Events"
			tell process "` + appName + `"
				repeat with w in windows
					if name of w contains "` + titleContains + `" then return true
				end repeat
			end tell
			return false
		end tell`
	}

	ctx, cancel := context.WithTimeout(context.Background(), subprocessTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "osascript", "-e", script).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(output)) == "true"
}
