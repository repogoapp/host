#ifndef AUDIOLOCK_DARWIN_H
#define AUDIOLOCK_DARWIN_H

#include <errno.h>
#include <sys/file.h>

// Each helper owns its descriptor until exit, even after losing the
// host. Drop the lock during streaming so other helpers can run.
static inline int audio_lock(int fd) {
  while (flock(fd, LOCK_EX) != 0) {
    if (errno != EINTR) return -1;
  }
  return 0;
}

static inline int audio_unlock(int fd) {
  while (flock(fd, LOCK_UN) != 0) {
    if (errno != EINTR) return -1;
  }
  return 0;
}

#endif
