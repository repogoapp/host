//go:build !darwin || !cgo

package permissions

// MayControl is true off macOS, which has no such permission to ask for.
func MayControl([]string, bool) bool { return true }

func MayRecordScreen() bool { return true }

func askRecordScreen() {}
