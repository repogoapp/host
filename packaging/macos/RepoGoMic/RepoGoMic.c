// RepoGo Mic: a Core Audio driver that makes a phone's mic an input macOS
// can use as its default. A hidden output, "RepoGo Mic Feed", which the host
// plays the phone into (finding it by UID, so it needs no connection of its
// own), loops into the public input "RepoGo Mic" on one clock; with nothing
// playing, the mic hears silence.

#include <CoreAudio/AudioServerPlugIn.h>
#include <mach/mach_time.h>
#include <os/lock.h>
#include <string.h>

enum {
  kObjectPlugIn = kAudioObjectPlugInObject,
  kObjectMic,
  kObjectMicStream,
  kObjectFeed,
  kObjectFeedStream,
};

#define kMicUID CFSTR("app.repogo.mic")
#define kFeedUID CFSTR("app.repogo.mic.feed")
#define kModelUID CFSTR("app.repogo.mic.model")
#define kManufacturer CFSTR("RepoGo")

#define kRate 48000.0
// The ring, and the clock's period, in frames: a third of a second.
#define kRingFrames 16384
// Both devices run on one clock, which their shared clock domain says.
#define kClockDomain 'RGMC'

static UInt32 gRefs = 1;

// The clock both devices share, so the feed's sample times and the mic's
// index the ring alike. It starts when the first of them starts.
static os_unfair_lock gClockLock = OS_UNFAIR_LOCK_INIT;
static UInt32 gRunning[2]; // clients running IO: mic, feed
static UInt64 gAnchor;
static UInt64 gPeriods;
static Float64 gTicksPerFrame;

static Float32 gRing[kRingFrames];

static int deviceIndex(AudioObjectID device) { return device == kObjectMic ? 0 : 1; }
static Boolean isDevice(AudioObjectID object) { return object == kObjectMic || object == kObjectFeed; }
static Boolean isStream(AudioObjectID object) { return object == kObjectMicStream || object == kObjectFeedStream; }
static AudioObjectID streamOf(AudioObjectID device) { return device == kObjectMic ? kObjectMicStream : kObjectFeedStream; }
static AudioObjectID deviceOf(AudioObjectID stream) { return stream == kObjectMicStream ? kObjectMic : kObjectFeed; }

static AudioStreamBasicDescription format(void) {
  return (AudioStreamBasicDescription){
    .mSampleRate = kRate, .mFormatID = kAudioFormatLinearPCM,
    .mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagsNativeEndian | kAudioFormatFlagIsPacked,
    .mBytesPerPacket = 4, .mFramesPerPacket = 1, .mBytesPerFrame = 4, .mChannelsPerFrame = 1, .mBitsPerChannel = 32,
  };
}

// MARK: Properties

// property answers one property of one object: its size, and its data when
// data isn't NULL. Every property call goes through it, so an object has
// a property exactly when this answers it.
static OSStatus property(AudioObjectID object, const AudioObjectPropertyAddress *address, UInt32 qualifierSize,
                         const void *qualifier, UInt32 room, UInt32 *size, void *data) {
#define ANSWER(type, value)                                                     \
  do {                                                                          \
    *size = sizeof(type);                                                       \
    if (data) {                                                                 \
      if (room < sizeof(type)) return kAudioHardwareBadPropertySizeError;       \
      *(type *)data = (value);                                                  \
    }                                                                           \
    return kAudioHardwareNoError;                                               \
  } while (0)
#define LIST(type, items, count)                                                \
  do {                                                                          \
    UInt32 n = (count);                                                         \
    if (data) {                                                                 \
      n = n < room / sizeof(type) ? n : room / (UInt32)sizeof(type);            \
      memcpy(data, (items), n * sizeof(type));                                  \
    }                                                                           \
    *size = n * sizeof(type);                                                   \
    return kAudioHardwareNoError;                                               \
  } while (0)

  AudioObjectPropertySelector selector = address->mSelector;

  if (object == kObjectPlugIn) {
    static const AudioObjectID devices[] = {kObjectMic, kObjectFeed};
    switch (selector) {
    case kAudioObjectPropertyBaseClass: ANSWER(AudioClassID, kAudioObjectClassID);
    case kAudioObjectPropertyClass: ANSWER(AudioClassID, kAudioPlugInClassID);
    case kAudioObjectPropertyOwner: ANSWER(AudioObjectID, kAudioObjectUnknown);
    case kAudioObjectPropertyManufacturer: ANSWER(CFStringRef, kManufacturer);
    case kAudioObjectPropertyOwnedObjects:
    case kAudioPlugInPropertyDeviceList: LIST(AudioObjectID, devices, 2);
    case kAudioPlugInPropertyBoxList: LIST(AudioObjectID, devices, 0);
    case kAudioPlugInPropertyResourceBundle: ANSWER(CFStringRef, CFSTR(""));
    case kAudioPlugInPropertyTranslateUIDToDevice: {
      // Its qualifier, the UID, comes only with a read of the data.
      AudioObjectID found = kAudioObjectUnknown;
      if (data) {
        if (qualifierSize != sizeof(CFStringRef) || !qualifier) return kAudioHardwareBadPropertySizeError;
        CFStringRef uid = *(const CFStringRef *)qualifier;
        if (uid && CFEqual(uid, kMicUID)) found = kObjectMic;
        if (uid && CFEqual(uid, kFeedUID)) found = kObjectFeed;
      }
      ANSWER(AudioObjectID, found);
    }
    case kAudioPlugInPropertyTranslateUIDToBox: ANSWER(AudioObjectID, kAudioObjectUnknown);
    }
    return kAudioHardwareUnknownPropertyError;
  }

  if (isDevice(object)) {
    Boolean mic = object == kObjectMic;
    AudioObjectPropertyScope scope = address->mScope;
    // The device's stream, if the scope asks for its side.
    Boolean side = scope == kAudioObjectPropertyScopeGlobal ||
                   (mic ? scope == kAudioObjectPropertyScopeInput : scope == kAudioObjectPropertyScopeOutput);
    AudioObjectID stream = streamOf(object);
    static const AudioValueRange rates[] = {{kRate, kRate}};
    UInt32 running;
    switch (selector) {
    case kAudioObjectPropertyBaseClass: ANSWER(AudioClassID, kAudioObjectClassID);
    case kAudioObjectPropertyClass: ANSWER(AudioClassID, kAudioDeviceClassID);
    case kAudioObjectPropertyOwner: ANSWER(AudioObjectID, kObjectPlugIn);
    case kAudioObjectPropertyName: ANSWER(CFStringRef, mic ? CFSTR("RepoGo Mic") : CFSTR("RepoGo Mic Feed"));
    case kAudioObjectPropertyManufacturer: ANSWER(CFStringRef, kManufacturer);
    case kAudioObjectPropertyOwnedObjects:
    case kAudioDevicePropertyStreams: LIST(AudioObjectID, &stream, side ? 1 : 0);
    case kAudioObjectPropertyControlList: LIST(AudioObjectID, &stream, 0);
    case kAudioDevicePropertyDeviceUID: ANSWER(CFStringRef, mic ? kMicUID : kFeedUID);
    case kAudioDevicePropertyModelUID: ANSWER(CFStringRef, kModelUID);
    case kAudioDevicePropertyTransportType: ANSWER(UInt32, kAudioDeviceTransportTypeVirtual);
    case kAudioDevicePropertyRelatedDevices: LIST(AudioObjectID, &object, 1);
    case kAudioDevicePropertyClockDomain: ANSWER(UInt32, kClockDomain);
    case kAudioDevicePropertyDeviceIsAlive: ANSWER(UInt32, 1);
    case kAudioDevicePropertyDeviceIsRunning:
      os_unfair_lock_lock(&gClockLock);
      running = gRunning[deviceIndex(object)] > 0;
      os_unfair_lock_unlock(&gClockLock);
      ANSWER(UInt32, running);
    case kAudioDevicePropertyDeviceCanBeDefaultDevice: ANSWER(UInt32, mic ? 1 : 0);
    case kAudioDevicePropertyDeviceCanBeDefaultSystemDevice: ANSWER(UInt32, 0);
    case kAudioDevicePropertyIsHidden: ANSWER(UInt32, mic ? 0 : 1);
    case kAudioDevicePropertyLatency: ANSWER(UInt32, 0);
    case kAudioDevicePropertySafetyOffset: ANSWER(UInt32, 0);
    case kAudioDevicePropertyNominalSampleRate: ANSWER(Float64, kRate);
    case kAudioDevicePropertyAvailableNominalSampleRates: LIST(AudioValueRange, rates, 1);
    case kAudioDevicePropertyZeroTimeStampPeriod: ANSWER(UInt32, kRingFrames);
    case kAudioDevicePropertyClockIsStable: ANSWER(UInt32, 1);
    case kAudioDevicePropertyPreferredChannelsForStereo: {
      static const UInt32 channels[] = {1, 1};
      LIST(UInt32, channels, 2);
    }
    }
    return kAudioHardwareUnknownPropertyError;
  }

  if (isStream(object)) {
    Boolean input = object == kObjectMicStream;
    AudioStreamRangedDescription ranged = {format(), {kRate, kRate}};
    switch (selector) {
    case kAudioObjectPropertyBaseClass: ANSWER(AudioClassID, kAudioObjectClassID);
    case kAudioObjectPropertyClass: ANSWER(AudioClassID, kAudioStreamClassID);
    case kAudioObjectPropertyOwner: ANSWER(AudioObjectID, deviceOf(object));
    case kAudioObjectPropertyOwnedObjects: LIST(AudioObjectID, &object, 0);
    case kAudioStreamPropertyIsActive: ANSWER(UInt32, 1);
    case kAudioStreamPropertyDirection: ANSWER(UInt32, input ? 1 : 0);
    case kAudioStreamPropertyTerminalType:
      ANSWER(UInt32, input ? kAudioStreamTerminalTypeMicrophone : kAudioStreamTerminalTypeSpeaker);
    case kAudioStreamPropertyStartingChannel: ANSWER(UInt32, 1);
    case kAudioStreamPropertyLatency: ANSWER(UInt32, 0);
    case kAudioStreamPropertyVirtualFormat:
    case kAudioStreamPropertyPhysicalFormat: ANSWER(AudioStreamBasicDescription, format());
    case kAudioStreamPropertyAvailableVirtualFormats:
    case kAudioStreamPropertyAvailablePhysicalFormats: LIST(AudioStreamRangedDescription, &ranged, 1);
    }
    return kAudioHardwareUnknownPropertyError;
  }
  return kAudioHardwareBadObjectError;
#undef ANSWER
#undef LIST
}

static Boolean HasProperty(AudioServerPlugInDriverRef driver, AudioObjectID object, pid_t client,
                           const AudioObjectPropertyAddress *address) {
  UInt32 size = 0;
  return property(object, address, 0, NULL, 0, &size, NULL) == kAudioHardwareNoError;
}

static OSStatus IsPropertySettable(AudioServerPlugInDriverRef driver, AudioObjectID object, pid_t client,
                                   const AudioObjectPropertyAddress *address, Boolean *settable) {
  if (!HasProperty(driver, object, client, address)) return kAudioHardwareUnknownPropertyError;
  *settable = false;
  return kAudioHardwareNoError;
}

static OSStatus GetPropertyDataSize(AudioServerPlugInDriverRef driver, AudioObjectID object, pid_t client,
                                    const AudioObjectPropertyAddress *address, UInt32 qualifierSize,
                                    const void *qualifier, UInt32 *size) {
  return property(object, address, qualifierSize, qualifier, 0, size, NULL);
}

static OSStatus GetPropertyData(AudioServerPlugInDriverRef driver, AudioObjectID object, pid_t client,
                                const AudioObjectPropertyAddress *address, UInt32 qualifierSize,
                                const void *qualifier, UInt32 room, UInt32 *size, void *data) {
  return property(object, address, qualifierSize, qualifier, room, size, data);
}

static OSStatus SetPropertyData(AudioServerPlugInDriverRef driver, AudioObjectID object, pid_t client,
                                const AudioObjectPropertyAddress *address, UInt32 qualifierSize,
                                const void *qualifier, UInt32 dataSize, const void *data) {
  // The one rate there is may be asked for again.
  if (isDevice(object) && address->mSelector == kAudioDevicePropertyNominalSampleRate &&
      dataSize == sizeof(Float64) && *(const Float64 *)data == kRate) {
    return kAudioHardwareNoError;
  }
  return kAudioHardwareUnsupportedOperationError;
}

// MARK: IO

static OSStatus StartIO(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client) {
  if (!isDevice(device)) return kAudioHardwareBadObjectError;
  os_unfair_lock_lock(&gClockLock);
  if (gRunning[0] + gRunning[1] == 0) {
    gAnchor = mach_absolute_time();
    gPeriods = 0;
  }
  // A mic starting hears nothing older than itself, nor does a new feed.
  if (gRunning[deviceIndex(device)]++ == 0) memset(gRing, 0, sizeof(gRing));
  os_unfair_lock_unlock(&gClockLock);
  return kAudioHardwareNoError;
}

static OSStatus StopIO(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client) {
  if (!isDevice(device)) return kAudioHardwareBadObjectError;
  os_unfair_lock_lock(&gClockLock);
  UInt32 *running = &gRunning[deviceIndex(device)];
  if (*running > 0 && --*running == 0 && device == kObjectFeed) memset(gRing, 0, sizeof(gRing));
  os_unfair_lock_unlock(&gClockLock);
  return kAudioHardwareNoError;
}

static OSStatus GetZeroTimeStamp(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client,
                                 Float64 *sampleTime, UInt64 *hostTime, UInt64 *seed) {
  os_unfair_lock_lock(&gClockLock);
  Float64 ticksPerPeriod = gTicksPerFrame * kRingFrames;
  UInt64 now = mach_absolute_time();
  if ((Float64)gAnchor + (Float64)(gPeriods + 1) * ticksPerPeriod <= (Float64)now) gPeriods++;
  *sampleTime = (Float64)gPeriods * kRingFrames;
  *hostTime = gAnchor + (UInt64)((Float64)gPeriods * ticksPerPeriod);
  *seed = 1;
  os_unfair_lock_unlock(&gClockLock);
  return kAudioHardwareNoError;
}

static OSStatus WillDoIOOperation(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client,
                                  UInt32 operation, Boolean *will, Boolean *inPlace) {
  *will = (device == kObjectMic && operation == kAudioServerPlugInIOOperationReadInput) ||
          (device == kObjectFeed && operation == kAudioServerPlugInIOOperationWriteMix);
  *inPlace = true;
  return kAudioHardwareNoError;
}

static OSStatus BeginIOOperation(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client,
                                 UInt32 operation, UInt32 frames, const AudioServerPlugInIOCycleInfo *cycle) {
  return kAudioHardwareNoError;
}

// DoIOOperation copies the feed's mix into the ring at its sample time, and
// the ring into the mic at its own, clearing what the mic took so a feed
// that stops leaves silence. It never blocks or allocates.
static OSStatus DoIOOperation(AudioServerPlugInDriverRef driver, AudioObjectID device, AudioObjectID stream,
                              UInt32 client, UInt32 operation, UInt32 frames,
                              const AudioServerPlugInIOCycleInfo *cycle, void *main, void *secondary) {
  if (frames > kRingFrames || !main) return kAudioHardwareNoError;
  Float32 *buffer = main;
  Boolean write = device == kObjectFeed && operation == kAudioServerPlugInIOOperationWriteMix;
  Boolean read = device == kObjectMic && operation == kAudioServerPlugInIOOperationReadInput;
  if (!write && !read) return kAudioHardwareNoError;
  // A cycle's time can be just below zero as IO starts.
  Float64 time = write ? cycle->mOutputTime.mSampleTime : cycle->mInputTime.mSampleTime;
  UInt64 at = time > 0 ? (UInt64)time % kRingFrames : 0;
  UInt32 first = frames < kRingFrames - at ? frames : (UInt32)(kRingFrames - at);
  if (write) {
    memcpy(gRing + at, buffer, first * sizeof(Float32));
    memcpy(gRing, buffer + first, (frames - first) * sizeof(Float32));
  } else {
    memcpy(buffer, gRing + at, first * sizeof(Float32));
    memcpy(buffer + first, gRing, (frames - first) * sizeof(Float32));
    memset(gRing + at, 0, first * sizeof(Float32));
    memset(gRing, 0, (frames - first) * sizeof(Float32));
  }
  return kAudioHardwareNoError;
}

static OSStatus EndIOOperation(AudioServerPlugInDriverRef driver, AudioObjectID device, UInt32 client,
                               UInt32 operation, UInt32 frames, const AudioServerPlugInIOCycleInfo *cycle) {
  return kAudioHardwareNoError;
}

// MARK: Plug-in

static OSStatus Initialize(AudioServerPlugInDriverRef driver, AudioServerPlugInHostRef host) {
  mach_timebase_info_data_t timebase;
  mach_timebase_info(&timebase);
  Float64 ticksPerSecond = 1e9 * (Float64)timebase.denom / (Float64)timebase.numer;
  gTicksPerFrame = ticksPerSecond / kRate;
  return kAudioHardwareNoError;
}

static OSStatus CreateDevice(AudioServerPlugInDriverRef driver, CFDictionaryRef description,
                             const AudioServerPlugInClientInfo *client, AudioObjectID *device) {
  return kAudioHardwareUnsupportedOperationError;
}

static OSStatus DestroyDevice(AudioServerPlugInDriverRef driver, AudioObjectID device) {
  return kAudioHardwareUnsupportedOperationError;
}

static OSStatus AddDeviceClient(AudioServerPlugInDriverRef driver, AudioObjectID device,
                                const AudioServerPlugInClientInfo *client) {
  return isDevice(device) ? kAudioHardwareNoError : kAudioHardwareBadObjectError;
}

static OSStatus RemoveDeviceClient(AudioServerPlugInDriverRef driver, AudioObjectID device,
                                   const AudioServerPlugInClientInfo *client) {
  return isDevice(device) ? kAudioHardwareNoError : kAudioHardwareBadObjectError;
}

static OSStatus PerformDeviceConfigurationChange(AudioServerPlugInDriverRef driver, AudioObjectID device,
                                                 UInt64 action, void *info) {
  return kAudioHardwareNoError;
}

static OSStatus AbortDeviceConfigurationChange(AudioServerPlugInDriverRef driver, AudioObjectID device,
                                               UInt64 action, void *info) {
  return kAudioHardwareNoError;
}

static HRESULT QueryInterface(void *driver, REFIID iid, LPVOID *out);

static ULONG AddRef(void *driver) { return __atomic_add_fetch(&gRefs, 1, __ATOMIC_SEQ_CST); }

static ULONG Release(void *driver) {
  UInt32 refs = gRefs;
  while (refs > 0 && !__atomic_compare_exchange_n(&gRefs, &refs, refs - 1, false, __ATOMIC_SEQ_CST,
                                                  __ATOMIC_SEQ_CST)) {
  }
  return refs > 0 ? refs - 1 : 0;
}

static AudioServerPlugInDriverInterface gInterface = {
  NULL,
  QueryInterface,
  AddRef,
  Release,
  Initialize,
  CreateDevice,
  DestroyDevice,
  AddDeviceClient,
  RemoveDeviceClient,
  PerformDeviceConfigurationChange,
  AbortDeviceConfigurationChange,
  HasProperty,
  IsPropertySettable,
  GetPropertyDataSize,
  GetPropertyData,
  SetPropertyData,
  StartIO,
  StopIO,
  GetZeroTimeStamp,
  WillDoIOOperation,
  BeginIOOperation,
  DoIOOperation,
  EndIOOperation,
};
static AudioServerPlugInDriverInterface *gInterfacePtr = &gInterface;
static AudioServerPlugInDriverRef gDriver = &gInterfacePtr;

static HRESULT QueryInterface(void *driver, REFIID iid, LPVOID *out) {
  if (driver != gDriver || !out) return kAudioHardwareIllegalOperationError;
  CFUUIDRef asked = CFUUIDCreateFromUUIDBytes(NULL, iid);
  Boolean known = CFEqual(asked, IUnknownUUID) || CFEqual(asked, kAudioServerPlugInDriverInterfaceUUID);
  CFRelease(asked);
  if (!known) return E_NOINTERFACE;
  AddRef(driver);
  *out = gDriver;
  return S_OK;
}

// RepoGoMic_Create is the factory Info.plist names.
void *RepoGoMic_Create(CFAllocatorRef allocator, CFUUIDRef type) {
  return CFEqual(type, kAudioServerPlugInTypeUUID) ? gDriver : NULL;
}
