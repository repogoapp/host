#ifndef MICCAP_DARWIN_H
#define MICCAP_DARWIN_H

// Plays the phone's 16-bit mono 24 kHz PCM read from in, each chunk behind
// a 4-byte big-endian length, into the device feedUID if it exists, else as
// a public device uid named name. Says it's ready on out, as the capture
// children's host messages, and returns when in closes; non-zero with why
// on failure.
int miccap_run(int in, int out, const char *uid, const char *name, const char *feedUID, char *why,
               int whyLength);

// Removes every device whose ID starts with prefix.
void miccap_remove(const char *prefix);

#endif
