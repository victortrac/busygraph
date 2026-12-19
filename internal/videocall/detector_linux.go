//go:build linux

package videocall

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func defaultDetectCallState() (bool, bool, []string) {
	seen := make(map[string]bool)
	var callApps []string

	addApp := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			callApps = append(callApps, name)
		}
	}

	cameraActive := false

	// PipeWire: one dump gives both active video state and application names.
	pwCtx, pwCancel := context.WithTimeout(context.Background(), subprocessTimeout)
	output, err := exec.CommandContext(pwCtx, "pw-dump").Output()
	pwCancel()
	if err == nil {
		data := string(output)
		if strings.Contains(data, `"Stream/Input/Video"`) {
			cameraActive = true
		}
		for _, app := range parsePipeWireVideoUsers(data) {
			addApp(app)
		}
	}

	// /proc covers non-PipeWire systems and native apps that open V4L2 directly.
	procUsers, procCameraActive := scanProcVideoUsers()
	if procCameraActive {
		cameraActive = true
	}
	for _, app := range procUsers {
		addApp(app)
	}

	micUsers, micActive := pulseAudioMicrophoneUsers()
	for _, app := range micUsers {
		if knownVideoCallApps[app] {
			addApp(app)
		}
	}
	if !micActive {
		micActive = alsaMicrophoneActive()
	}

	return cameraActive, micActive, callApps
}

func scanProcVideoUsers() ([]string, bool) {
	seen := make(map[string]bool)
	var result []string

	addApp := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}

	cameraActive := false
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return result, false
	}
	for _, entry := range entries {
		pid := entry.Name()
		if !entry.IsDir() || pid[0] < '0' || pid[0] > '9' {
			continue
		}
		fdDir := filepath.Join("/proc", pid, "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if strings.HasPrefix(target, "/dev/video") {
				comm := readProcComm(pid)
				if comm == "udevd" || comm == "systemd-udevd" || comm == "" {
					continue
				}
				cameraActive = true
				addApp(mapLinuxProcessToApp(comm))
			}
		}
	}

	return result, cameraActive
}

// readProcComm reads /proc/<pid>/comm and returns the trimmed process name.
func readProcComm(pid string) string {
	data, err := os.ReadFile("/proc/" + pid + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func pulseAudioMicrophoneUsers() ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), subprocessTimeout)
	defer cancel()

	output, err := exec.CommandContext(ctx, "pactl", "list", "source-outputs").Output()
	if err != nil {
		return make([]string, 0), false
	}
	return parseSourceOutputs(string(output))
}

func alsaMicrophoneActive() bool {
	return alsaMicrophoneActiveAt("/proc/asound")
}

// parsePipeWireVideoUsers extracts app names from pw-dump JSON output by
// looking for nodes with media.class "Stream/Input/Video" (active video
// capture streams) and reading their application.name property.
func parsePipeWireVideoUsers(data string) []string {
	var objects []struct {
		Info struct {
			Props map[string]json.RawMessage `json:"props"`
		} `json:"info"`
	}
	if err := json.Unmarshal([]byte(data), &objects); err != nil {
		return nil
	}

	var result []string
	seen := make(map[string]bool)
	for _, obj := range objects {
		var mediaClass string
		if raw, ok := obj.Info.Props["media.class"]; ok {
			json.Unmarshal(raw, &mediaClass)
		}
		if mediaClass != "Stream/Input/Video" {
			continue
		}
		var appName string
		if raw, ok := obj.Info.Props["application.name"]; ok {
			json.Unmarshal(raw, &appName)
		}
		if appName == "" {
			continue
		}
		mapped := mapLinuxProcessToApp(appName)
		if mapped != "" && !seen[mapped] {
			seen[mapped] = true
			result = append(result, mapped)
		}
	}
	return result
}
