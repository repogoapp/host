// A foldable simulator's hinge, as the simulator's own motion service reports it.
#pragma once
#import <Foundation/Foundation.h>

// Tells settled the hinge's angle in degrees (0 shut, 180 flat): where it is
// now, then where it comes to rest after each move, whoever made it. Keeps
// following for simcap's life; without the service (an older Xcode) it says
// so on stderr and settled is never called.
void simcap_follow_hinge(NSObject *device, const char *udid, void (^settled)(double angle));
