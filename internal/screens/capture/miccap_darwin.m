#import <AudioToolbox/AudioToolbox.h>
#import <CoreAudio/AudioHardwareTapping.h>
#import <CoreAudio/CATapDescription.h>
#import <CoreAudio/CoreAudio.h>
#import <Foundation/Foundation.h>
#import <errno.h>
#import <fcntl.h>
#import <os/lock.h>
#import <unistd.h>

#include "audiodev_darwin.h"
#include "miccap_darwin.h"
#include "audiolock_darwin.h"

// A phone's microphone as a Mac input: played into RepoGo Mic's hidden feed
// when its driver is installed (an input that can be the Mac's default),
// else played muted and tapped into a public aggregate device named after
// the phone, which apps pick by name: macOS won't make a tap the default.
// A tap device a kill -9 leaves is removed by the next run or the host.
enum {
  // The phone sends 16-bit mono at 24 kHz.
  kRate = 24000,
  kBytesPerSecond = kRate * 2,
  // Played once this much has arrived after running dry, and cut back to
  // it when more than kMost waits: the phone's packets come unevenly.
  kStartAt = kBytesPerSecond * 60 / 1000,
  kMost = kBytesPerSecond * 200 / 1000,
  // RepoGo Mic's own format, which the feed is played in: 32-bit float
  // mono at twice the phone's rate.
  kFeedRate = 48000,
  // The most phone samples one render takes, so they fit on its stack.
  kMostSamples = 4096,
};

static os_unfair_lock gLock = OS_UNFAIR_LOCK_INIT;
static NSMutableData *gPending;
static BOOL gPlaying;
// The feed's interpolation: the last sample played, the one being reached,
// and whether the next frame plays that sample (else the halfway point).
static float gLast, gNext;
static BOOL gOnSample;

static void fail(char *why, int whyLength, NSString *message) {
  snprintf(why, (size_t)whyLength, "%s", message.UTF8String);
}

static AudioObjectPropertyAddress global(AudioObjectPropertySelector selector) {
  return (AudioObjectPropertyAddress){selector, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain};
}

// take moves up to want bytes of what the phone sent into out, once enough
// has arrived, and zeroes the rest: silence when it runs dry.
static void take(uint8_t *out, UInt32 want) {
  UInt32 took = 0;
  os_unfair_lock_lock(&gLock);
  if (!gPlaying && gPending.length >= kStartAt) gPlaying = YES;
  if (gPlaying) {
    took = (UInt32)MIN((NSUInteger)want, gPending.length);
    memcpy(out, gPending.bytes, took);
    [gPending replaceBytesInRange:NSMakeRange(0, took) withBytes:NULL length:0];
    if (took < want) gPlaying = NO;
  }
  os_unfair_lock_unlock(&gLock);
  memset(out + took, 0, want - took);
}

// render plays the phone's 16-bit samples as they came, for the tap.
static OSStatus render(void *ref, AudioUnitRenderActionFlags *flags, const AudioTimeStamp *time, UInt32 bus,
                       UInt32 frames, AudioBufferList *io) {
  take(io->mBuffers[0].mData, frames * 2);
  return noErr;
}

// renderFeed plays them in RepoGo Mic's own format, so nothing between
// converts: each phone sample becomes two frames, the halfway point from the
// last sample and then the sample.
static OSStatus renderFeed(void *ref, AudioUnitRenderActionFlags *flags, const AudioTimeStamp *time, UInt32 bus,
                           UInt32 frames, AudioBufferList *io) {
  float *out = io->mBuffers[0].mData;
  int16_t samples[kMostSamples];
  // A new sample starts every halfway frame.
  UInt32 count = MIN((frames + (gOnSample ? 0 : 1)) / 2, (UInt32)kMostSamples);
  take((uint8_t *)samples, count * 2);
  UInt32 next = 0;
  for (UInt32 f = 0; f < frames; f++) {
    if (gOnSample) {
      out[f] = gNext;
      gLast = gNext;
    } else {
      gNext = next < count ? samples[next++] / 32768.0f : 0;
      out[f] = (gLast + gNext) / 2;
    }
    gOnSample = !gOnSample;
  }
  return noErr;
}

// The transition lock is released during streaming. Keep a separate
// claim on this public UID so another host's cleanup skips live mics.
static int claimMic(NSString *uid) {
  NSString *cache = NSSearchPathForDirectoriesInDomains(NSCachesDirectory, NSUserDomainMask, YES).firstObject;
  NSString *file = [NSString stringWithFormat:@"app.repogo.audio.%@.lock", uid.lastPathComponent];
  return open([cache stringByAppendingPathComponent:file].fileSystemRepresentation,
              O_CREAT | O_RDWR | O_EXLOCK | O_NONBLOCK | O_NOFOLLOW | O_CLOEXEC, 0600);
}

// Removes every device whose ID starts with prefix: what killed runs left.
void miccap_remove(const char *prefix) {
  @autoreleasepool {
    NSString *want = @(prefix);
    UInt32 size = 0;
    AudioObjectPropertyAddress address = global(kAudioHardwarePropertyDevices);
    if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &address, 0, NULL, &size) != noErr) return;
    NSMutableData *ids = [NSMutableData dataWithLength:size];
    if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &address, 0, NULL, &size, ids.mutableBytes) != noErr) return;
    const AudioObjectID *devices = ids.bytes;
    for (UInt32 i = 0; i < size / sizeof(AudioObjectID); i++) {
      CFStringRef uid = NULL;
      UInt32 uidSize = sizeof(uid);
      AudioObjectPropertyAddress uidAddress = global(kAudioDevicePropertyDeviceUID);
      if (AudioObjectGetPropertyData(devices[i], &uidAddress, 0, NULL, &uidSize, &uid) != noErr || !uid) continue;
      NSString *found = CFBridgingRelease(uid);
      if (![found hasPrefix:want]) continue;
      int claim = claimMic(found);
      if (claim < 0) continue;
      AudioHardwareDestroyAggregateDevice(devices[i]);
      close(claim);
    }
  }
}

// This process's audio object, which exists once it plays.
static AudioObjectID ownProcess(void) {
  pid_t pid = getpid();
  AudioObjectPropertyAddress address = global(kAudioHardwarePropertyTranslatePIDToProcessObject);
  for (int i = 0; i < 100; i++) {
    AudioObjectID process = kAudioObjectUnknown;
    UInt32 size = sizeof(process);
    if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &address, sizeof(pid), &pid, &size, &process) == noErr &&
        process != kAudioObjectUnknown) {
      return process;
    }
    usleep(20000);
  }
  return kAudioObjectUnknown;
}

static BOOL readAll(int fd, void *into, size_t length) {
  uint8_t *bytes = into;
  while (length > 0) {
    ssize_t n = read(fd, bytes, length);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) return NO;
    bytes += n;
    length -= (size_t)n;
  }
  return YES;
}

// The ready message carries this process's ID, for the sound's
// tap to leave out, and whether it plays into RepoGo Mic: a host message,
// its length's top bit set.
static void ready(int out, BOOL feed) {
  NSData *message = [[NSString stringWithFormat:@"{\"mic\":{\"pid\":%d,\"feed\":%s}}", getpid(),
                                              feed ? "true" : "false"] dataUsingEncoding:NSUTF8StringEncoding];
  uint32_t length = CFSwapInt32HostToBig((uint32_t)message.length | 0x80000000u);
  write(out, &length, 4);
  write(out, message.bytes, message.length);
}

static void relay(int in) {
  // PCM from the host, each behind its 4-byte length, until it closes.
  NSMutableData *chunk = [NSMutableData data];
  for (;;) {
    uint32_t size = 0;
    if (!readAll(in, &size, 4)) break;
    size = CFSwapInt32BigToHost(size);
    if (size == 0 || size > 1 << 20) break;
    [chunk setLength:size];
    if (!readAll(in, chunk.mutableBytes, size)) break;
    os_unfair_lock_lock(&gLock);
    [gPending appendData:chunk];
    if (gPending.length > kMost) {
      NSUInteger cut = (gPending.length - kStartAt) & ~(NSUInteger)1;
      [gPending replaceBytesInRange:NSMakeRange(0, cut) withBytes:NULL length:0];
    }
    os_unfair_lock_unlock(&gLock);
  }
}

// play starts an output unit on device (the default output for
// kAudioObjectUnknown), pulling format from callback.
static OSStatus play(AudioObjectID device, AudioStreamBasicDescription format, AURenderCallback callback,
                     AudioUnit *unit) {
  AudioComponentDescription description = {
    kAudioUnitType_Output, device ? kAudioUnitSubType_HALOutput : kAudioUnitSubType_DefaultOutput,
    kAudioUnitManufacturer_Apple};
  AudioComponent component = AudioComponentFindNext(NULL, &description);
  if (!component) return kAudioUnitErr_InvalidElement;
  OSStatus status = AudioComponentInstanceNew(component, unit);
  if (status == noErr && device) {
    status = AudioUnitSetProperty(*unit, kAudioOutputUnitProperty_CurrentDevice, kAudioUnitScope_Global, 0, &device,
                                  sizeof(device));
  }
  if (status == noErr) {
    status = AudioUnitSetProperty(*unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Input, 0, &format,
                                  sizeof(format));
  }
  AURenderCallbackStruct render = {callback, NULL};
  if (status == noErr) {
    status = AudioUnitSetProperty(*unit, kAudioUnitProperty_SetRenderCallback, kAudioUnitScope_Input, 0, &render,
                                  sizeof(render));
  }
  if (status == noErr) status = AudioUnitInitialize(*unit);
  if (status == noErr) status = AudioOutputUnitStart(*unit);
  return status;
}

// runFeed plays the phone into RepoGo Mic until the host closes in.
static int runFeed(int lock, int in, int out, AudioObjectID feed, char *why, int whyLength) {
  AudioStreamBasicDescription format = {
    .mSampleRate = kFeedRate, .mFormatID = kAudioFormatLinearPCM,
    .mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagsNativeEndian | kAudioFormatFlagIsPacked,
    .mBytesPerPacket = 4, .mFramesPerPacket = 1, .mBytesPerFrame = 4, .mChannelsPerFrame = 1, .mBitsPerChannel = 32,
  };
  AudioUnit unit = NULL;
  OSStatus status = play(feed, format, renderFeed, &unit);
  if (status != noErr) {
    fail(why, whyLength, [NSString stringWithFormat:@"Couldn't play the phone's mic into RepoGo Mic (%d).", (int)status]);
    return 1;
  }
  if (@available(macOS 14.2, *)) {
    if (ownProcess() == kAudioObjectUnknown) {
      AudioOutputUnitStop(unit);
      fail(why, whyLength, @"Couldn't find the phone's mic's sound.");
      return 1;
    }
  }
  ready(out, YES);
  if (audio_unlock(lock) != 0) {
    fail(why, whyLength, @"Couldn't release the audio lock.");
    return 1;
  }
  relay(in);
  AudioOutputUnitStop(unit);
  return 0;
}

// runTap makes the phone's mic a device apps pick by name, uid named name,
// until the host closes in.
static int runTap(int lock, int in, int out, const char *uid, const char *name, char *why, int whyLength)
    API_AVAILABLE(macos(14.2)) {
  AudioStreamBasicDescription format = {
    .mSampleRate = kRate, .mFormatID = kAudioFormatLinearPCM,
    .mFormatFlags = kAudioFormatFlagIsSignedInteger | kAudioFormatFlagIsPacked,
    .mBytesPerPacket = 2, .mFramesPerPacket = 1, .mBytesPerFrame = 2, .mChannelsPerFrame = 1, .mBitsPerChannel = 16,
  };
  AudioUnit unit = NULL;
  if (play(kAudioObjectUnknown, format, render, &unit) != noErr) {
    fail(why, whyLength, @"Couldn't play the phone's mic on this Mac's sound output.");
    return 1;
  }

  // A public tap of just this process, always muted: muted only while
  // tapped, it would play aloud whenever no app is recording.
  AudioObjectID process = ownProcess();
  if (process == kAudioObjectUnknown) {
    fail(why, whyLength, @"Couldn't find the phone's mic's sound.");
    return 1;
  }
  CATapDescription *tap = [[CATapDescription alloc] initMonoMixdownOfProcesses:@[@(process)]];
  tap.UUID = [NSUUID UUID];
  tap.name = @(name);
  tap.privateTap = NO;
  tap.muteBehavior = CATapMuted;
  AudioObjectID tapID = kAudioObjectUnknown;
  OSStatus status = AudioHardwareCreateProcessTap(tap, &tapID);
  if (status != noErr) {
    fail(why, whyLength, [NSString stringWithFormat:@"Couldn't make the phone's mic (%d).", (int)status]);
    return 1;
  }

  // The device other apps pick: the tap alone, no sub-device, so its input
  // is just the mic.
  NSDictionary *aggregate = @{
    @kAudioAggregateDeviceNameKey: @(name),
    @kAudioAggregateDeviceUIDKey: @(uid),
    @kAudioAggregateDeviceIsPrivateKey: @NO,
    @kAudioAggregateDeviceIsStackedKey: @NO,
    @kAudioAggregateDeviceTapAutoStartKey: @YES,
    @kAudioAggregateDeviceSubDeviceListKey: @[],
    @kAudioAggregateDeviceTapListKey: @[@{
      @kAudioSubTapDriftCompensationKey: @YES,
      @kAudioSubTapUIDKey: tap.UUID.UUIDString,
    }],
  };
  AudioObjectID device = kAudioObjectUnknown;
  status = AudioHardwareCreateAggregateDevice((__bridge CFDictionaryRef)aggregate, &device);
  if (status != noErr) {
    AudioHardwareDestroyProcessTap(tapID);
    fail(why, whyLength, [NSString stringWithFormat:@"Couldn't add the phone's mic to this Mac (%d).", (int)status]);
    return 1;
  }

  ready(out, NO);
  BOOL unlocked = audio_unlock(lock) == 0;
  if (unlocked) relay(in);
  BOOL locked = audio_lock(lock) == 0;
  // Stop playback before releasing the mute on queued phone audio.
  AudioOutputUnitStop(unit);
  AudioHardwareDestroyAggregateDevice(device);
  AudioHardwareDestroyProcessTap(tapID);
  if (!unlocked) fail(why, whyLength, @"Couldn't release the audio lock.");
  if (!locked) fail(why, whyLength, @"Couldn't lock audio for mic teardown.");
  return unlocked && locked ? 0 : 1;
}

int miccap_run(int lock, int in, int out, const char *uid, const char *name, const char *feedUID, char *why, int whyLength) {
  fcntl(out, F_SETNOSIGPIPE, 1);
  gPending = [NSMutableData data];
  miccap_remove(uid);
  AudioObjectID feed = *feedUID ? audiodev_find(feedUID) : kAudioObjectUnknown;
  if (feed != kAudioObjectUnknown) return runFeed(lock, in, out, feed, why, whyLength);
  if (@available(macOS 14.2, *)) {
    int claim = claimMic(@(uid));
    if (claim < 0) {
      fail(why, whyLength, @"Couldn't claim this phone's microphone on the Mac.");
      return 1;
    }
    int result = runTap(lock, in, out, uid, name, why, whyLength);
    close(claim);
    return result;
  }
  fail(why, whyLength, @"The phone's mic needs macOS 14.2 or later on this Mac, or RepoGo Mic (repogo voice on).");
  return 1;
}
