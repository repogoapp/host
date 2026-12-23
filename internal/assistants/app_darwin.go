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

// axTrusted is false only when the host may control no app at all; on
// macOS 27.3 and later it's true when the user allowed it some apps.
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
// NULL, with the error reading the menu bar in axerr. The caller releases it.
static CFArrayRef menuItems(pid_t pid, NSString *menuTitle, int *axerr) {
	AXUIElementRef app = AXUIElementCreateApplication(pid);
	// A hung app would otherwise block each call for AX's 6 s default.
	AXUIElementSetMessagingTimeout(app, 1.0);
	CFTypeRef bar = NULL, menus = NULL;
	CFArrayRef found = NULL;
	*axerr = AXUIElementCopyAttributeValue(app, kAXMenuBarAttribute, &bar);
	if (*axerr == kAXErrorSuccess && bar &&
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

// flat is an attribute's text on one line, "" for none.
static NSString *flat(AXUIElementRef el, CFStringRef attribute) {
	CFTypeRef value = NULL;
	AXUIElementCopyAttributeValue(el, attribute, &value);
	NSString *text = value && [(__bridge id)value isKindOfClass:[NSString class]] ? [(__bridge NSString *)value copy] : @"";
	if (value) CFRelease(value);
	return [[text componentsSeparatedByCharactersInSet:[NSCharacterSet characterSetWithCharactersInString:@"\n\t"]] componentsJoinedByString:@" "];
}

// collectIn walks an element, in order, adding each one with a description
// to out as "button\tdescription\tvalue", button being 1 or 0.
static void collectIn(AXUIElementRef el, NSMutableString *out, int depth) {
	if (depth > 60) return;
	NSString *desc = flat(el, kAXDescriptionAttribute);
	if (desc.length > 0)
		[out appendFormat:@"%d\t%@\t%@\n", [flat(el, kAXRoleAttribute) isEqual:(__bridge id)kAXButtonRole], desc, flat(el, kAXValueAttribute)];
	CFTypeRef children = NULL;
	if (AXUIElementCopyAttributeValue(el, kAXChildrenAttribute, &children) == kAXErrorSuccess && children) {
		for (id child in (__bridge NSArray *)children) collectIn((__bridge AXUIElementRef)child, out, depth + 1);
		CFRelease(children);
	}
}

// readWindow is collectIn over the app's windows with that title, or NULL
// when its windows can't be read, with the error in axerr. The caller frees it.
static char *readWindow(pid_t pid, const char *windowTitle, int *axerr) {
	@autoreleasepool {
	AXUIElementRef app = AXUIElementCreateApplication(pid);
	AXUIElementSetMessagingTimeout(app, 1.0);
	NSString *title = [NSString stringWithUTF8String:windowTitle];
	NSMutableString *out = [NSMutableString string];
	CFTypeRef windows = NULL;
	*axerr = AXUIElementCopyAttributeValue(app, kAXWindowsAttribute, &windows);
	if (*axerr == kAXErrorSuccess && windows) {
		for (id window in (__bridge NSArray *)windows)
			if ([flat((__bridge AXUIElementRef)window, kAXTitleAttribute) isEqual:title])
				collectIn((__bridge AXUIElementRef)window, out, 0);
		CFRelease(windows);
	}
	CFRelease(app);
	return *axerr == kAXErrorSuccess ? strdup(out.UTF8String) : NULL;
	}
}

// buttonIn is the first button with that description under el, or NULL.
static AXUIElementRef buttonIn(AXUIElementRef el, NSString *description, int depth) {
	if (depth > 60) return NULL;
	CFTypeRef role = NULL, desc = NULL;
	AXUIElementCopyAttributeValue(el, kAXRoleAttribute, &role);
	AXUIElementCopyAttributeValue(el, kAXDescriptionAttribute, &desc);
	BOOL match = role && desc && [(__bridge id)role isEqual:(__bridge id)kAXButtonRole] && [(__bridge id)desc isEqual:description];
	if (role) CFRelease(role);
	if (desc) CFRelease(desc);
	if (match) return (AXUIElementRef)CFRetain(el);
	CFTypeRef children = NULL;
	AXUIElementRef found = NULL;
	if (AXUIElementCopyAttributeValue(el, kAXChildrenAttribute, &children) == kAXErrorSuccess && children) {
		for (id child in (__bridge NSArray *)children) {
			found = buttonIn((__bridge AXUIElementRef)child, description, depth + 1);
			if (found) break;
		}
		CFRelease(children);
	}
	return found;
}

// pressButton presses the first button with that description in the app's
// windows: 0 pressed, 1 none found, 2 failed, with the error reading its
// windows in axerr. ChatGPT (Electron) shows its page to Accessibility
// seconds after AXEnhancedUserInterface goes on, so the caller retries; it's
// set only while off, as setting it again rebuilds the page, and goes off
// once pressed, as it slows window animations.
static int pressButton(pid_t pid, const char *description, int *axerr) {
	@autoreleasepool {
	AXUIElementRef app = AXUIElementCreateApplication(pid);
	AXUIElementSetMessagingTimeout(app, 1.0);
	CFTypeRef enhanced = NULL;
	AXUIElementCopyAttributeValue(app, CFSTR("AXEnhancedUserInterface"), &enhanced);
	if (!enhanced || !CFEqual(enhanced, kCFBooleanTrue))
		AXUIElementSetAttributeValue(app, CFSTR("AXEnhancedUserInterface"), kCFBooleanTrue);
	if (enhanced) CFRelease(enhanced);
	NSString *wanted = [NSString stringWithUTF8String:description];
	CFTypeRef windows = NULL;
	AXUIElementRef button = NULL;
	*axerr = AXUIElementCopyAttributeValue(app, kAXWindowsAttribute, &windows);
	if (*axerr == kAXErrorSuccess && windows) {
		for (id window in (__bridge NSArray *)windows) {
			button = buttonIn((__bridge AXUIElementRef)window, wanted, 0);
			if (button) break;
		}
		CFRelease(windows);
	}
	if (!button) {
		CFRelease(app);
		return 1;
	}
	AXError err = AXUIElementPerformAction(button, kAXPressAction);
	CFRelease(button);
	AXUIElementSetAttributeValue(app, CFSTR("AXEnhancedUserInterface"), kCFBooleanFalse);
	CFRelease(app);
	return err == kAXErrorSuccess ? 0 : 2;
	}
}

// readMenu lists a menu as "enabled\ttitle" lines, or NULL when the app
// has no such menu or refused (axerr). The caller frees it.
static char *readMenu(pid_t pid, const char *menuTitle, int *axerr) {
	@autoreleasepool {
	CFArrayRef items = menuItems(pid, [NSString stringWithUTF8String:menuTitle], axerr);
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
// item, 2 when the press failed, with a refusal in axerr.
static int pressMenu(pid_t pid, const char *menuTitle, const char *itemTitle, int *axerr) {
	@autoreleasepool {
	CFArrayRef items = menuItems(pid, [NSString stringWithUTF8String:menuTitle], axerr);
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

// refused is an Accessibility call macOS turned down: on 27.3 and later the
// host can be allowed some apps and not this one.
func refused(axerr C.int) bool { return axerr == C.kAXErrorAPIDisabled }

// readAppMenu reads one of an app's menu bar menus through Accessibility.
func readAppMenu(pid int, title string) (menu, error) {
	if C.axTrusted() == 0 {
		return nil, errNotTrusted()
	}
	ctitle := C.CString(title)
	defer C.free(unsafe.Pointer(ctitle))
	var axerr C.int
	raw := C.readMenu(C.pid_t(pid), ctitle, &axerr)
	if raw == nil {
		if refused(axerr) {
			return nil, errNotTrusted()
		}
		return nil, fmt.Errorf("the app has no %s menu", title)
	}
	defer C.free(unsafe.Pointer(raw))
	return parseMenu(C.GoString(raw)), nil
}

// readAppWindow reads an app's windows with that title through Accessibility.
func readAppWindow(pid int, title string) (window, error) {
	if C.axTrusted() == 0 {
		return nil, errNotTrusted()
	}
	ctitle := C.CString(title)
	defer C.free(unsafe.Pointer(ctitle))
	var axerr C.int
	raw := C.readWindow(C.pid_t(pid), ctitle, &axerr)
	if raw == nil {
		if refused(axerr) {
			return nil, errNotTrusted()
		}
		return nil, fmt.Errorf("couldn't read the app's %s window", title)
	}
	defer C.free(unsafe.Pointer(raw))
	return parseWindow(C.GoString(raw)), nil
}

// pressAppButton presses a button in an app's windows by its description;
// errNoButton when none shows one.
func pressAppButton(pid int, description string) error {
	if C.axTrusted() == 0 {
		return errNotTrusted()
	}
	cdesc := C.CString(description)
	defer C.free(unsafe.Pointer(cdesc))
	var axerr C.int
	switch C.pressButton(C.pid_t(pid), cdesc, &axerr) {
	case 0:
		return nil
	case 1:
		if refused(axerr) {
			return errNotTrusted()
		}
		return errNoButton
	default:
		return fmt.Errorf("couldn't press %s", description)
	}
}

// pressAppMenu presses an item in one of an app's menu bar menus.
func pressAppMenu(pid int, title, item string) error {
	if C.axTrusted() == 0 {
		return errNotTrusted()
	}
	ctitle, citem := C.CString(title), C.CString(item)
	defer C.free(unsafe.Pointer(ctitle))
	defer C.free(unsafe.Pointer(citem))
	var axerr C.int
	switch C.pressMenu(C.pid_t(pid), ctitle, citem, &axerr) {
	case 0:
		return nil
	case 1:
		if refused(axerr) {
			return errNotTrusted()
		}
		return fmt.Errorf("the %s menu has no %s", title, item)
	default:
		return fmt.Errorf("couldn't press %s", item)
	}
}
