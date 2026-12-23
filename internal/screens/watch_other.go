//go:build !darwin

package screens

import "context"

// Only a Mac's display comes and goes with a setting.
const sharingSetting = ""

func sharingNow(context.Context) bool { return false }
