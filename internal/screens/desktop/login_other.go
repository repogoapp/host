//go:build !darwin || !cgo

package desktop

func WakeLogin() func() { return func() {} }
func LoginReady() bool  { return false }
