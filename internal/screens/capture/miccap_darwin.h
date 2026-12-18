#ifndef MICCAP_DARWIN_H
#define MICCAP_DARWIN_H

// Plays length-prefixed 16-bit mono 24 kHz PCM from in into feedUID if
// available, else a public device uid named name. The caller holds lock
// on entry. The helper releases it after reporting ready on out and takes
// it again for tap teardown. Returns zero on EOF or non-zero with why.
int miccap_run(int lock, int in, int out, const char *uid, const char *name, const char *feedUID, char *why,
               int whyLength);

// Removes every device whose ID starts with prefix.
void miccap_remove(const char *prefix);

#endif
