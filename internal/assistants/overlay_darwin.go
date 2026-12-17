//go:build darwin && cgo

package assistants

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework CoreGraphics -framework Vision
#include <stdlib.h>
#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <Vision/Vision.h>

// overlayWindows fills ids, up to max, with the app's on-screen windows
// with no title that cover the main display, where it draws over everything
// (it may have several, one per kind of drawing), and returns how many.
static int overlayWindows(pid_t pid, unsigned int *ids, int max) {
	@autoreleasepool {
	CGRect screen = CGDisplayBounds(CGMainDisplayID());
	NSArray *list = CFBridgingRelease(CGWindowListCopyWindowInfo(kCGWindowListOptionOnScreenOnly, kCGNullWindowID));
	int n = 0;
	for (NSDictionary *w in list) {
		if (n == max) break;
		if ([w[(id)kCGWindowOwnerPID] intValue] != pid) continue;
		NSString *name = w[(id)kCGWindowName];
		if (name.length > 0) continue;
		CGRect bounds;
		if (!CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)w[(id)kCGWindowBounds], &bounds)) continue;
		if (CGRectContainsRect(bounds, screen)) ids[n++] = [w[(id)kCGWindowNumber] unsignedIntValue];
	}
	return n;
	}
}

// readText is the text Vision recognizes in the image file, a line per
// observation top to bottom, or NULL when it can't read the file. The caller
// frees it.
static char *readText(const char *path) {
	@autoreleasepool {
	NSURL *url = [NSURL fileURLWithPath:[NSString stringWithUTF8String:path]];
	VNRecognizeTextRequest *request = [[VNRecognizeTextRequest alloc] init];
	request.recognitionLevel = VNRequestTextRecognitionLevelAccurate;
	VNImageRequestHandler *handler = [[VNImageRequestHandler alloc] initWithURL:url options:@{}];
	if (![handler performRequests:@[request] error:nil]) return NULL;
	NSMutableArray *lines = [NSMutableArray array];
	for (VNRecognizedTextObservation *o in request.results) {
		NSString *line = [o topCandidates:1].firstObject.string;
		if (line.length > 0) [lines addObject:line];
	}
	return strdup([lines componentsJoinedByString:@"\n"].UTF8String);
	}
}
*/
import "C"

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"
)

// readOverlay is the text the app has drawn in its overlay windows, each
// read off a capture of that window alone: what's behind isn't in it. ""
// when it has no overlay or draws nothing readable.
func readOverlay(ctx context.Context, pid int) (string, error) {
	var ids [8]C.uint
	n := int(C.overlayWindows(C.pid_t(pid), &ids[0], C.int(len(ids))))
	if n == 0 {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "repogo-overlay")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var texts []string
	for _, id := range ids[:n] {
		text, err := readWindow(ctx, dir, uint(id))
		if err != nil {
			return "", err
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// readWindow captures one window alone into dir and reads its text.
func readWindow(ctx context.Context, dir string, id uint) (string, error) {
	window := strconv.FormatUint(uint64(id), 10)
	file := filepath.Join(dir, window+".png")
	// -o leaves out the window's shadow, -l captures only that window.
	if out, err := exec.CommandContext(ctx, "screencapture", "-x", "-o", "-t", "png",
		"-l", window, file).CombinedOutput(); err != nil {
		return "", errors.New("capture the overlay: " + string(out))
	}
	cpath := C.CString(file)
	defer C.free(unsafe.Pointer(cpath))
	raw := C.readText(cpath)
	if raw == nil {
		return "", errors.New("couldn't read the overlay's capture")
	}
	defer C.free(unsafe.Pointer(raw))
	return C.GoString(raw), nil
}
