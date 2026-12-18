#ifndef AUDIODEV_DARWIN_H
#define AUDIODEV_DARWIN_H

#include <CoreAudio/AudioHardware.h>

// The device whose UID is uid, hidden ones too; kAudioObjectUnknown if none.
AudioObjectID audiodev_find(const char *uid);

// Writes the default input's UID into out; 0 when there is none.
int audiodev_default_input(char *out, int outLength);

// Makes the device whose UID is uid the default input; non-zero on failure.
int audiodev_set_default_input(const char *uid);

// Writes the inputs that can be the default into out, one per line: 'v'
// for a virtual device or 'h' for hardware, then its UID. Returns the
// bytes written.
int audiodev_inputs(char *out, int outLength);

void audiodev_read_output(void);

#endif
