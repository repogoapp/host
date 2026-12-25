//go:build !darwin || !cgo

package screens

// launches is empty: only a Mac runs simulators.
func launches() map[string]int64 { return nil }

func runningApp(int) string { return "" }
