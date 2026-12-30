//go:build darwin && cgo

package thumbnail

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework CoreGraphics -framework ImageIO -framework AVFoundation -framework CoreMedia
#include <stdlib.h>
#import <Foundation/Foundation.h>
#import <ImageIO/ImageIO.h>
#import <AVFoundation/AVFoundation.h>

// pixels draws image as premultiplied RGBA rows, for the caller to free.
static void *pixels(CGImageRef image, int *width, int *height) {
	size_t w = CGImageGetWidth(image), h = CGImageGetHeight(image);
	void *data = calloc(w * h, 4);
	if (!data) return NULL;
	CGColorSpaceRef space = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
	CGContextRef context = CGBitmapContextCreate(data, w, h, 8, w * 4, space,
		(CGBitmapInfo)kCGImageAlphaPremultipliedLast | kCGBitmapByteOrder32Big);
	CGColorSpaceRelease(space);
	if (!context) { free(data); return NULL; }
	CGContextDrawImage(context, CGRectMake(0, 0, w, h), image);
	CGContextRelease(context);
	*width = (int)w;
	*height = (int)h;
	return data;
}

static void *drawPicture(const char *path, int side, int *width, int *height) {
	@autoreleasepool {
	NSURL *url = [NSURL fileURLWithPath:@(path)];
	CGImageSourceRef source = CGImageSourceCreateWithURL((__bridge CFURLRef)url,
		(__bridge CFDictionaryRef)@{(id)kCGImageSourceShouldCache: @NO});
	if (!source) return NULL;
	CGImageRef image = CGImageSourceCreateThumbnailAtIndex(source, 0, (__bridge CFDictionaryRef)@{
		(id)kCGImageSourceCreateThumbnailFromImageAlways: @YES,
		(id)kCGImageSourceCreateThumbnailWithTransform: @YES,
		(id)kCGImageSourceThumbnailMaxPixelSize: @(side),
	});
	CFRelease(source);
	if (!image) return NULL;
	void *data = pixels(image, width, height);
	CGImageRelease(image);
	return data;
	}
}

// drawFrame is the video's frame seconds in, or at part of its length when
// seconds is 0; NULL past its end.
static void *drawFrame(const char *path, int side, double seconds, double part, int *width, int *height) {
	@autoreleasepool {
	AVURLAsset *asset = [AVURLAsset URLAssetWithURL:[NSURL fileURLWithPath:@(path)] options:nil];
	double length = CMTimeGetSeconds(asset.duration);
	if (!(length > 0) || seconds >= length) return NULL;
	AVAssetImageGenerator *generator = [AVAssetImageGenerator assetImageGeneratorWithAsset:asset];
	generator.appliesPreferredTrackTransform = YES;
	generator.maximumSize = CGSizeMake(side, side);
	generator.requestedTimeToleranceBefore = kCMTimeZero;
	generator.requestedTimeToleranceAfter = CMTimeMakeWithSeconds(0.5, 600);
	CMTime at = CMTimeMakeWithSeconds(seconds > 0 ? seconds : length * part, 600);
	// Its replacement answers on a queue, to be waited for just the same.
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
	CGImageRef image = [generator copyCGImageAtTime:at actualTime:NULL error:NULL];
#pragma clang diagnostic pop
	if (!image) return NULL;
	void *data = pixels(image, width, height);
	CGImageRelease(image);
	return data;
	}
}
*/
import "C"

import (
	"errors"
	"image"
	"unsafe"
)

var errUnreadable = errors.New("thumbnail: macOS can't draw it")

func picture(path string) (*image.RGBA, error) {
	name := C.CString(path)
	defer C.free(unsafe.Pointer(name))
	var width, height C.int
	return drawn(C.drawPicture(name, side, &width, &height), &width, &height)
}

func frame(path string, at moment) (*image.RGBA, error) {
	name := C.CString(path)
	defer C.free(unsafe.Pointer(name))
	var width, height C.int
	return drawn(C.drawFrame(name, side, C.double(at.seconds), C.double(at.part), &width, &height), &width, &height)
}

func drawn(data unsafe.Pointer, width, height *C.int) (*image.RGBA, error) {
	if data == nil {
		return nil, errUnreadable
	}
	defer C.free(data)
	w, h := int(*width), int(*height)
	return &image.RGBA{Pix: C.GoBytes(data, C.int(w*h*4)), Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, nil
}
