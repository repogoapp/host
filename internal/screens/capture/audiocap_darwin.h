#ifndef AUDIOCAP_DARWIN_H
#define AUDIOCAP_DARWIN_H

// Captures the Mac's sound with a process tap and writes framed AAC-LC
// (48 kHz stereo) to out. mute silences the speakers. Each line on in
// replaces the excluded PIDs. Returns zero on EOF or non-zero with why
// on failure. lock is held on entry and again during teardown.
int audiocap_run(int lock, int in, int out, int mute, const char *pids, char *why, int whyLength);

#endif
