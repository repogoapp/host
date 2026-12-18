//go:build darwin && cgo && audiostress

package capture

/*
#cgo CFLAGS: -DREPOGO_AUDIO_STRESS
extern int audiocap_wait_for_signal;
*/
import "C"

// RequireAudioSignal makes the first stress helper withhold AAC until
// the tap delivers non-silent PCM. Encoded silence also has real bytes.
func RequireAudioSignal() { C.audiocap_wait_for_signal = 1 }
