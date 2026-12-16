//go:build darwin && cgo

package assistants

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework ApplicationServices
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <libproc.h>
#import <Foundation/Foundation.h>
#import <ApplicationServices/ApplicationServices.h>

static int axTrusted(void) { return AXIsProcessTrusted(); }

// appPID is this user's process with that exact name, 0 when there's none,
// or -1 when the process list can't be read.
static int appPID(const char *want) {
	int n = proc_listallpids(NULL, 0);
	if (n <= 0) return -1;
	pid_t *pids = calloc(n + 64, sizeof(pid_t));
	n = proc_listallpids(pids, (n + 64) * sizeof(pid_t));
	int found = n < 0 ? -1 : 0;
	uid_t me = getuid();
	for (int i = 0; i < n && found == 0; i++) {
		char name[2 * MAXCOMLEN + 1];
		struct proc_bsdshortinfo info;
		if (proc_name(pids[i], name, sizeof name) <= 0 || strcmp(name, want) != 0) continue;
		if (proc_pidinfo(pids[i], PROC_PIDT_SHORTBSDINFO, 0, &info, sizeof info) == sizeof info && info.pbsi_uid == me)
			found = pids[i];
	}
	free(pids);
	return found;
}

// menuItems is the items of the app's menu bar menu with that title, or
// NULL. The caller releases it.
static CFArrayRef menuItems(pid_t pid, NSString *menuTitle) {
	AXUIElementRef app = AXUIElementCreateApplication(pid);
	// A hung app would otherwise block each call for AX's 6 s default.
	AXUIElementSetMessagingTimeout(app, 1.0);
	CFTypeRef bar = NULL, menus = NULL;
	CFArrayRef found = NULL;
	if (AXUIElementCopyAttributeValue(app, kAXMenuBarAttribute, &bar) == kAXErrorSuccess && bar &&
	    AXUIElementCopyAttributeValue(bar, kAXChildrenAttribute, &menus) == kAXErrorSuccess && menus) {
		for (id item in (__bridge NSArray *)menus) {
			CFTypeRef title = NULL;
			AXUIElementCopyAttributeValue((__bridge AXUIElementRef)item, kAXTitleAttribute, &title);
			BOOL match = title && [(__bridge id)title isEqual:menuTitle];
			if (title) CFRelease(title);
			if (!match) continue;
			// A menu bar item holds one menu, which holds the items.
			CFTypeRef children = NULL, items = NULL;
			if (AXUIElementCopyAttributeValue((__bridge AXUIElementRef)item, kAXChildrenAttribute, &children) == kAXErrorSuccess && children) {
				NSArray *list = (__bridge NSArray *)children;
				if (list.count > 0 &&
				    AXUIElementCopyAttributeValue((__bridge AXUIElementRef)list[0], kAXChildrenAttribute, &items) == kAXErrorSuccess)
					found = (CFArrayRef)items;
				CFRelease(children);
			}
			break;
		}
	}
	if (menus) CFRelease(menus);
	if (bar) CFRelease(bar);
	CFRelease(app);
	return found;
}

// readMenu lists a menu as "enabled\ttitle" lines, or NULL when the app
// has no such menu. The caller frees it.
static char *readMenu(pid_t pid, const char *menuTitle) {
	@autoreleasepool {
	CFArrayRef items = menuItems(pid, [NSString stringWithUTF8String:menuTitle]);
	if (!items) return NULL;
	NSMutableString *out = [NSMutableString string];
	for (id item in (__bridge NSArray *)items) {
		CFTypeRef title = NULL, enabled = NULL;
		AXUIElementCopyAttributeValue((__bridge AXUIElementRef)item, kAXTitleAttribute, &title);
		AXUIElementCopyAttributeValue((__bridge AXUIElementRef)item, kAXEnabledAttribute, &enabled);
		if (title && [(__bridge id)title isKindOfClass:[NSString class]] && [(__bridge NSString *)title length] > 0)
			[out appendFormat:@"%d\t%@\n", enabled && CFBooleanGetValue(enabled) ? 1 : 0, (__bridge NSString *)title];
		if (title) CFRelease(title);
		if (enabled) CFRelease(enabled);
	}
	CFRelease(items);
	return strdup(out.UTF8String);
	}
}

// pressMenu presses a menu's item: 0 when pressed, 1 when there's no such
// item, 2 when the press failed.
static int pressMenu(pid_t pid, const char *menuTitle, const char *itemTitle) {
	@autoreleasepool {
	CFArrayRef items = menuItems(pid, [NSString stringWithUTF8String:menuTitle]);
	if (!items) return 1;
	NSString *wanted = [NSString stringWithUTF8String:itemTitle];
	int result = 1;
	for (id item in (__bridge NSArray *)items) {
		CFTypeRef title = NULL;
		AXUIElementCopyAttributeValue((__bridge AXUIElementRef)item, kAXTitleAttribute, &title);
		BOOL match = title && [(__bridge id)title isEqual:wanted];
		if (title) CFRelease(title);
		if (!match) continue;
		result = AXUIElementPerformAction((__bridge AXUIElementRef)item, kAXPressAction) == kAXErrorSuccess ? 0 : 2;
		break;
	}
	CFRelease(items);
	return result;
	}
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

// appPID is this user's process with that exact name, or 0.
func appPID(name string) (int, error) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	pid := int(C.appPID(cname))
	if pid < 0 {
		return 0, errors.New("couldn't list processes")
	}
	return pid, nil
}

// readAppMenu reads one of an app's menu bar menus through Accessibility.
func readAppMenu(pid int, title string) (menu, error) {
	if C.axTrusted() == 0 {
		return nil, ErrNotTrusted
	}
	ctitle := C.CString(title)
	defer C.free(unsafe.Pointer(ctitle))
	raw := C.readMenu(C.pid_t(pid), ctitle)
	if raw == nil {
		return nil, fmt.Errorf("the app has no %s menu", title)
	}
	defer C.free(unsafe.Pointer(raw))
	return parseMenu(C.GoString(raw)), nil
}

// pressAppMenu presses an item in one of an app's menu bar menus.
func pressAppMenu(pid int, title, item string) error {
	if C.axTrusted() == 0 {
		return ErrNotTrusted
	}
	ctitle, citem := C.CString(title), C.CString(item)
	defer C.free(unsafe.Pointer(ctitle))
	defer C.free(unsafe.Pointer(citem))
	switch C.pressMenu(C.pid_t(pid), ctitle, citem) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("the %s menu has no %s", title, item)
	default:
		return fmt.Errorf("couldn't press %s", item)
	}
}
