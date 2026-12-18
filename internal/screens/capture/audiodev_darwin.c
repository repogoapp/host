#include "audiodev_darwin.h"

#include <CoreAudio/CoreAudio.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static AudioObjectPropertyAddress address(AudioObjectPropertySelector selector, AudioObjectPropertyScope scope) {
  return (AudioObjectPropertyAddress){selector, scope, kAudioObjectPropertyElementMain};
}

static int copyUID(AudioObjectID device, char *out, int outLength) {
  CFStringRef uid = NULL;
  UInt32 size = sizeof(uid);
  AudioObjectPropertyAddress a = address(kAudioDevicePropertyDeviceUID, kAudioObjectPropertyScopeGlobal);
  if (AudioObjectGetPropertyData(device, &a, 0, NULL, &size, &uid) != noErr || !uid) return 0;
  Boolean ok = CFStringGetCString(uid, out, outLength, kCFStringEncodingUTF8);
  CFRelease(uid);
  return ok ? 1 : 0;
}

AudioObjectID audiodev_find(const char *uid) {
  CFStringRef want = CFStringCreateWithCString(NULL, uid, kCFStringEncodingUTF8);
  if (!want) return kAudioObjectUnknown;
  AudioObjectID device = kAudioObjectUnknown;
  UInt32 size = sizeof(device);
  AudioObjectPropertyAddress a = address(kAudioHardwarePropertyTranslateUIDToDevice, kAudioObjectPropertyScopeGlobal);
  OSStatus status = AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, sizeof(want), &want, &size, &device);
  CFRelease(want);
  return status == noErr ? device : kAudioObjectUnknown;
}

int audiodev_default_input(char *out, int outLength) {
  AudioObjectID device = kAudioObjectUnknown;
  UInt32 size = sizeof(device);
  AudioObjectPropertyAddress a = address(kAudioHardwarePropertyDefaultInputDevice, kAudioObjectPropertyScopeGlobal);
  if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, &device) != noErr ||
      device == kAudioObjectUnknown) {
    return 0;
  }
  return copyUID(device, out, outLength);
}

int audiodev_set_default_input(const char *uid) {
  AudioObjectID device = audiodev_find(uid);
  if (device == kAudioObjectUnknown) return (int)kAudioHardwareBadDeviceError;
  AudioObjectPropertyAddress a = address(kAudioHardwarePropertyDefaultInputDevice, kAudioObjectPropertyScopeGlobal);
  return (int)AudioObjectSetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, sizeof(device), &device);
}

// A device can be the default input when it has input streams and says so.
static int canBeDefaultInput(AudioObjectID device) {
  UInt32 size = 0;
  AudioObjectPropertyAddress streams = address(kAudioDevicePropertyStreams, kAudioObjectPropertyScopeInput);
  if (AudioObjectGetPropertyDataSize(device, &streams, 0, NULL, &size) != noErr || size == 0) return 0;
  UInt32 can = 0;
  size = sizeof(can);
  AudioObjectPropertyAddress a = address(kAudioDevicePropertyDeviceCanBeDefaultDevice, kAudioObjectPropertyScopeInput);
  return AudioObjectGetPropertyData(device, &a, 0, NULL, &size, &can) == noErr && can;
}

// Whether a device has no hardware behind it: a virtual driver or an
// aggregate.
static int isVirtual(AudioObjectID device) {
  UInt32 transport = 0, size = sizeof(transport);
  AudioObjectPropertyAddress a = address(kAudioDevicePropertyTransportType, kAudioObjectPropertyScopeGlobal);
  if (AudioObjectGetPropertyData(device, &a, 0, NULL, &size, &transport) != noErr) return 0;
  return transport == kAudioDeviceTransportTypeVirtual || transport == kAudioDeviceTransportTypeAggregate;
}

int audiodev_inputs(char *out, int outLength) {
  UInt32 size = 0;
  AudioObjectPropertyAddress a = address(kAudioHardwarePropertyDevices, kAudioObjectPropertyScopeGlobal);
  if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &a, 0, NULL, &size) != noErr) return 0;
  AudioObjectID *devices = malloc(size);
  if (!devices) return 0;
  if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, devices) != noErr) {
    free(devices);
    return 0;
  }
  int used = 0;
  out[0] = 0;
  for (UInt32 i = 0; i < size / sizeof(AudioObjectID); i++) {
    char uid[512];
    if (!canBeDefaultInput(devices[i]) || !copyUID(devices[i], uid, sizeof(uid))) continue;
    int n = snprintf(out + used, (size_t)(outLength - used), "%c%s\n", isVirtual(devices[i]) ? 'v' : 'h', uid);
    if (n < 0 || used + n >= outLength) {
      out[used] = 0;
      break;
    }
    used += n;
  }
  free(devices);
  return used;
}

// Outputs like HDMI have no volume knob. A returned error also means
// the audio server answered.
void audiodev_read_output(void) {
  AudioObjectID device = kAudioObjectUnknown;
  UInt32 size = sizeof(device);
  AudioObjectPropertyAddress a = address(kAudioHardwarePropertyDefaultOutputDevice, kAudioObjectPropertyScopeGlobal);
  if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, &device) != noErr ||
      device == kAudioObjectUnknown) return;
  a = address(kAudioDevicePropertyVolumeScalar, kAudioObjectPropertyScopeOutput);
  if (!AudioObjectHasProperty(device, &a)) a.mElement = 1;
  Float32 volume;
  size = sizeof(volume);
  AudioObjectGetPropertyData(device, &a, 0, NULL, &size, &volume);
}
