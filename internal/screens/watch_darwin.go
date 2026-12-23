package screens

import (
	"context"
	"time"
)

// sharingSetting is launchd's file of what's switched on and off, which macOS
// rewrites when Screen Sharing or Remote Management is.
const sharingSetting = "/private/var/db/com.apple.xpc.launchd/disabled.plist"

// sharingNow asks launchd again, so the next screens.list reads the answer too.
func sharingNow(ctx context.Context) bool {
	sharing.mu.Lock()
	sharing.at = time.Time{}
	sharing.mu.Unlock()
	return sharingOn(ctx)
}
