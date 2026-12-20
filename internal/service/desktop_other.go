//go:build !darwin

package service

import "context"

// DesktopEnvironment is for the macOS desktop app's login item; elsewhere
// there is none.
func DesktopEnvironment(context.Context) error { return nil }
