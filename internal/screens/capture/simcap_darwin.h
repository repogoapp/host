#include <stdint.h>

// The exit status of a capture whose video encoder stopped answering: the
// host starts a fresh capture (capture.ExitEncoderStalled matches).
#define SIMCAP_EXIT_ENCODER_STALLED 75

// Starts capturing the booted simulator udid, writing H.264 frames to fd out,
// each a 4-byte big-endian length, the capture time (8 bytes, big-endian
// microseconds), then its length-prefixed NAL units; 0 on
// success, else a negative code with why in err.
// universal: the panel and its turn are followed through CoreDevice (iOS 26 and later).
int simcap_start(const char *developer_dir, const char *udid, int universal, int out, char *err, int err_len);
// A source boundary and a keyframe on the running capture's output.
int simcap_select(const char *developer_dir, const char *udid, int selection, int universal, char *err, int err_len);
// Instead of capturing it, takes the simulator's input, and reads its elements.
// universal: touches and keys go through Universal HID (iOS 26 and later), not Indigo.
// 0 on success, SIMCAP_INPUT_STUCK when only touches and keys can't be played,
// the simulator having stopped answering, else a negative code; with why in err.
#define SIMCAP_INPUT_STUCK 1
int simcap_input_start(const char *developer_dir, const char *udid, int universal, int out, char *err, int err_len);
// Before simcap_start or simcap_screen_start: the screen goes to the app on
// this Mac that asked, as a surface ("<bootstrap service>/<token>"), or as
// video when there's no such app.
void simcap_share(const char *to);
// Wakes the system's encoder while the screen is still being found, unless
// it's shared. simcap_start does it itself.
void simcap_warm(void);
// From now on the screen goes as video, from a keyframe.
void simcap_video(void);
// The panel CoreDevice reports active, by screen ID; 0 until it says.
uint32_t simcap_active_screen(void);
// A panel's size in points, upright, from the device type; 0 on success.
// Screen 0 is the largest.
int simcap_panel_size(uint32_t screen, double *width, double *height);
// phase: 0 down, 1 move, 2 up. x and y are fractions of the screen.
void simcap_touch(int phase, double x, double y);
// An Indigo button by its event source (0 home, 1 lock, 0x400002 Siri, 0xbb8
// side, 0x3f0 software keyboard), held hold_ms before release.
void simcap_button(int source, int hold_ms);
void simcap_hid(int page, int usage);
// Turns a watch's Digital Crown: positive scrolls down, in the points a wheel
// would. 0, or -1 where it can't.
int simcap_crown(double delta);
// A hardware button by its HID page and usage, through the simulator's
// dtuhidd (Xcode 27), held hold_ms before release; 0 on success, negative
// where the simulator has no dtuhidd.
int simcap_service_button(int page, int usage, int hold_ms);
void simcap_key(int usage, int down);
int simcap_rotate(int orientation);
// A foldable's pose: closed, open, book or laptop. 0 on success.
int simcap_fold(const char *pose);
// A Mac screen's frames: start the encoder on fd out, then hand it BGRA pixels.
void simcap_screen_start(int out, int maxShortSide, int bitRate);
void simcap_encode_pixels(const void *pixels, int width, int height, int stride, int rgba);
// Writes a JSON message for the host, on stdout beside the frames.
void simcap_tell(const char *json, int len);
// Makes the next frame a keyframe, and encodes the screen again even if it
// hasn't changed, so a phone whose decoder failed recovers at once.
void simcap_keyframe(void);
// Turns frames, from the next, by quarter turns clockwise (0 to 3) to show
// the screen upright; touches still come as fractions of the framebuffer.
void simcap_turn(int turns);
// The turn the frames go out at now: the panel's own, read at start, until
// the host sends one.
int simcap_current_turn(void);
void simcap_credit(int frames);
void simcap_bitrate(int bitsPerSecond);
void simcap_memory_warning(void);
// Shows (on) or hides the on-screen keyboard; 0 on success.
int simcap_onscreen_keyboard(int on);
void simcap_ca_debug(const char *name, int enabled);
void simcap_stop(void);
