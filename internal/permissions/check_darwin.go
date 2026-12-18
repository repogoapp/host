//go:build darwin && cgo

package permissions

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework ApplicationServices -framework CoreGraphics
#include <stdlib.h>
#include <dlfcn.h>
#import <Foundation/Foundation.h>
#import <ApplicationServices/ApplicationServices.h>
#import <CoreGraphics/CoreGraphics.h>

// axTrustedFor is whether this process may control every app in ids, a
// comma-separated list of bundle ids ("" for any control at all): app by app
// on macOS 27.3 and later, where the user allows each, else any control.
// With ask, macOS asks the user for what's missing, without waiting: 27.3
// may show nothing and only list the host under Recently Requested. The
// per-app key is looked up when it runs, so a build on an older SDK still
// checks app by app on 27.3.
static int axTrustedFor(const char *ids, int ask) {
	@autoreleasepool {
	NSMutableDictionary *opts = [NSMutableDictionary dictionary];
	if (ask) opts[(__bridge NSString *)kAXTrustedCheckOptionPrompt] = @YES;
	CFStringRef *target = dlsym(RTLD_DEFAULT, "kAXTrustedCheckOptionTargetBundleIdentifier");
	if (ids[0] != 0 && target && *target)
		opts[(__bridge NSString *)*target] = [[NSString stringWithUTF8String:ids] componentsSeparatedByString:@","];
	return AXIsProcessTrustedWithOptions((__bridge CFDictionaryRef)opts);
	}
}
*/
import "C"

import (
	"strings"
	"unsafe"
)

// MayControl is whether the host may control every app in bundleIDs, or any
// app with none. With ask, macOS asks the user for what's missing. A running
// host may not see a grant made after it started: Probe does.
func MayControl(bundleIDs []string, ask bool) bool {
	cids := C.CString(strings.Join(bundleIDs, ","))
	defer C.free(unsafe.Pointer(cids))
	cask := C.int(0)
	if ask {
		cask = 1
	}
	return C.axTrustedFor(cids, cask) != 0
}

// MayRecordScreen is whether the host may capture the screen, as Skydive's
// replies are read. Never asks.
func MayRecordScreen() bool { return bool(C.CGPreflightScreenCaptureAccess()) }

// askRecordScreen shows macOS's Screen Recording dialog, unless the user
// already refused it: then macOS shows nothing and only Settings can allow it.
func askRecordScreen() { C.CGRequestScreenCaptureAccess() }
