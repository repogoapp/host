#import <servers/bootstrap.h>
#import <string.h>
#import "surface_darwin.h"
#import "surface_message.h"

static mach_port_t gApp;
static char gToken[SURFACE_TOKEN_SIZE];

bool surface_open(const char *to) {
  const char *slash = strchr(to, '/');
  char service[BOOTSTRAP_MAX_NAME_LEN];
  if (strncmp(to, SURFACE_SERVICE, strlen(SURFACE_SERVICE)) != 0) return false;
  if (!slash || (size_t)(slash - to) >= sizeof service || strlen(slash + 1) >= sizeof gToken) return false;
  strlcpy(service, to, (size_t)(slash - to) + 1);
  strlcpy(gToken, slash + 1, sizeof gToken);
  return bootstrap_look_up(bootstrap_port, service, &gApp) == KERN_SUCCESS;
}

SurfaceResult surface_send(IOSurfaceRef surface, int turns) {
  mach_port_t port = IOSurfaceCreateMachPort(surface);
  if (port == MACH_PORT_NULL) return SurfaceGone;
  SurfaceMessage message = {
      .header = {.msgh_bits = MACH_MSGH_BITS_SET(MACH_MSG_TYPE_COPY_SEND, 0, 0, MACH_MSGH_BITS_COMPLEX),
                 .msgh_size = sizeof message,
                 .msgh_remote_port = gApp,
                 .msgh_id = SURFACE_MESSAGE_ID},
      .body = {.msgh_descriptor_count = 1},
      .surface = {.name = port, .disposition = MACH_MSG_TYPE_MOVE_SEND, .type = MACH_MSG_PORT_DESCRIPTOR},
      .turns = (uint32_t)turns,
  };
  strlcpy(message.token, gToken, sizeof message.token);
  kern_return_t sent = mach_msg(&message.header, MACH_SEND_MSG | MACH_SEND_TIMEOUT, sizeof message, 0, MACH_PORT_NULL, 0,
                                MACH_PORT_NULL);
  if (sent == KERN_SUCCESS) return SurfaceSent;
  mach_msg_destroy(&message.header);
  return sent == MACH_SEND_TIMED_OUT ? SurfaceBusy : SurfaceGone;
}
