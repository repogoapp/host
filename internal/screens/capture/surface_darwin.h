#include <IOSurface/IOSurfaceRef.h>
#include <stdbool.h>

// Aims surfaces at the app that asked, by "<bootstrap service>/<token>".
// False when no such app is on this Mac: a mach port only reaches this login.
bool surface_open(const char *to);

typedef enum {
  SurfaceSent,
  SurfaceBusy,  // the app hasn't taken the last few: try again shortly
  SurfaceGone,
} SurfaceResult;
SurfaceResult surface_send(IOSurfaceRef surface, int turns);
