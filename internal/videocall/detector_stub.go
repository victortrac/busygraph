//go:build !darwin && !linux

package videocall

func defaultDetectCallState() (bool, bool, []string) {
	return false, false, nil
}
