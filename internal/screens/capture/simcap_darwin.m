// Live view of an iOS simulator through Xcode's private SimulatorKit, the way
// Simulator.app and idb read it: the device's framebuffer IOSurface as it
// renders (no window, no Screen Recording permission), encoded to H.264 with
// VideoToolbox, and touches sent back as native HID events.
// Adapted from serve-sim (Apache-2.0): https://github.com/expo/serve-sim

#import <Accelerate/Accelerate.h>
#import <Carbon/Carbon.h>
#import <CoreGraphics/CoreGraphics.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <Foundation/Foundation.h>
#import <IOSurface/IOSurfaceRef.h>
#import <VideoToolbox/VideoToolbox.h>
#import <dlfcn.h>
#import <mach/mach.h>
#import "simcap_darwin.h"
#import <os/lock.h>
#import <stdatomic.h>
#import <objc/message.h>
#import <objc/runtime.h>
#import <unistd.h>
#import <xpc/xpc.h>

#include "simcap_darwin.h"
#include "uhid_darwin.h"
#include "simax_darwin.h"
#include "surface_darwin.h"
#include "hinge_darwin.h"

// The stream's shape: the old host's tuning for remote control. A short side
// over 720 px costs encode and decode time for little gain in legibility.
// A Mac screen (simcap_screen_start) keeps more: its text is smaller.
static int gMaxShortSide = 720;
static const int64_t kMinFrameGapNs = 1000000000LL / 60;
// How early a frame may be: a 60 Hz screen's come a little unevenly, and each
// held to the full gap would arrive late, and push the one after it later.
static const int64_t kFrameSlackNs = 4000000LL;
// The starting bitrate; the host's pacer moves it (simcap_bitrate).
static int gBitRate = 4000000;

// Motion and stillness. While the picture changes, a quantizer floor keeps
// each frame coarse enough to cross the link quickly: on a whole-screen
// change, about 50 KB instead of 117 KB (measured on an M3 Pro, low-latency
// rate control at 8 Mbps). Once the picture has been still for kStillNs the
// floor lifts and the same picture goes again, kSharpenFrames times: the
// encoder spends about 27, 34 and 11 KB on them, refining what you read.
static const int kMotionMinQP = 26;
static const int64_t kStillNs = 300000000LL;
static const int kSharpenFrames = 3;
static int gMinQP = kMotionMinQP;  // the floor on the session now; 0 for none
static int gSharpenLeft;
static uint64_t gChange;            // counts new pictures, so a stale timer does nothing
static void sharpen(uint64_t change);

// Whether the screen goes to an app on this Mac as its own surface, with
// nothing encoded, rather than as video.
static BOOL gSharing;
static dispatch_queue_t gQueue;        // every capture and encoder field below
static int gOut = -1;
static NSObject *gIO;
static NSArray<NSObject *> *gDescriptors;
static NSMutableDictionary<NSValue *, NSUUID *> *gCallbacks;
static uint32_t gLastSeed;
static BOOL gHaveSeed;
static int64_t gNextFrameNs;  // when the next frame is due, kMinFrameGapNs apart on average
static BOOL gTrailingPending;
static VTCompressionSessionRef gSession;
static BOOL gSessionIsNew;  // it hasn't encoded a frame yet
static VTPixelTransferSessionRef gTransfer;
// gScaledW and gScaledH are the source scaled, before any turn; gTargetW and
// gTargetH are what the encoder takes, turned.
static size_t gSourceW, gSourceH, gScaledW, gScaledH, gTargetW, gTargetH;
// gTurn is the quarter turns, clockwise, that show the screen upright: a
// simulator's framebuffer stays in the device's portrait while its screen
// turns. Frames are turned before they're encoded, so the phone's video
// is upright and picture in picture takes its shape. gSessionTurn is the
// turn the encoder was made for.
static int gTurn, gSessionTurn;
static VTPixelRotationSessionRef gRotation;
// BGRA buffers at the scaled size and at the turned one, while turned.
static CVPixelBufferPoolRef gScalePool, gTurnPool;
// Each framebuffer descriptor's screen ID, by its index in gDescriptors.
static NSArray<NSNumber *> *gScreenIDs;
// The panel CoreDevice reports active: captured, and where touches go. 0
// until it reports (or on a runtime without display info): the largest.
static _Atomic uint32_t gActiveScreen;
// Writes to stdout come from the encoder and the display poll.
static os_unfair_lock gWriteLock = OS_UNFAIR_LOCK_INIT;
// gForceKeyframe makes the next frame a keyframe; gLastPixels is the last
// frame of pixels (a Mac screen's, an emulator's), to encode again for one.
static BOOL gForceKeyframe;
static CVPixelBufferRef gLastPixels;
// Pacing: how many frames the host lets this encode now, -1 for every
// frame (a host or phone that doesn't pace). At 0 the newest frame waits
// in gHeld, replacing an older one, until the host allows another.
static int gCredit = -1;
static CVPixelBufferRef gHeld;
static void capture(void);
static IOSurfaceRef currentSurface(void);

static int64_t nowNs(void) { return (int64_t)clock_gettime_nsec_np(CLOCK_UPTIME_RAW); }

static int fail(char *err, int len, int code, NSString *why) {
  snprintf(err, len, "%s", why.UTF8String);
  return code;
}

static NSObject *findDevice(NSString *developerDir, NSString *udid) {
  Class contextClass = NSClassFromString(@"SimServiceContext");
  if (!contextClass) return nil;
  NSError *error = nil;
  id context = ((id (*)(id, SEL, id, NSError **))objc_msgSend)(
      contextClass, NSSelectorFromString(@"sharedServiceContextForDeveloperDir:error:"), developerDir, &error);
  if (!context) return nil;
  id set = ((id (*)(id, SEL, NSError **))objc_msgSend)(
      context, NSSelectorFromString(@"defaultDeviceSetWithError:"), &error);
  for (NSObject *device in [set valueForKey:@"devices"]) {
    if ([[(NSUUID *)[device valueForKey:@"UDID"] UUIDString] isEqualToString:udid]) return device;
  }
  return nil;
}

// MARK: - Encoding

static void writeAll(NSData *data) {
  os_unfair_lock_lock(&gWriteLock);
  const uint8_t *bytes = data.bytes;
  size_t left = data.length;
  while (left > 0) {
    ssize_t n = write(gOut, bytes, left);
    if (n <= 0) _exit(0);  // the host closed the stream
    bytes += n;
    left -= (size_t)n;
  }
  os_unfair_lock_unlock(&gWriteLock);
}

// A message for the host rather than a frame: JSON, its length's top bit set.
static void tellHost(NSDictionary *message) {
  NSData *json = [NSJSONSerialization dataWithJSONObject:message options:0 error:nil];
  if (!json) return;
  NSMutableData *out = [NSMutableData data];
  uint32_t length = CFSwapInt32HostToBig((uint32_t)json.length | 0x80000000u);
  [out appendBytes:&length length:4];
  [out appendData:json];
  writeAll(out);
}

// Writes one encoded frame as a message: its length (4 bytes, big-endian),
// its capture time (8 bytes, big-endian microseconds on the uptime clock),
// then its NAL units each behind a 4-byte length, parameter sets first on a
// keyframe. The host passes the message on as it is, so a frame never waits
// for the next to show it ended.
static void appendLength(NSMutableData *out, uint32_t length) {
  uint32_t big = CFSwapInt32HostToBig(length);
  [out appendBytes:&big length:4];
}

static void giveCreditBack(void);

// When the last frame was written, INT64_MAX while one is. A slow link holds
// the write, and with it the encoder: that wait isn't the encoder's.
static _Atomic int64_t gFrameWritten;

// The encoder is done with a frame. frameRef is the semaphore of whoever
// waits for a session's first; signaled before the write, which a slow link
// can hold up.
static void encoded(void *ref, void *frameRef, OSStatus status, VTEncodeInfoFlags flags, CMSampleBufferRef sample) {
  if (frameRef) dispatch_semaphore_signal((__bridge dispatch_semaphore_t)frameRef);
  // Nothing came out (an error, or low-latency rate control dropped the
  // frame): the host's pacer is still waiting for the frame it allowed, so
  // the credit it spent goes back, or the stream would wait forever.
  if (status != noErr || !sample || !CMSampleBufferDataIsReady(sample)) {
    giveCreditBack();
    return;
  }
  NSMutableData *out = [NSMutableData dataWithLength:12];
  CMTime pts = CMSampleBufferGetPresentationTimeStamp(sample);
  uint64_t capturedUS = CMTIME_IS_VALID(pts) ? (uint64_t)(CMTimeGetSeconds(pts) * 1000000.0) : 0;
  uint64_t bigTime = CFSwapInt64HostToBig(capturedUS);
  memcpy((uint8_t *)out.mutableBytes + 4, &bigTime, 8);
  CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sample, false);
  BOOL keyframe = YES;
  if (attachments && CFArrayGetCount(attachments) > 0) {
    CFDictionaryRef first = CFArrayGetValueAtIndex(attachments, 0);
    keyframe = !CFDictionaryContainsKey(first, kCMSampleAttachmentKey_NotSync);
  }
  if (keyframe) {
    CMFormatDescriptionRef format = CMSampleBufferGetFormatDescription(sample);
    size_t count = 0;
    CMVideoFormatDescriptionGetH264ParameterSetAtIndex(format, 0, NULL, NULL, &count, NULL);
    for (size_t i = 0; i < count; i++) {
      const uint8_t *set = NULL;
      size_t size = 0;
      if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(format, i, &set, &size, NULL, NULL) == noErr) {
        appendLength(out, (uint32_t)size);
        [out appendBytes:set length:size];
      }
    }
  }
  // VideoToolbox's output is already NAL units behind 4-byte lengths.
  CMBlockBufferRef block = CMSampleBufferGetDataBuffer(sample);
  size_t total = CMBlockBufferGetDataLength(block);
  NSUInteger at = out.length;
  [out increaseLengthBy:total];
  if (CMBlockBufferCopyDataBytes(block, 0, total, (uint8_t *)out.mutableBytes + at) != noErr) return;
  uint32_t length = CFSwapInt32HostToBig((uint32_t)(out.length - 4));
  memcpy(out.mutableBytes, &length, 4);
  atomic_store(&gFrameWritten, INT64_MAX);
  writeAll(out);
  atomic_store(&gFrameWritten, nowNs());
}

static void endSession(void) {
  if (gSession) {
    VTCompressionSessionInvalidate(gSession);
    CFRelease(gSession);
    gSession = NULL;
  }
  if (gScalePool) CVPixelBufferPoolRelease(gScalePool);
  if (gTurnPool) CVPixelBufferPoolRelease(gTurnPool);
  gScalePool = gTurnPool = NULL;
}

static CVPixelBufferPoolRef bgraPool(size_t width, size_t height) {
  NSDictionary *attrs = @{
    (__bridge NSString *)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA),
    (__bridge NSString *)kCVPixelBufferWidthKey: @(width),
    (__bridge NSString *)kCVPixelBufferHeightKey: @(height),
    (__bridge NSString *)kCVPixelBufferIOSurfacePropertiesKey: @{},
  };
  CVPixelBufferPoolRef pool = NULL;
  CVPixelBufferPoolCreate(NULL, NULL, (__bridge CFDictionaryRef)attrs, &pool);
  return pool;
}

// How long one call into the video encoder may take. Its calls ask the
// system's encoder (VTEncoderXPCService) and wait for it, and now and then it
// never answers: on the review VM, where encoding is the software
// VCPRealtimeEncoder, the service and this process end up each waiting on
// the other. It happened in the first encode (11-23, 11-30) and mid-view,
// on a sharpening re-encode (12-10), and the phone waited on a frame
// forever. On SIMCAP_EXIT_ENCODER_STALLED the host starts a fresh capture.
static const int64_t kEncoderCallLimitNs = 3 * NSEC_PER_SEC;

// When the encoder call in progress began, 0 when none is.
static _Atomic int64_t gEncoderCallSince;

// Runs call, one call into the encoder, on this thread. If it hasn't returned
// within kEncoderCallLimitNs, frame writes aside, this process ends: the call can't be cancelled,
// and the thread it holds would hold every frame after.
static void withEncoder(void (^call)(void)) {
  static dispatch_source_t watchdog;
  static dispatch_once_t once;
  dispatch_once(&once, ^{
    watchdog = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0,
                                      dispatch_get_global_queue(QOS_CLASS_UTILITY, 0));
    dispatch_source_set_timer(watchdog, dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC / 2), NSEC_PER_SEC / 2,
                              NSEC_PER_SEC / 10);
    dispatch_source_set_event_handler(watchdog, ^{
      int64_t since = atomic_load(&gEncoderCallSince);
      if (since == 0 || nowNs() - MAX(since, atomic_load(&gFrameWritten)) < kEncoderCallLimitNs) return;
      fprintf(stderr, "the video encoder stopped answering\n");
      _exit(SIMCAP_EXIT_ENCODER_STALLED);
    });
    dispatch_resume(watchdog);
  });
  atomic_store(&gEncoderCallSince, nowNs());
  call();
  atomic_store(&gEncoderCallSince, 0);
}

// VTCompressionSessionCreate with spec, within the call limit.
static OSStatus createSession(NSDictionary *spec, VTCompressionSessionRef *session) {
  __block OSStatus status;
  withEncoder(^{
    status = VTCompressionSessionCreate(NULL, (int32_t)gTargetW, (int32_t)gTargetH, kCMVideoCodecType_H264,
                                        (__bridge CFDictionaryRef)spec, NULL, NULL, encoded, NULL, session);
  });
  return status;
}

static NSDictionary *lowLatencySpec(void) {
  return @{
    (__bridge NSString *)kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder: @YES,
    (__bridge NSString *)kVTVideoEncoderSpecification_EnableLowLatencyRateControl: @YES,
  };
}

// With a session of its own, off gQueue. A process's first session takes
// 170 ms or more, which the first picture would wait for.
void simcap_warm(void) {
  if (gSharing) return;
  dispatch_async(dispatch_get_global_queue(QOS_CLASS_USER_INTERACTIVE, 0), ^{
    VTCompressionSessionRef session = NULL;
    if (VTCompressionSessionCreate(NULL, 720, 720, kCMVideoCodecType_H264,
                                   (__bridge CFDictionaryRef)lowLatencySpec(), NULL, NULL, NULL, NULL, &session) != noErr)
      return;
    VTCompressionSessionPrepareToEncodeFrames(session);
    VTCompressionSessionInvalidate(session);
    CFRelease(session);
  });
}

// An encoder for the source's size, scaled so its short side is at most 720
// px, then turned by gTurn: a new size or turn starts a new one, at a keyframe.
static BOOL ensureSession(size_t width, size_t height) {
  if (gSession && width == gSourceW && height == gSourceH && gTurn == gSessionTurn) return YES;
  endSession();
  double scale = MIN(1.0, (double)gMaxShortSide / (double)MIN(width, height));
  gScaledW = ((size_t)(width * scale)) & ~1;
  gScaledH = ((size_t)(height * scale)) & ~1;
  BOOL sideways = gTurn % 2 == 1;
  gTargetW = sideways ? gScaledH : gScaledW;
  gTargetH = sideways ? gScaledW : gScaledH;
  gSourceW = width;
  gSourceH = height;
  gSessionTurn = gTurn;
  if (gTurn != 0) {
    if (!gRotation && VTPixelRotationSessionCreate(NULL, &gRotation) != noErr) return NO;
    CFStringRef turns[] = {kVTRotation_0, kVTRotation_CW90, kVTRotation_180, kVTRotation_CCW90};
    VTSessionSetProperty(gRotation, kVTPixelRotationPropertyKey_Rotation, turns[gTurn]);
    BOOL scales = gScaledW != width || gScaledH != height;
    if (scales) gScalePool = bgraPool(gScaledW, gScaledH);
    gTurnPool = bgraPool(gTargetW, gTargetH);
    if (!gTurnPool || (scales && !gScalePool)) return NO;
  }
  // Low-latency rate control keeps each frame near its share of the
  // bitrate, where the default lets one swell to several times it (half
  // the largest scrolling frame, measured on an M3 Pro). Where the encoder
  // doesn't offer it, the default.
  NSDictionary *lowLatency = lowLatencySpec();
  NSDictionary *plain = @{(__bridge NSString *)kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder: @YES};
  BOOL isLowLatency = YES;
  if (createSession(lowLatency, &gSession) != noErr) {
    isLowLatency = NO;
    if (createSession(plain, &gSession) != noErr) {
      gSession = NULL;
      return NO;
    }
  }
  withEncoder(^{
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue);
    // Reordering would hold each frame for the next: latency a live screen doesn't need.
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse);
    // Low-latency rate control takes the constrained profiles.
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_ProfileLevel,
                         isLowLatency ? kVTProfileLevel_H264_ConstrainedHigh_AutoLevel : kVTProfileLevel_H264_Main_AutoLevel);
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_AverageBitRate, (__bridge CFNumberRef)@(gBitRate));
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_ExpectedFrameRate, (__bridge CFNumberRef)@60);
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, (__bridge CFNumberRef)@10);
    VTSessionSetProperty(gSession, kVTCompressionPropertyKey_MinAllowedFrameQP, (__bridge CFNumberRef)@(gMinQP));
    VTCompressionSessionPrepareToEncodeFrames(gSession);
  });
  gSessionIsNew = YES;
  return YES;
}

// Encodes one BGRA frame, scaled to the session's size; consumes source.
// Without credit from the host it's held instead, the newest only. Credit is
// spent only on a frame handed to the encoder: one that couldn't be would
// leave the host's pacer waiting for a frame that never comes.
static void encodePixelBuffer(CVPixelBufferRef source) {
  if (gCredit == 0) {
    if (gHeld) CVPixelBufferRelease(gHeld);
    gHeld = source;
    return;
  }
  size_t width = CVPixelBufferGetWidth(source), height = CVPixelBufferGetHeight(source);
  if (width == 0 || height == 0 || !ensureSession(width, height)) {
    CVPixelBufferRelease(source);
    return;
  }
  CVPixelBufferRef frame = source;
  if (gScaledW != width || gScaledH != height) {
    // Into the encoder's own buffers when there's no turn after.
    CVPixelBufferRef scaled = NULL;
    CVPixelBufferPoolRef pool = gTurn != 0 ? gScalePool : VTCompressionSessionGetPixelBufferPool(gSession);
    if (!pool || CVPixelBufferPoolCreatePixelBuffer(NULL, pool, &scaled) != kCVReturnSuccess) {
      CVPixelBufferRelease(source);
      return;
    }
    if (!gTransfer) VTPixelTransferSessionCreate(NULL, &gTransfer);
    VTPixelTransferSessionTransferImage(gTransfer, source, scaled);
    CVPixelBufferRelease(source);
    frame = scaled;
  }
  if (gTurn != 0) {
    CVPixelBufferRef turned = NULL;
    if (CVPixelBufferPoolCreatePixelBuffer(NULL, gTurnPool, &turned) != kCVReturnSuccess ||
        VTPixelRotationSessionRotateImage(gRotation, frame, turned) != noErr) {
      if (turned) CVPixelBufferRelease(turned);
      CVPixelBufferRelease(frame);
      return;
    }
    CVPixelBufferRelease(frame);
    frame = turned;
  }
  NSDictionary *options = nil;
  if (gForceKeyframe) {
    options = @{(__bridge NSString *)kVTEncodeFrameOptionKey_ForceKeyFrame: @YES};
    gForceKeyframe = NO;
  }
  __block OSStatus status;
  // A session finishes setting up during its first frame, in the background.
  // A changed property and a second frame meanwhile lock this process and the
  // system's encoder against each other, so the first comes out alone.
  dispatch_semaphore_t first = gSessionIsNew ? dispatch_semaphore_create(0) : nil;
  withEncoder(^{
    status = VTCompressionSessionEncodeFrame(gSession, frame, CMTimeMake(nowNs(), 1000000000), kCMTimeInvalid,
                                             (__bridge CFDictionaryRef)options, (__bridge void *)first, NULL);
    if (first && status == noErr) dispatch_semaphore_wait(first, DISPATCH_TIME_FOREVER);
  });
  gSessionIsNew = gSessionIsNew && status != noErr;
  if (status == noErr && gCredit > 0) gCredit--;
  CVPixelBufferRelease(frame);
}

// The encoder made nothing of a frame it was handed: its credit back, and a
// frame held for credit goes now. Called from the encoder's thread.
static void giveCreditBack(void) {
  dispatch_async(gQueue, ^{
    if (gCredit != 0) return;  // unpaced, or the host already allowed another
    gCredit = 1;
    if (gHeld) {
      CVPixelBufferRef held = gHeld;
      gHeld = NULL;
      encodePixelBuffer(held);
    }
  });
}

static void encodeSurface(IOSurfaceRef surface) {
  CVPixelBufferRef source = NULL;
  NSDictionary *attrs = @{(__bridge NSString *)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA)};
  if (CVPixelBufferCreateWithIOSurface(NULL, surface, (__bridge CFDictionaryRef)attrs, &source) != kCVReturnSuccess) return;
  encodePixelBuffer(source);
}

// MARK: - Motion and stillness

// Sets the quantizer floor, 0 for none. (Resetting the property with NULL
// fails, kVTParameterErr, and leaves the floor on; 0 lifts it.)
static void setMinQP(int qp) {
  if (qp == gMinQP) return;
  gMinQP = qp;
  if (gSession) {
    withEncoder(^{
      VTSessionSetProperty(gSession, kVTCompressionPropertyKey_MinAllowedFrameQP, (__bridge CFNumberRef)@(qp));
    });
  }
}

// The newest picture again, as a delta on what the phone has: a simulator's
// surface, or a Mac's or emulator's last pixels.
static void encodeAgain(void) {
  if (gDescriptors.count > 0) {
    IOSurfaceRef surface = currentSurface();
    if (surface) encodeSurface(surface);
  } else if (gLastPixels) {
    encodePixelBuffer(CVPixelBufferRetain(gLastPixels));
  }
}

// A new picture is about to be encoded: coarse, and sharpened once it's
// been still for kStillNs. On gQueue.
static void sawChange(void) {
  setMinQP(kMotionMinQP);
  gSharpenLeft = kSharpenFrames;
  uint64_t change = ++gChange;
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, kStillNs), gQueue, ^{ sharpen(change); });
}

// Still since `change`: the same picture at full quality, kSharpenFrames
// times, a frame's time apart. A newer picture cancels it.
static void sharpen(uint64_t change) {
  if (change != gChange || gSharpenLeft <= 0) return;
  gSharpenLeft--;
  setMinQP(0);
  encodeAgain();
  if (gSharpenLeft > 0) {
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, kStillNs / 3), gQueue, ^{ sharpen(change); });
  }
}

// The host's pacer sets the bitrate as the link allows.
void simcap_bitrate(int bitsPerSecond) {
  if (!gQueue || bitsPerSecond <= 0) return;
  dispatch_async(gQueue, ^{
    gBitRate = bitsPerSecond;
    if (gSession) {
      withEncoder(^{
        VTSessionSetProperty(gSession, kVTCompressionPropertyKey_AverageBitRate, (__bridge CFNumberRef)@(gBitRate));
      });
    }
  });
}

// MARK: - Mac screen

// Starts the encoder alone, for frames that come as pixels (a Mac screen
// over VNC, an Android emulator's display) rather than from a simulator's
// framebuffer.
void simcap_screen_start(int out, int maxShortSide, int bitRate) {
  gOut = out;
  gMaxShortSide = maxShortSide;
  gBitRate = bitRate;
  gQueue = dispatch_queue_create("app.repogo.screencap", dispatch_queue_attr_make_with_qos_class(
                                                            DISPATCH_QUEUE_SERIAL, QOS_CLASS_USER_INTERACTIVE, 0));
}

// Hands an emulator's frame to the app, which keeps showing its surface: the
// last few are held here, so none is drawn over while it's on screen. One the
// app can't take now is tried again while it's the newest. False when it's gone.
static BOOL sharePixels(CVPixelBufferRef buffer) {
  static CVPixelBufferRef sent[4];
  static int next;
  switch (surface_send(CVPixelBufferGetIOSurface(buffer), gTurn)) {
    case SurfaceSent:
      if (sent[next]) CVPixelBufferRelease(sent[next]);
      sent[next] = CVPixelBufferRetain(buffer);
      next = (next + 1) % 4;
      return YES;
    case SurfaceBusy: {
      CVPixelBufferRetain(buffer);
      dispatch_after(dispatch_time(DISPATCH_TIME_NOW, kMinFrameGapNs), gQueue, ^{
        if (gSharing && gLastPixels == buffer) sharePixels(buffer);
        CVPixelBufferRelease(buffer);
      });
      return YES;
    }
    case SurfaceGone:
      gSharing = NO;
      gForceKeyframe = YES;
      return NO;
  }
}

// Sends one frame of pixels, stride bytes a row: BGRA, or RGBA when rgba
// (an emulator's), swapped to BGRA as they're copied.
void simcap_encode_pixels(const void *pixels, int width, int height, int stride, int rgba) {
  // Buffers from a pool for the frame's size, made again when it changes;
  // only the one capture thread calls this.
  static CVPixelBufferPoolRef pool;
  static int poolW, poolH;
  if (!pool || poolW != width || poolH != height) {
    if (pool) CVPixelBufferPoolRelease(pool);
    pool = NULL;
    NSDictionary *attrs = @{
      (__bridge NSString *)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA),
      (__bridge NSString *)kCVPixelBufferWidthKey: @(width),
      (__bridge NSString *)kCVPixelBufferHeightKey: @(height),
      (__bridge NSString *)kCVPixelBufferIOSurfacePropertiesKey: @{},
    };
    if (CVPixelBufferPoolCreate(NULL, NULL, (__bridge CFDictionaryRef)attrs, &pool) != kCVReturnSuccess) return;
    poolW = width;
    poolH = height;
  }
  CVPixelBufferRef buffer = NULL;
  if (CVPixelBufferPoolCreatePixelBuffer(NULL, pool, &buffer) != kCVReturnSuccess) return;
  CVPixelBufferLockBaseAddress(buffer, 0);
  uint8_t *to = CVPixelBufferGetBaseAddress(buffer);
  size_t toStride = CVPixelBufferGetBytesPerRow(buffer);
  if (rgba) {
    vImage_Buffer from = {(void *)pixels, (vImagePixelCount)height, (vImagePixelCount)width, (size_t)stride};
    vImage_Buffer into = {to, (vImagePixelCount)height, (vImagePixelCount)width, toStride};
    const uint8_t toBGRA[4] = {2, 1, 0, 3};
    vImagePermuteChannels_ARGB8888(&from, &into, toBGRA, kvImageNoFlags);
  } else {
    for (int row = 0; row < height; row++) memcpy(to + row * toStride, (const uint8_t *)pixels + row * stride, width * 4);
  }
  CVPixelBufferUnlockBaseAddress(buffer, 0);
  dispatch_sync(gQueue, ^{
    if (gLastPixels) CVPixelBufferRelease(gLastPixels);
    gLastPixels = CVPixelBufferRetain(buffer);
    if (gSharing && sharePixels(buffer)) {
      CVPixelBufferRelease(buffer);
      return;
    }
    sawChange();
    encodePixelBuffer(buffer);
  });
}

// The host lets this encode `frames` more now, replacing what it allowed
// before (so a repeated message never adds up), and starts pacing if it
// wasn't. A frame held for credit goes at once.
void simcap_credit(int frames) {
  if (!gQueue || frames < 0) return;
  dispatch_async(gQueue, ^{
    gCredit = frames;
    if (gHeld && gCredit > 0) {
      CVPixelBufferRef held = gHeld;
      gHeld = NULL;
      encodePixelBuffer(held);
    }
  });
}

void simcap_share(const char *to) { gSharing = surface_open(to); }

void simcap_video(void) {
  if (!gQueue) return;
  dispatch_async(gQueue, ^{
    gSharing = NO;
  });
  simcap_keyframe();
}

void simcap_keyframe(void) {
  if (!gQueue) return;
  dispatch_async(gQueue, ^{
    gForceKeyframe = YES;
    if (gDescriptors.count > 0) {
      // A simulator: its surface, encoded again though its seed hasn't moved.
      gHaveSeed = NO;
      capture();
    } else if (gLastPixels) {
      encodePixelBuffer(CVPixelBufferRetain(gLastPixels));
    }
  });
}

// Turns the frames from now on: quarter turns clockwise, 0 to 3. The next
// picture comes at the new shape, as a keyframe; one that doesn't change
// waits for the host's keyframe, so a turn's first frame is the screen turning.
void simcap_turn(int turns) {
  if (!gQueue || turns < 0 || turns > 3) return;
  dispatch_async(gQueue, ^{ gTurn = turns; });
}

int simcap_current_turn(void) {
  if (!gQueue) return 0;
  __block int turns = 0;
  dispatch_sync(gQueue, ^{ turns = gTurn; });
  return turns;
}

// MARK: - Capture

// The screen to show: the active panel's surface when CoreDevice has said
// which (a foldable keeps both alive), else the largest, the main screen.
static IOSurfaceRef currentSurface(void) {
  IOSurfaceRef best = NULL, active = NULL;
  size_t bestArea = 0;
  uint32_t activeScreen = atomic_load(&gActiveScreen);
  for (NSUInteger i = 0; i < gDescriptors.count; i++) {
    id surface = ((id (*)(id, SEL))objc_msgSend)(gDescriptors[i], NSSelectorFromString(@"framebufferSurface"));
    if (!surface) continue;
    IOSurfaceRef ref = (__bridge IOSurfaceRef)surface;
    size_t area = IOSurfaceGetWidth(ref) * IOSurfaceGetHeight(ref);
    if (area == 0) continue;
    if (activeScreen && gScreenIDs[i].unsignedIntValue == activeScreen) active = ref;
    if (area > bestArea) {
      best = ref;
      bestArea = area;
    }
  }
  return active ?: best;
}

// A descriptor's screen ID from its screenProperties; 0 when it has none.
static uint32_t screenID(NSObject *descriptor) {
  SEL props = NSSelectorFromString(@"screenProperties"), idSel = NSSelectorFromString(@"screenID");
  if (![descriptor respondsToSelector:props]) return 0;
  NSObject *properties = ((id (*)(id, SEL))objc_msgSend)(descriptor, props);
  if (![properties respondsToSelector:idSel]) return 0;
  return ((uint32_t (*)(id, SEL))objc_msgSend)(properties, idSel);
}

static void capture(void);

static void captureAfter(int64_t ns) {
  if (gTrailingPending) return;
  gTrailingPending = YES;
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, ns), gQueue, ^{
    gTrailingPending = NO;
    capture();
  });
}

// Hands the screen to the app; one it can't take now is tried again, and an
// app that's gone leaves the screen going out as video. False when it has.
static BOOL share(IOSurfaceRef surface) {
  switch (surface_send(surface, gTurn)) {
    case SurfaceSent:
      return YES;
    case SurfaceBusy:
      gHaveSeed = NO;
      captureAfter(kMinFrameGapNs);
      return YES;
    case SurfaceGone:
      gSharing = NO;
      gForceKeyframe = YES;
      return NO;
  }
}

// Sends the screen when it changed, at most 60 times a second; a change
// inside the gap is sent when the gap ends, so the last frame of an
// animation is never lost.
static void capture(void) {
  IOSurfaceRef surface = currentSurface();
  if (!surface) return;
  uint32_t seed = IOSurfaceGetSeed(surface);
  if (gHaveSeed && seed == gLastSeed) return;
  int64_t now = nowNs();
  if (gNextFrameNs - now > kFrameSlackNs) {
    captureAfter(gNextFrameNs - now);
    return;
  }
  gLastSeed = seed;
  gHaveSeed = YES;
  gNextFrameNs = MAX(gNextFrameNs, now) + kMinFrameGapNs;
  if (gSharing && share(surface)) return;
  sawChange();
  encodeSurface(surface);
}

static int wireFramebuffer(char *err, int len) {
  ((void (*)(id, SEL))objc_msgSend)(gIO, NSSelectorFromString(@"updateIOPorts"));
  NSMutableArray *found = [NSMutableArray array];
  SEL pidSel = NSSelectorFromString(@"portIdentifier"), descSel = NSSelectorFromString(@"descriptor");
  for (NSObject *port in [gIO valueForKey:@"deviceIOPorts"]) {
    if (![port respondsToSelector:pidSel] || ![port respondsToSelector:descSel]) continue;
    id pid = ((id (*)(id, SEL))objc_msgSend)(port, pidSel);
    if (![[pid description] isEqualToString:@"com.apple.framebuffer.display"]) continue;
    NSObject *desc = ((id (*)(id, SEL))objc_msgSend)(port, descSel);
    if ([desc respondsToSelector:NSSelectorFromString(@"framebufferSurface")]) [found addObject:desc];
  }
  if (found.count == 0) return fail(err, len, -5, @"no framebuffer display on the simulator");
  gDescriptors = found;
  NSMutableArray *ids = [NSMutableArray array];
  for (NSObject *desc in found) [ids addObject:@(screenID(desc))];
  gScreenIDs = ids;
  gCallbacks = [NSMutableDictionary dictionary];
  SEL reg = NSSelectorFromString(
      @"registerScreenCallbacksWithUUID:callbackQueue:frameCallback:surfacesChangedCallback:propertiesChangedCallback:");
  for (NSObject *desc in found) {
    if (![desc respondsToSelector:reg]) return fail(err, len, -6, @"this Xcode's SimulatorKit has no screen callbacks");
    NSUUID *uuid = [NSUUID UUID];
    gCallbacks[[NSValue valueWithNonretainedObject:desc]] = uuid;
    void (^changed)(void) = ^{ dispatch_async(gQueue, ^{ capture(); }); };
    void (^ignored)(void) = ^{};
    ((void (*)(id, SEL, id, id, id, id, id))objc_msgSend)(desc, reg, uuid, gQueue, changed, changed, ignored);
  }
  return 0;
}

// MARK: - Input

typedef void *(*IndigoMouseFn)(CGPoint *, CGPoint *, uint32_t, int32_t, CGSize, uint32_t);
typedef void *(*IndigoButtonFn)(int32_t, int32_t, int32_t);
typedef void *(*IndigoHIDFn)(uint32_t, uint32_t, uint32_t, uint32_t);
typedef void *(*IndigoKeyFn)(uint32_t, uint32_t);
typedef void *(*IndigoCrownFn)(double);
static IndigoMouseFn gMouse;
static IndigoButtonFn gButton;
static IndigoHIDFn gArbitrary;
static IndigoKeyFn gKey;
static IndigoCrownFn gCrown;
static NSObject *gHID;
static NSObject *gDevice;
static uint32_t gEdge;
// Universal HID capabilities (iOS 26 and later); NULL when touches and keys go through
// Indigo. gVendor carries Device Hub's controls: hinge, physical orientation.
static void *gDigitizer, *gKeyboard, *gVendor;
static dispatch_source_t gDisplayTimer, gStateTimer;
// Each integrated panel's mounting rotation in degrees, by screen ID, from
// the device type; two panels make a foldable.
static NSDictionary<NSNumber *, NSNumber *> *gNativeRotations;
static NSUInteger gIntegratedPanels;

// Touch input is best-effort: a SimulatorKit without it still streams, and
// says why on stderr.
static void setUpHID(NSObject *device) {
  gMouse = (IndigoMouseFn)dlsym(RTLD_DEFAULT, "IndigoHIDMessageForMouseNSEvent");
  gButton = (IndigoButtonFn)dlsym(RTLD_DEFAULT, "IndigoHIDMessageForButton");
  gArbitrary = (IndigoHIDFn)dlsym(RTLD_DEFAULT, "IndigoHIDMessageForHIDArbitrary");
  gKey = (IndigoKeyFn)dlsym(RTLD_DEFAULT, "IndigoHIDMessageForKeyboardArbitrary");
  gCrown = (IndigoCrownFn)dlsym(RTLD_DEFAULT, "IndigoHIDMessageForDigitalCrownEvent");
  Class hidClass = NSClassFromString(@"_TtC12SimulatorKit24SimDeviceLegacyHIDClient");
  if (!gMouse || !hidClass) {
    fprintf(stderr, "simcap: no touch input (IndigoHIDMessageForMouseNSEvent %s, SimDeviceLegacyHIDClient %s)\n",
            gMouse ? "found" : "missing", hidClass ? "found" : "missing");
    return;
  }
  NSError *error = nil;
  gHID = ((id (*)(id, SEL, id, NSError **))objc_msgSend)(
      [hidClass alloc], NSSelectorFromString(@"initWithDevice:error:"), device, &error);
  if (!gHID) fprintf(stderr, "simcap: no touch input: %s\n", error.localizedDescription.UTF8String ?: "no HID client");
}

static void sendHID(void *message) {
  if (!message || !gHID) return;
  ((void (*)(id, SEL, void *, BOOL, id, id))objc_msgSend)(
      gHID, NSSelectorFromString(@"sendWithMessage:freeWhenDone:completionQueue:completion:"), message, YES, nil, nil);
}

// The edge, in the panel's native orientation, a touch starting at (x, y)
// swipes in from: 1 left, 2 top, 3 bottom, 4 right, or 0 for none.
static uint32_t touchEdge(double x, double y) {
  if (y > 0.97) return 3;
  if (x > 0.97) return 4;
  if (x < 0.03) return 1;
  if (y < 0.03) return 2;
  return 0;
}

void simcap_touch(int phase, double x, double y) {
  // A touch that starts at an edge swipes in from it, as a real screen
  // tells iOS: the bottom of a turned panel is one of its other edges.
  if (phase == 0) gEdge = touchEdge(x, y);
  if (gDigitizer) {
    struct SSCoreDeviceTouch contact = {MIN(MAX(x, 0), 1), MIN(MAX(y, 0), 1)};
    // A panel's touch service is 0x100 plus its screen ID; the main screen's is 1.
    uint32_t screen = atomic_load(&gActiveScreen);
    SSCoreDeviceSendTouches(gDigitizer, 0x100 + (screen ? screen : 1), &contact, 1, phase != 2, gEdge);
    return;
  }
  if (!gMouse) return;
  CGPoint point = CGPointMake(MIN(MAX(x, 0), 1), MIN(MAX(y, 0), 1));
  // 1 is a press or a move, 2 a release; a size of 1×1 makes the point a fraction.
  sendHID(gMouse(&point, NULL, 0x32, phase == 2 ? 2 : 1, CGSizeMake(1, 1), gEdge));
}

void simcap_button(int source, int hold_ms) {
  if (!gButton) return;
  sendHID(gButton(source, 1, 0x33));
  if (hold_ms > 0) usleep((useconds_t)hold_ms * 1000);
  sendHID(gButton(source, 2, 0x33));
}

int simcap_crown(double delta) {
  if (!gCrown || !gHID) return -1;
  sendHID(gCrown(delta));
  return 0;
}

// A hardware button by its HID page and usage, as DeviceKit's chrome.json
// names them (volume, power), sent to the digitizer target.
void simcap_hid(int page, int usage) {
  if (!gArbitrary) return;
  sendHID(gArbitrary(0x32, (uint32_t)page, (uint32_t)usage, 1));
  usleep(50 * 1000);
  sendHID(gArbitrary(0x32, (uint32_t)page, (uint32_t)usage, 2));
}

// MARK: - Buttons through dtuhidd

// Xcode 27 runs dtuhidd in every simulator. It takes a hardware button as its
// HID page and usage, where iOS 26 and later drop Indigo's button events. The
// link is plain XPC to its digitizer service, made from the port the
// simulator looks up; marked sim-to-host, or dtuhidd sees the peer but never
// a message. One link serves the capture's life, opened as it starts so a
// slow first answer (seconds, at times, on Xcode 27.2) doesn't delay a press.
static const char *const kDigitizerService = "com.apple.coredevice.feature.remote.hid.digitizer";
typedef xpc_object_t __attribute__((ns_returns_retained)) (*EndpointForPortFn)(mach_port_t, uint64_t, uint64_t);
typedef void (*Sim2HostFn)(xpc_connection_t);
// gButtonLink is only touched on gButtonQueue.
static dispatch_queue_t gButtonQueue;
static xpc_connection_t gButtonLink;
// The link's generation, and whether that generation's link has closed: an
// old link's closing must not mark the new one.
static atomic_int gButtonLinkGeneration;
static atomic_bool gButtonLinkClosed;

// Whether dtuhidd answers a barrier within two seconds: proof the link
// reaches it, not that iOS acted on anything.
static BOOL buttonLinkAnswers(xpc_connection_t link) {
  xpc_object_t request = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_bool(request, "isBarrier", true);
  dispatch_semaphore_t answered = dispatch_semaphore_create(0);
  __block atomic_bool ok = false;
  xpc_connection_send_message_with_reply(link, request, dispatch_get_global_queue(QOS_CLASS_USER_INTERACTIVE, 0),
                                         ^(xpc_object_t reply) {
                                           atomic_store(&ok, xpc_get_type(reply) == XPC_TYPE_DICTIONARY);
                                           dispatch_semaphore_signal(answered);
                                         });
  long late = dispatch_semaphore_wait(answered, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC));
  return late == 0 && atomic_load(&ok);
}

// The open link to dtuhidd, opened on first use and again after it closes;
// nil where the simulator has none.
static xpc_connection_t buttonLink(void) {
  if (gButtonLink && !atomic_load(&gButtonLinkClosed)) return gButtonLink;
  if (gButtonLink) xpc_connection_cancel(gButtonLink);
  gButtonLink = nil;
  EndpointForPortFn endpointForPort = (EndpointForPortFn)dlsym(RTLD_DEFAULT, "xpc_endpoint_create_mach_port_4sim");
  Sim2HostFn sim2host = (Sim2HostFn)dlsym(RTLD_DEFAULT, "xpc_connection_enable_sim2host_4sim");
  if (!gDevice || !endpointForPort || !sim2host) return nil;
  NSError *error = nil;
  mach_port_t port = ((mach_port_t (*)(id, SEL, NSString *, NSError **))objc_msgSend)(
      gDevice, NSSelectorFromString(@"lookup:error:"), @(kDigitizerService), &error);
  if (port == MACH_PORT_NULL) return nil;
  xpc_object_t endpoint = endpointForPort(port, 0, 0);
  xpc_connection_t link = endpoint ? xpc_connection_create_from_endpoint((xpc_endpoint_t)endpoint) : nil;
  if (!link) return nil;
  sim2host(link);
  int generation = atomic_fetch_add(&gButtonLinkGeneration, 1) + 1;
  atomic_store(&gButtonLinkClosed, false);
  xpc_connection_set_event_handler(link, ^(xpc_object_t event) {
    if (xpc_get_type(event) == XPC_TYPE_ERROR && atomic_load(&gButtonLinkGeneration) == generation)
      atomic_store(&gButtonLinkClosed, true);
  });
  xpc_connection_resume(link);
  if (!buttonLinkAnswers(link)) {
    fprintf(stderr, "simcap: dtuhidd didn't answer; buttons stay on Indigo\n");
    xpc_connection_cancel(link);
    return nil;
  }
  gButtonLink = link;
  return link;
}

static void sendButtonState(xpc_connection_t link, int page, int usage, uint64_t state) {
  xpc_object_t payload = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_uint64(payload, "usagePage", (uint64_t)page);
  xpc_dictionary_set_uint64(payload, "usageCode", (uint64_t)usage);
  xpc_dictionary_set_uint64(payload, "state", state);
  xpc_object_t message = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_string(message, "messageType", "IndigoButtonEvent");
  xpc_dictionary_set_bool(message, "isBarrier", false);
  xpc_dictionary_set_string(message, "featureIdentifier", kDigitizerService);
  xpc_dictionary_set_value(message, "payload", payload);
  xpc_connection_send_message(link, message);
}

static void openButtonLink(void) {
  gButtonQueue = dispatch_queue_create("app.repogo.simcap.buttons", dispatch_queue_attr_make_with_qos_class(
                                                                       DISPATCH_QUEUE_SERIAL, QOS_CLASS_USER_INITIATED, 0));
  // Not at once: opening it keeps dtuhidd busy for half a second, and a
  // simulator that asks about the new touchscreen meanwhile can get no answer.
  // It then ignores every touch from it. A button pressed sooner opens the link.
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC), gButtonQueue, ^{ buttonLink(); });
}

int simcap_service_button(int page, int usage, int hold_ms) {
  if (!gButtonQueue) return -1;
  __block xpc_connection_t link;
  dispatch_sync(gButtonQueue, ^{ link = buttonLink(); });
  if (!link) return -1;
  sendButtonState(link, page, usage, 1);  // down; dtuhidd's states start at 1
  if (hold_ms > 0) usleep((useconds_t)hold_ms * 1000);
  sendButtonState(link, page, usage, 2);  // up
  return atomic_load(&gButtonLinkClosed) ? -2 : 0;
}

// One keyboard key by its HID usage (page 7), pressed or released.
void simcap_key(int usage, int down) {
  if (gKeyboard) {
    SSCoreDeviceSendKey(gKeyboard, (uint32_t)usage, down != 0);
    return;
  }
  if (!gKey) return;
  sendHID(gKey((uint32_t)usage, down ? 1 : 2));
}

// Device Hub's physical orientation for a requested UIDeviceOrientation on a
// panel mounted at nativeRotation; nil for none. From serve-sim's
// SimulatorScreenOrientation.vendorControlValue.
static const char *physicalOrientation(int orientation, int nativeRotation) {
  int requested;
  switch (orientation) {
    case 1: requested = 0; break;
    case 2: requested = 180; break;
    case 3: requested = 270; break;
    case 4: requested = 90; break;
    default: return NULL;
  }
  switch (((requested + nativeRotation) % 360 + 360) % 360) {
    case 0: return "portrait";
    case 90: return "landscape-right";
    case 180: return "pud";
    case 270: return "landscape-left";
  }
  return NULL;
}

static BOOL sendControl(void *data) { return data && simcap_uhid_control(gVendor, data); }

// Turns the device. Through Device Hub's orientation control when CoreDevice
// carries it, which needs nothing on the Mac; else as Simulator.app's Rotate
// does, a GraphicsServices orientation event on the device's
// PurpleWorkspacePort, which exists only while Simulator.app runs.
// orientation is UIDeviceOrientation (1 portrait, 2 upside down, 3 landscape
// left, 4 landscape right); 0 on success.
int simcap_rotate(int orientation) {
  if (gVendor) {
    int native = gNativeRotations[@(atomic_load(&gActiveScreen))].intValue;
    const char *value = physicalOrientation(orientation, native);
    if (value && sendControl(SSCoreDeviceOrientationData(value))) return 0;
  }
  if (!gDevice) return -1;
  NSError *error = nil;
  mach_port_t port = ((mach_port_t (*)(id, SEL, NSString *, NSError **))objc_msgSend)(
      gDevice, NSSelectorFromString(@"lookup:error:"), @"PurpleWorkspacePort", &error);
  if (port == MACH_PORT_NULL) return -2;
  uint8_t buffer[112] = {0};
  mach_msg_header_t *header = (mach_msg_header_t *)buffer;
  header->msgh_bits = MACH_MSGH_BITS(MACH_MSG_TYPE_COPY_SEND, 0);
  header->msgh_size = 108;
  header->msgh_remote_port = port;
  header->msgh_local_port = MACH_PORT_NULL;
  header->msgh_id = 0x7B;
  uint32_t type = 50 | 0x20000;  // device orientation changed, from the host
  uint32_t size = 4, value = (uint32_t)orientation;
  memcpy(buffer + 0x18, &type, 4);
  memcpy(buffer + 0x48, &size, 4);
  memcpy(buffer + 0x4C, &value, 4);
  return mach_msg_send(header) == KERN_SUCCESS ? 0 : -3;
}

// Shows or hides the on-screen keyboard by disconnecting or connecting the
// device's hardware keyboard (Simulator's ⌘⇧K): iOS shows its own keyboard
// for a focused field only while none is connected. 0 on success.
int simcap_onscreen_keyboard(int on) {
  SEL sel = NSSelectorFromString(@"setHardwareKeyboardEnabled:keyboardType:error:");
  if (![gDevice respondsToSelector:sel]) return -1;
  NSError *error = nil;
  // A reconnected keyboard takes the Mac's own type; type 0 left an iOS 18
  // simulator ignoring Indigo key presses.
  BOOL ok = ((BOOL (*)(id, SEL, BOOL, NSInteger, NSError **))objc_msgSend)(gDevice, sel, on == 0, LMGetKbdType(), &error);
  return ok && !error ? 0 : -2;
}

void simcap_memory_warning(void) {
  SEL sel = NSSelectorFromString(@"simulateMemoryWarning");
  if ([gDevice respondsToSelector:sel]) ((void (*)(id, SEL))objc_msgSend)(gDevice, sel);
}

// A Core Animation debug option, as Simulator.app's Debug menu sets it
// (debug_slow_animations, debug_color_blended).
void simcap_ca_debug(const char *name, int enabled) {
  SEL sel = NSSelectorFromString(@"setCADebugOption:enabled:");
  if (![gDevice respondsToSelector:sel]) return;
  ((BOOL (*)(id, SEL, NSString *, BOOL))objc_msgSend)(gDevice, sel, @(name), enabled != 0);
}

// A foldable's pose: its hinge angle, then how it is held, as Device Hub sets
// them. Closing or opening it leaves it held as it was. Tent needs the table
// sensor and isn't offered. 0 on success.
int simcap_fold(const char *pose) {
  if (!gVendor || gIntegratedPanels != 2) return -1;
  double angle;
  const char *held = NULL;
  if (strcmp(pose, "closed") == 0) angle = 0;
  else if (strcmp(pose, "open") == 0) angle = 180;
  else if (strcmp(pose, "open_upright") == 0) angle = 180, held = "portrait";
  else if (strcmp(pose, "half") == 0) angle = 90;
  else if (strcmp(pose, "book") == 0) angle = 90, held = "portrait";
  else if (strcmp(pose, "laptop") == 0) angle = 90, held = "landscape-left";
  else return -2;
  if (!sendControl(SSCoreDeviceHingeData(angle))) return -3;
  return !held || sendControl(SSCoreDeviceOrientationData(held)) ? 0 : -4;
}

void simcap_tell(const char *json, int len) {
  NSMutableData *out = [NSMutableData data];
  uint32_t length = CFSwapInt32HostToBig((uint32_t)len | 0x80000000u);
  [out appendBytes:&length length:4];
  [out appendBytes:json length:(NSUInteger)len];
  writeAll(out);
}

// MARK: - Displays

// Reads the panels' mounting rotations from the device type's displays.
// Each integrated panel's size in points, upright, by screen ID.
static NSDictionary<NSNumber *, NSValue *> *gPanelSizes;

static void readPanels(NSObject *device) {
  NSMutableDictionary *rotations = [NSMutableDictionary dictionary];
  NSMutableDictionary *sizes = [NSMutableDictionary dictionary];
  NSUInteger integrated = 0;
  SEL typeSel = NSSelectorFromString(@"deviceType"), capsSel = NSSelectorFromString(@"capabilities");
  if ([device respondsToSelector:typeSel]) {
    NSObject *type = ((id (*)(id, SEL))objc_msgSend)(device, typeSel);
    NSDictionary *profile = [type respondsToSelector:capsSel] ? ((id (*)(id, SEL))objc_msgSend)(type, capsSel) : nil;
    NSArray *displays = [profile isKindOfClass:NSDictionary.class] ? profile[@"capabilities"][@"displays"] : nil;
    for (NSDictionary *display in [displays isKindOfClass:NSArray.class] ? displays : @[]) {
      if (![display isKindOfClass:NSDictionary.class] || ![display[@"displayType"] isEqual:@"integrated"]) continue;
      NSNumber *screen = display[@"screenID"], *rotation = display[@"nativeRotation"];
      if (![screen isKindOfClass:NSNumber.class]) continue;
      integrated++;
      rotations[screen] = [rotation isKindOfClass:NSNumber.class] ? rotation : @0;
      NSNumber *width = display[@"width"], *height = display[@"height"], *scale = display[@"scale"];
      if ([width isKindOfClass:NSNumber.class] && [height isKindOfClass:NSNumber.class] && scale.doubleValue > 0) {
        sizes[screen] = [NSValue valueWithSize:NSMakeSize(width.doubleValue / scale.doubleValue,
                                                          height.doubleValue / scale.doubleValue)];
      }
    }
  }
  gPanelSizes = sizes;
  gNativeRotations = rotations;
  gIntegratedPanels = integrated;
}

// A foldable's cover is the smaller of its two panels.
static BOOL isCover(uint32_t screen) {
  if (gIntegratedPanels != 2) return NO;
  NSSize size = gPanelSizes[@(screen)].sizeValue;
  for (NSNumber *other in gPanelSizes) {
    NSSize theirs = gPanelSizes[other].sizeValue;
    if (other.unsignedIntValue != screen && size.width * size.height < theirs.width * theirs.height) return YES;
  }
  return NO;
}

static void tellDisplay(uint32_t screen, int32_t rotation) {
  // A comparison alone is an int, which JSON says as 1: the host reads a bool.
  BOOL foldable = gIntegratedPanels == 2;
  tellHost(@{@"display": @{@"screen": @(screen), @"rotation": @(rotation), @"native": gNativeRotations[@(screen)] ?: @0,
                           @"foldable": @(foldable), @"cover": @(isCover(screen))}});
}

// Follows the active panel and its turn, telling the host when either changes.
static void watchDisplays(NSString *udid) {
  dispatch_queue_t poll = dispatch_queue_create("app.repogo.simcap.displays", DISPATCH_QUEUE_SERIAL);
  dispatch_source_t timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, poll);
  dispatch_source_set_timer(timer, DISPATCH_TIME_NOW, 300 * NSEC_PER_MSEC, 50 * NSEC_PER_MSEC);
  __block int64_t lastScreen = -1, lastRotation = -1;
  dispatch_source_set_event_handler(timer, ^{
    uint32_t screen = 0;
    int32_t rotation = 0;
    if (!simcap_uhid_display(udid.UTF8String, &screen, &rotation)) return;
    if (screen == lastScreen && rotation == lastRotation) return;
    lastScreen = screen;
    lastRotation = rotation;
    // A poll for the previous simulator can return after the source changed.
    dispatch_async(gQueue, ^{
      if (gDisplayTimer != timer) return;
      atomic_store(&gActiveScreen, screen);
      gHaveSeed = NO;
      capture();
      tellDisplay(screen, rotation);
    });
  });
  gDisplayTimer = timer;
  dispatch_resume(timer);
}

// MARK: - Lifecycle

// Finds the device's Universal HID digitizer and keyboard, saying on stderr
// when this build or this Xcode can't. False when the simulator never
// answered: the rest would wait as long for nothing.
static BOOL setUpUniversalHID(const char *udid) {
  bool timedOut = false;
  if (SSCoreDeviceDigitizerAvailable()) {
    gDigitizer = simcap_uhid_capability(udid, "$s10CoreDevice29UniversalHIDServiceCapabilityVN",
                                        "$s10CoreDevice29UniversalHIDServiceCapabilityVAA0bE0AAWP", &timedOut);
  }
  if (!timedOut && SSCoreDeviceKeyboardAvailable()) {
    gKeyboard = simcap_uhid_capability(udid, "$s10CoreDevice21KeyboardHIDCapabilityVN",
                                       "$s10CoreDevice21KeyboardHIDCapabilityVAA0B10CapabilityAAWP", &timedOut);
  }
  if (timedOut) return NO;
  if (!gDigitizer) fprintf(stderr, "simcap: no touch input: Universal HID has no digitizer for this device\n");
  gVendor = simcap_uhid_capability(udid, "$s10CoreDevice26VendorDefinedHIDCapabilityVN",
                                   "$s10CoreDevice26VendorDefinedHIDCapabilityVAA0B10CapabilityAAWP", &timedOut);
  return YES;
}

// Ends the process with its simulator: a capture would hold its last picture,
// and input play into nothing even once the simulator is up again.
static void followState(NSObject *device) {
  dispatch_source_t timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, gQueue);
  gStateTimer = timer;
  dispatch_source_set_timer(timer, dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC), NSEC_PER_SEC, NSEC_PER_SEC / 4);
  dispatch_source_set_event_handler(timer, ^{
    if (device != gDevice || [[device valueForKey:@"stateString"] isEqual:@"Booted"]) return;
    fprintf(stderr, "the simulator shut down\n");
    _exit(1);
  });
  dispatch_resume(timer);
}

// What a capture and an input process both start from: the booted device, its
// panels, and which one is lit, told to the host.
static int openDevice(const char *developer_dir, const char *udid, int universal, int out, char *err, int err_len) {
  @autoreleasepool {
    // CoreDevice takes over 100 ms to say which panel is lit: asked while the
    // simulator is found.
    __block uint32_t screen = 0;
    __block int32_t rotation = 0;
    NSString *target = @(udid);
    __block BOOL lit = NO;
    dispatch_group_t asked = dispatch_group_create();
    dispatch_group_async(asked, dispatch_get_global_queue(QOS_CLASS_USER_INTERACTIVE, 0), ^{
      lit = universal && SSCoreDeviceDisplayAvailable() && simcap_uhid_display(target.UTF8String, &screen, &rotation);
    });
    NSString *developerDir = @(developer_dir);
    if (!dlopen("/Library/Developer/PrivateFrameworks/CoreSimulator.framework/CoreSimulator", RTLD_NOW))
      return fail(err, err_len, -1, @"CoreSimulator isn't installed");
    // Older Xcodes keep SimulatorKit beside the developer tools, newer ones in SharedFrameworks.
    BOOL loaded = NO;
    for (NSString *path in @[@"Library/PrivateFrameworks/SimulatorKit.framework/SimulatorKit",
                             @"../SharedFrameworks/SimulatorKit.framework/SimulatorKit"]) {
      NSString *kit = [[developerDir stringByAppendingPathComponent:path] stringByStandardizingPath];
      if (dlopen(kit.fileSystemRepresentation, RTLD_NOW)) {
        loaded = YES;
        break;
      }
    }
    if (!loaded) return fail(err, err_len, -1, [NSString stringWithFormat:@"can't load SimulatorKit: %s", dlerror()]);
    NSObject *device = findDevice(developerDir, @(udid));
    if (!device) return fail(err, err_len, -2, @"no simulator with that id");
    if (![[device valueForKey:@"stateString"] isEqual:@"Booted"]) return fail(err, err_len, -3, @"the simulator isn't running");
    gIO = ((id (*)(id, SEL))objc_msgSend)(device, NSSelectorFromString(@"io"));
    if (!gIO) return fail(err, err_len, -4, @"no IO client for the simulator");
    gOut = out;
    gQueue = dispatch_queue_create("app.repogo.simcap", dispatch_queue_attr_make_with_qos_class(
                                                           DISPATCH_QUEUE_SERIAL, QOS_CLASS_USER_INTERACTIVE, 0));
    gDevice = device;
    followState(device);
    readPanels(device);
    // The active panel and its turn before the first frame: sent after it, the
    // phone painted the frame unturned (or the other panel's) and then flipped.
    dispatch_group_wait(asked, DISPATCH_TIME_FOREVER);
    if (lit) {
      atomic_store(&gActiveScreen, screen);
      // Turned from the first frame: the host's own turn comes after it, and
      // a still screen sends no frame of its own until something moves.
      gTurn = (((int)rotation % 360 + 360) % 360) / 90;
      tellDisplay(screen, rotation);
    }
    return 0;
  }
}

// On gQueue. Drain the encoder before a new source's boundary so no
// late reference frame can be mistaken for the new simulator.
static void detachFramebuffer(void) {
  if (gDisplayTimer) dispatch_source_cancel(gDisplayTimer);
  if (gStateTimer) dispatch_source_cancel(gStateTimer);
  gDisplayTimer = gStateTimer = nil;
  gChange++;
  if (gHeld) { CVPixelBufferRelease(gHeld); gHeld = NULL; }
  SEL unreg = NSSelectorFromString(@"unregisterScreenCallbacksWithUUID:");
  for (NSObject *desc in gDescriptors) {
    NSUUID *uuid = gCallbacks[[NSValue valueWithNonretainedObject:desc]];
    if (uuid && [desc respondsToSelector:unreg]) ((void (*)(id, SEL, id))objc_msgSend)(desc, unreg, uuid);
  }
  gDescriptors = nil;
  if (gSession) VTCompressionSessionCompleteFrames(gSession, kCMTimeInvalid);
  gCallbacks = nil;
  gScreenIDs = nil;
}

int simcap_select(const char *developer_dir, const char *udid, int selection, int universal, char *err, int err_len) {
  @autoreleasepool {
    NSObject *device = findDevice(@(developer_dir), @(udid));
    if (!device || ![[device valueForKey:@"stateString"] isEqual:@"Booted"])
      return fail(err, err_len, -3, @"the simulator isn't running");
    NSObject *io = ((id (*)(id, SEL))objc_msgSend)(device, NSSelectorFromString(@"io"));
    if (!io) return fail(err, err_len, -4, @"no IO client for the simulator");
    uint32_t screen = 0;
    int32_t rotation = 0;
    BOOL watch = universal && SSCoreDeviceDisplayAvailable();
    BOOL lit = watch && simcap_uhid_display(udid, &screen, &rotation);
    __block int code;
    dispatch_sync(gQueue, ^{
      detachFramebuffer();
      gDevice = device;
      gIO = io;
      readPanels(device);
      atomic_store(&gActiveScreen, lit ? screen : 0);
      gTurn = lit ? (((int)rotation % 360 + 360) % 360) / 90 : 0;
      gHaveSeed = NO;
      gNextFrameNs = 0;
      gForceKeyframe = YES;
      code = wireFramebuffer(err, err_len);
      if (code != 0) return;
      tellHost(@{@"selected": @(selection)});
      if (lit) tellDisplay(screen, rotation);
      followState(device);
      if (watch) watchDisplays(@(udid));
      capture();
    });
    return code;
  }
}

int simcap_start(const char *developer_dir, const char *udid, int universal, int out, char *err, int err_len) {
  simcap_warm();
  __block int code = openDevice(developer_dir, udid, universal, out, err, err_len);
  if (code != 0) return code;
  dispatch_sync(gQueue, ^{
    code = wireFramebuffer(err, err_len);
    if (code == 0) capture();  // the first frame, before anything changes
  });
  if (code == 0 && universal && SSCoreDeviceDisplayAvailable()) watchDisplays(@(udid));
  return code;
}

int simcap_input_start(const char *developer_dir, const char *udid, int universal, int out, char *err, int err_len) {
  int code = openDevice(developer_dir, udid, universal, out, err, err_len);
  if (code != 0) return code;
  // Reading the screen is best-effort: input plays without it.
  if (simax_start((__bridge void *)gDevice, developer_dir) != 0)
    fprintf(stderr, "simcap: can't read this simulator's screen by label\n");
  setUpHID(gDevice);
  BOOL answered = !universal || setUpUniversalHID(udid);
  if (universal && SSCoreDeviceDisplayAvailable()) watchDisplays(@(udid));
  if (gIntegratedPanels == 2) simcap_follow_hinge(gDevice, udid, ^(double angle) { tellHost(@{@"hinge": @(angle)}); });
  openButtonLink();
  if (answered) return 0;
  return fail(err, err_len, SIMCAP_INPUT_STUCK, @"the simulator stopped taking touches and keys: restart it");
}

uint32_t simcap_active_screen(void) { return atomic_load(&gActiveScreen); }

int simcap_panel_size(uint32_t screen, double *width, double *height) {
  NSValue *size = gPanelSizes[@(screen)];
  // Before CoreDevice says which panel shows: the largest, the main screen.
  if (!size && screen == 0) {
    for (NSValue *v in gPanelSizes.allValues) {
      if (!size || v.sizeValue.width * v.sizeValue.height > size.sizeValue.width * size.sizeValue.height) size = v;
    }
  }
  if (!size) return -1;
  *width = size.sizeValue.width;
  *height = size.sizeValue.height;
  return 0;
}

void simcap_stop(void) {
  if (!gQueue) return;
  dispatch_sync(gQueue, ^{
    detachFramebuffer();
    endSession();
  });
}
