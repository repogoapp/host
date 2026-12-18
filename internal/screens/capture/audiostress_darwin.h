#ifndef AUDIOSTRESS_DARWIN_H
#define AUDIOSTRESS_DARWIN_H

#include <math.h>

// The standalone test executable has no app bundle to carry its usage string.
__attribute__((used, section("__TEXT,__info_plist")))
static const char stressInfo[] =
    "<?xml version=\"1.0\" encoding=\"UTF-8\"?>"
    "<plist version=\"1.0\"><dict>"
    "<key>CFBundleIdentifier</key><string>app.repogo.audiostress</string>"
    "<key>CFBundleName</key><string>RepoGo Audio Stress</string>"
    "<key>NSAudioCaptureUsageDescription</key>"
    "<string>Check that Remote Desktop can capture Mac audio while microphones reconnect.</string>"
    "</dict></plist>";

int audiocap_wait_for_signal;

static BOOL hasSignal(NSData *pcm, AudioStreamBasicDescription format) {
  if (!(format.mFormatFlags & kAudioFormatFlagIsFloat) || format.mBitsPerChannel != 32) return NO;
  const float *samples = pcm.bytes;
  for (NSUInteger i = 0; i < pcm.length / sizeof(float); i++) {
    if (fabsf(samples[i]) > 0.0001f) return YES;
  }
  return NO;
}

#endif
