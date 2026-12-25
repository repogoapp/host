#include <mach/mach.h>
#include <stdint.h>

// One picture of a simulator's screen as simcap hands it to RepoGo's desktop
// app on the same Mac: the simulator's own IOSurface, by a mach port. The
// app's add-on (apps/desktop/native/surface) includes this file too.
// What the app's bootstrap service is called, before its process ID.
#define SURFACE_SERVICE "app.repogo.surface."
#define SURFACE_TOKEN_SIZE 64
#define SURFACE_MESSAGE_ID 0x52475331  // "RGS1": bump it with the layout

typedef struct {
  mach_msg_header_t header;
  mach_msg_body_t body;
  mach_msg_port_descriptor_t surface;
  // Quarter turns, clockwise, that show the picture upright.
  uint32_t turns;
  // The view it's for, as the app named it.
  char token[SURFACE_TOKEN_SIZE];
} SurfaceMessage;
