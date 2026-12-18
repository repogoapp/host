//go:build !(darwin && cgo)

package capture

// Off macOS there is no RepoGo Mic, and no default input to change.

func HasDevice(string) bool      { return false }
func StartRepoGoMic() error      { return nil }
func StopRepoGoMic() error       { return nil }
func RestoreDefaultInput() error { return nil }
func LeaveRepoGoMic() error      { return nil }
func ReadAudioOutput()           {}
