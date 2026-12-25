// The simulator's monitormotion service, spoken to over XPC as CoreDevice's
// DeviceMotionManager does: one request opens a stream, each event carries
// new samples and wants an answer, which says whether to go on.
#import "hinge_darwin.h"

#import <dlfcn.h>
#import <mach/mach.h>
#import <objc/message.h>
#import <xpc/xpc.h>

static NSString *const kCoreDevice = @"/Library/Developer/PrivateFrameworks/CoreDevice.framework";
// The least the hinge moves, in degrees, for the service to say so.
static const double kLeastMove = 1;
static const int64_t kReconnectNs = 2 * NSEC_PER_SEC;
// How long without a sample means the hinge has stopped.
static const int64_t kSettledNs = 200 * NSEC_PER_MSEC;

typedef xpc_object_t (*EndpointFn)(mach_port_t, uint64_t, uint64_t) __attribute__((ns_returns_retained));
typedef xpc_connection_t (*ConnectFn)(xpc_object_t) __attribute__((ns_returns_retained));
typedef void (*EnableFn)(xpc_connection_t);

// A connection to the service inside the simulator, or nil without one.
static xpc_connection_t connectMotion(NSObject *device) {
  EndpointFn endpointFrom = (EndpointFn)dlsym(RTLD_DEFAULT, "xpc_endpoint_create_mach_port_4sim");
  ConnectFn connectTo = (ConnectFn)dlsym(RTLD_DEFAULT, "xpc_connection_create_from_endpoint");
  EnableFn enable = (EnableFn)dlsym(RTLD_DEFAULT, "xpc_connection_enable_sim2host_4sim");
  SEL lookup = NSSelectorFromString(@"lookup:error:");
  if (!endpointFrom || !connectTo || !enable || ![device respondsToSelector:lookup]) return nil;
  NSError *error = nil;
  mach_port_t port = ((mach_port_t (*)(id, SEL, NSString *, NSError **))objc_msgSend)(
      device, lookup, @"com.apple.coredevice.feature.monitormotion", &error);
  if (port == MACH_PORT_NULL) return nil;
  xpc_object_t endpoint = endpointFrom(port, 0, 0);
  xpc_connection_t connection = endpoint ? connectTo(endpoint) : nil;
  if (connection) enable(connection);
  return connection;
}

// CoreDevice's version as its messages carry it; nil when it can't be read.
static xpc_object_t coreDeviceVersion(void) {
  NSString *version = [[NSBundle bundleWithPath:kCoreDevice] objectForInfoDictionaryKey:@"CFBundleVersion"];
  if (![version isKindOfClass:NSString.class] || version.length == 0) return nil;
  xpc_object_t components = xpc_array_create(NULL, 0);
  NSArray<NSString *> *parts = [version componentsSeparatedByString:@"."];
  for (NSString *part in parts) xpc_array_append_value(components, xpc_uint64_create((uint64_t)part.longLongValue));
  xpc_object_t out = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_value(out, "components", components);
  xpc_dictionary_set_int64(out, "originalComponentsCount", (int64_t)parts.count);
  xpc_dictionary_set_string(out, "stringValue", version.UTF8String);
  return out;
}

// The request that opens the stream, its samples coming on channel.
static xpc_object_t hingeRequest(const char *udid, NSUUID *channel, xpc_object_t version) {
  xpc_object_t converter = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_double(converter, "coefficient", 1);
  xpc_dictionary_set_double(converter, "constant", 0);
  xpc_object_t degrees = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_string(degrees, "symbol", "°");
  xpc_dictionary_set_value(degrees, "converter", converter);
  xpc_object_t threshold = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_double(threshold, "value", kLeastMove);
  xpc_dictionary_set_value(threshold, "unit", degrees);
  // A Swift Duration: its high and low halves, in attoseconds. A tenth of a second.
  xpc_object_t interval = xpc_array_create(NULL, 0);
  xpc_array_append_value(interval, xpc_int64_create(0));
  xpc_array_append_value(interval, xpc_uint64_create(100000000000000000ULL));
  xpc_object_t config = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_value(config, "changeThreshold", threshold);
  xpc_dictionary_set_value(config, "updateInterval", interval);

  uuid_t bytes;
  [channel getUUIDBytes:bytes];
  xpc_object_t proxy = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_uuid(proxy, "sideChannel", bytes);
  xpc_object_t input = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_value(input, "actualInput", config);
  xpc_dictionary_set_value(input, "streamProxy", proxy);

  xpc_object_t request = xpc_dictionary_create(NULL, NULL, 0);
  xpc_dictionary_set_string(request, "CoreDevice.actionIdentifier", "com.apple.coredevice.action.streamhingeangle");
  xpc_dictionary_set_string(request, "CoreDevice.deviceIdentifier", udid);
  xpc_dictionary_set_string(request, "CoreDevice.invocationIdentifier", NSUUID.UUID.UUIDString.UTF8String);
  xpc_dictionary_set_int64(request, "CoreDevice.CoreDeviceDDIProtocolVersion", 1);
  xpc_dictionary_set_value(request, "CoreDevice.coreDeviceVersion", version);
  xpc_dictionary_set_value(request, "CoreDevice.input", input);
  return request;
}

static xpc_object_t dictionaryIn(xpc_object_t from, const char *key) {
  xpc_object_t value = from ? xpc_dictionary_get_value(from, key) : nil;
  return value && xpc_get_type(value) == XPC_TYPE_DICTIONARY ? value : nil;
}

// The newest valid angle an event carries, or a negative number without one.
// A sample has two: the hinge's own, and "angle", smoothed. The smoothed one
// rests short in between (85° for a hinge at 90°) but snaps to shut and flat,
// after which the hinge's own last degrees aren't sent.
static double newestAngle(xpc_object_t event) {
  xpc_object_t pushing = dictionaryIn(dictionaryIn(event, "CoreDevice.XPCMessageKey.sideChannelStatus"), "pushing");
  xpc_object_t samples = pushing ? xpc_dictionary_get_value(pushing, "elements") : nil;
  if (!samples || xpc_get_type(samples) != XPC_TYPE_ARRAY) return -1;
  __block double angle = -1, newest = -1;
  xpc_array_apply(samples, ^bool(size_t index, xpc_object_t sample) {
    if (xpc_get_type(sample) != XPC_TYPE_DICTIONARY || !xpc_dictionary_get_bool(sample, "isAngleValid")) return true;
    double at = xpc_dictionary_get_double(sample, "timestamp");
    xpc_object_t own = dictionaryIn(sample, "mechanicalAngle"), smoothed = dictionaryIn(sample, "angle");
    if (own && smoothed && at >= newest) {
      newest = at;
      angle = xpc_dictionary_get_double(smoothed, "value");
      if (angle > 0 && angle < 180) angle = xpc_dictionary_get_double(own, "value");
    }
    return true;
  });
  return angle;
}

static void follow(NSObject *device, NSString *udid, dispatch_queue_t queue, void (^settled)(double)) {
  static xpc_connection_t current;  // kept for simcap's life; queue's
  xpc_object_t version = coreDeviceVersion();
  xpc_connection_t connection = version ? connectMotion(device) : nil;
  current = connection;
  if (!connection) {
    fprintf(stderr, "simcap: this simulator doesn't say how far it's folded\n");
    return;
  }
  __block BOOL ended = NO;
  __block uint64_t samples = 0;
  // The service went away. One that worked is tried again (it restarted);
  // one that never did isn't there to follow.
  void (^lost)(void) = ^{
    if (ended) return;
    ended = YES;
    if (current) xpc_connection_cancel(current);
    current = nil;
    if (samples == 0) {
      fprintf(stderr, "simcap: this simulator doesn't say how far it's folded\n");
      return;
    }
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, kReconnectNs), queue, ^{ follow(device, udid, queue, settled); });
  };
  xpc_connection_set_target_queue(connection, queue);
  xpc_connection_set_event_handler(connection, ^(xpc_object_t event) {
    if (ended) return;
    if (xpc_get_type(event) != XPC_TYPE_DICTIONARY) return lost();
    // The next samples wait for this answer.
    xpc_object_t answer = xpc_dictionary_create_reply(event);
    if (answer) {
      xpc_dictionary_set_bool(answer, "CoreDevice.XPCMessageKey.cancellationRequested", false);
      xpc_connection_send_message(current, answer);
    }
    double angle = newestAngle(event);
    if (angle < 0) return;
    // Folding shut from flat passes half open on the way: only where it stops counts.
    uint64_t mine = ++samples;
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, kSettledNs), queue, ^{
      if (!ended && mine == samples) settled(angle);
    });
  });
  xpc_connection_resume(connection);
  // The request itself is only answered when the stream ends.
  xpc_connection_send_message_with_reply(connection, hingeRequest(udid.UTF8String, NSUUID.UUID, version), queue,
                                         ^(xpc_object_t reply) { lost(); });
}

void simcap_follow_hinge(NSObject *device, const char *udid, void (^settled)(double angle)) {
  dispatch_queue_t queue = dispatch_queue_create("app.repogo.simcap.hinge", DISPATCH_QUEUE_SERIAL);
  NSString *id = @(udid);
  dispatch_async(queue, ^{ follow(device, id, queue, settled); });
}
