//go:build darwin && cgo

package desktop

/*
#cgo LDFLAGS: -framework IOKit
#import <ApplicationServices/ApplicationServices.h>
#import <Foundation/Foundation.h>
#import <IOKit/pwr_mgt/IOPMLib.h>
#include <libproc.h>

static IOPMAssertionID wakeLogin(void) {
	IOPMAssertionID id = kIOPMNullAssertionID;
	IOPMAssertionDeclareUserActivity(CFSTR("Remote Desktop"), kIOPMUserActiveLocal, &id);
	return id;
}

// Secure input can belong to loginwindow even with the display asleep.
static pid_t loginOwner(void) {
	NSDictionary *session = CFBridgingRelease(CGSessionCopyCurrentDictionary());
	if (![session[@"CGSSessionScreenIsLocked"] boolValue] || ![session[@"kCGSSessionOnConsoleKey"] boolValue]
		|| CGDisplayIsAsleep(CGMainDisplayID())) return 0;
	pid_t pid = [session[@"kCGSSessionSecureInputPID"] intValue];
	char path[PROC_PIDPATHINFO_MAXSIZE];
	if (pid <= 0 || proc_pidpath(pid, path, sizeof(path)) <= 0) return 0;
	return strcmp(path, "/System/Library/CoreServices/loginwindow.app/Contents/MacOS/loginwindow") == 0 ? pid : 0;
}

// App control can allow other apps but refuse loginwindow. Only veto secure
// input when Accessibility can see the focused element. Never read its value.
static int loginFocused(pid_t pid) {
	if (!AXIsProcessTrusted()) return true;
	AXUIElementRef app = AXUIElementCreateApplication(pid);
	AXUIElementSetMessagingTimeout(app, 0.15);
	CFTypeRef field = NULL, subrole = NULL, enabled = NULL;
	AXError result = AXUIElementCopyAttributeValue(app, kAXFocusedUIElementAttribute, &field);
	CFRelease(app);
	if (result != kAXErrorSuccess || !field) return true;
	bool ready = CFGetTypeID(field) == AXUIElementGetTypeID();
	if (ready) {
		AXUIElementSetMessagingTimeout((AXUIElementRef)field, 0.15);
		ready = AXUIElementCopyAttributeValue((AXUIElementRef)field, kAXSubroleAttribute, &subrole) == kAXErrorSuccess
			&& CFEqual(subrole, kAXSecureTextFieldSubrole)
			&& AXUIElementCopyAttributeValue((AXUIElementRef)field, kAXEnabledAttribute, &enabled) == kAXErrorSuccess
			&& CFEqual(enabled, kCFBooleanTrue);
	}
	if (enabled) CFRelease(enabled);
	if (subrole) CFRelease(subrole);
	CFRelease(field);
	return ready;
}
*/
import "C"

// WakeLogin declares activity for the duration of one unlock.
func WakeLogin() func() {
	id := C.wakeLogin()
	return func() {
		if id != C.kIOPMNullAssertionID {
			C.IOPMAssertionRelease(id)
		}
	}
}

// LoginReady checks the console session, not a cached desktop push.
func LoginReady() bool {
	pid := C.loginOwner()
	return pid > 0 && C.loginFocused(pid) != 0 && Locked()
}
