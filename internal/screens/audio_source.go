package screens

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

var errAudioStalled = errors.New("Your Mac's audio isn't responding, so its sound is off. Remote Desktop still works.")

const (
	audioTimeout = 2 * time.Second
	// Bluetooth routes and the system audio permission prompt can take longer than teardown.
	audioStartup = 10 * time.Second
	// A killed helper leaves asynchronous teardown to coreaudiod.
	audioCooldown = 5 * time.Second
	// Eight 1024-sample AAC units at 48 kHz hold about 170 ms.
	soundQueue = 8
)

var errAudioStartup = errors.New("It took too long to start audio. Check your Mac's audio output and recording permission, then try again.")

// Core Audio can deadlock when a muting tap starts during another's
// teardown. Hold mu through ready, each description change and Wait,
// never while waiting for PCM or a socket.
type audioSource struct {
	mu      sync.Mutex
	ready   chan struct{}
	closed  bool
	retryAt time.Time
	start   func([]string, func([]byte) error) (*audioChild, error)
	probe   func() bool
	sound   *audioChild
	config  StreamAudio
	mics    map[string]*micChild

	// A child must be able to finish writing even while stop holds mu.
	listenersMu sync.Mutex
	listeners   map[*soundListener]struct{}
}

func newAudioSource() *audioSource {
	return &audioSource{
		ready:     make(chan struct{}),
		start:     startAudioChild,
		probe:     audioProbe(capture.ReadAudioOutput),
		mics:      make(map[string]*micChild),
		listeners: make(map[*soundListener]struct{}),
	}
}

// RestoreAudio gates the first helper on cleanup without blocking host startup.
func (m *Manager) RestoreAudio() {
	go func() {
		if err := capture.RemoveMicDevices(); err != nil {
			m.log.Warn("could not clean up old microphone devices", "err", err)
		}
		close(m.audio.ready)
		if err := capture.RestoreDefaultInput(); err != nil {
			m.log.Warn("the default input couldn't be put back", "err", err)
		}
	}()
}

// Close keeps the sound tap's exclusions intact until every mic is quiet.
func (m *Manager) Close() {
	s := m.audio
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, mic := range s.mics {
		s.stopChild(mic.audioChild)
	}
	clear(s.mics)
	s.fail(context.Canceled)
}

// A stuck HAL read can't be cancelled. Share it until it returns so
// reconnecting phones can't strand more threads.
func audioProbe(read func()) func() bool {
	var mu sync.Mutex
	var pending chan struct{}
	return func() bool {
		mu.Lock()
		if pending == nil {
			pending = make(chan struct{})
			go func(done chan struct{}) {
				read()
				mu.Lock()
				pending = nil
				close(done)
				mu.Unlock()
			}(pending)
		}
		done := pending
		mu.Unlock()
		select {
		case <-done:
			return true
		case <-time.After(audioTimeout):
			return false
		}
	}
}

type soundListener struct {
	frames chan []byte
	failed chan error
}

func (s *audioSource) join(ctx context.Context) (*soundListener, StreamAudio, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, StreamAudio{}, err
	}
	if s.sound == nil {
		if err := s.startSound(ctx); err != nil {
			return nil, StreamAudio{}, err
		}
	}
	l := &soundListener{frames: make(chan []byte, soundQueue), failed: make(chan error, 1)}
	s.listenersMu.Lock()
	s.listeners[l] = struct{}{}
	s.listenersMu.Unlock()
	return l, s.config, nil
}

func (s *audioSource) leave(l *soundListener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listenersMu.Lock()
	delete(s.listeners, l)
	empty := len(s.listeners) == 0
	s.listenersMu.Unlock()
	if empty && s.sound != nil {
		s.stopSound()
	}
}

func (s *audioSource) broadcast(frame []byte) error {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	for l := range s.listeners {
		select {
		case l.frames <- frame:
		default: // a slow phone loses a whole unit, never another phone's
		}
	}
	return nil
}

func (s *audioSource) exclusions() []int {
	pids := make([]int, 0, len(s.mics))
	for _, mic := range s.mics {
		if !mic.exited() {
			pids = append(pids, mic.pid)
		}
	}
	slices.Sort(pids)
	return pids
}

func (s *audioSource) startSound(ctx context.Context) error {
	exclude, _ := json.Marshal(s.exclusions())
	child, msg, err := s.open(ctx, []string{"audiocap", "mute", string(exclude)}, s.broadcast)
	if err != nil {
		return err
	}
	if msg.Audio == nil {
		s.stopChild(child)
		return errors.New("Couldn't read the Mac's sound format.")
	}
	codec := AudioCodecAAC
	s.config = StreamAudio{On: true, Codec: &codec, SampleRate: &msg.Audio.SampleRate, Channels: &msg.Audio.Channels}
	s.sound = child
	go s.watch(child)
	return nil
}

func (s *audioSource) watch(child *audioChild) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-child.done:
			err = child.err
			if err == nil {
				err = errors.New("The sound stopped.")
			}
		case <-ticker.C:
			if s.probe() {
				continue
			}
			err = errAudioStalled
		}
		s.mu.Lock()
		if s.sound == child {
			s.fail(err)
		}
		s.mu.Unlock()
		return
	}
}

func (s *audioSource) fail(err error) {
	s.listenersMu.Lock()
	for l := range s.listeners {
		l.failed <- err
	}
	clear(s.listeners)
	s.listenersMu.Unlock()
	if s.sound != nil {
		s.stopSound()
	}
}

func (s *audioSource) stopSound() {
	s.stopChild(s.sound)
	s.sound = nil
}

// Don't pass mic audio to the child until the tap has acknowledged
// the entire list. A rejected description needs a fresh tap.
func (s *audioSource) updateSound(ctx context.Context) {
	if s.sound == nil {
		return
	}
	// The shared tap outlives the mic stream that triggered the change.
	ctx = context.WithoutCancel(ctx)
	if err := json.NewEncoder(s.sound.input).Encode(s.exclusions()); err == nil {
		msg, err := s.sound.await(ctx, audioTimeout, errAudioStalled)
		if errors.Is(err, errAudioStalled) {
			s.fail(err)
			return
		}
		if err == nil && msg.Updated {
			return
		}
	}
	s.stopSound()
	if err := s.startSound(ctx); err != nil {
		s.fail(err)
	}
}

// The helper chooses between the driver feed and a public muting tap.
// Both must start under the lock, before we know which it will use.
func (s *audioSource) startMic(ctx context.Context, uid, name string) (*micChild, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Reconnecting with the same UID mustn't remove a live aggregate.
	old := s.mics[uid]
	if old != nil {
		s.stopChild(old.audioChild)
		delete(s.mics, uid)
	}
	child, msg, err := s.open(ctx, []string{"miccap", uid, name}, func([]byte) error { return nil })
	if err == nil && msg.Mic == nil {
		s.stopChild(child)
		err = errors.New("Couldn't start the phone's mic.")
	}
	if err != nil {
		if old != nil {
			s.updateSound(ctx)
		}
		return nil, err
	}
	mic := &micChild{audioChild: child, uid: uid, pid: msg.Mic.PID, feed: msg.Mic.Feed}
	s.mics[uid] = mic
	s.updateSound(ctx)
	return mic, nil
}

func (s *audioSource) stopMic(ctx context.Context, mic *micChild) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mics[mic.uid] != mic {
		return
	}
	s.stopChild(mic.audioChild)
	delete(s.mics, mic.uid)
	s.updateSound(ctx)
}

// Only one request is outstanding. The first message means startup
// finished, including the aggregate's creation and any IO start.
func (s *audioSource) open(ctx context.Context, args []string, frame func([]byte) error) (*audioChild, audioMessage, error) {
	if s.closed {
		return nil, audioMessage{}, context.Canceled
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, audioMessage{}, ctx.Err()
	case <-time.After(audioTimeout):
		return nil, audioMessage{}, errAudioStalled
	}
	if s.coolingDown() {
		return nil, audioMessage{}, errAudioStalled
	}
	if !s.probe() {
		if s.sound != nil {
			s.fail(errAudioStalled)
		}
		return nil, audioMessage{}, errAudioStalled
	}
	if err := ctx.Err(); err != nil {
		return nil, audioMessage{}, err
	}
	child, err := s.start(args, frame)
	if err != nil {
		return nil, audioMessage{}, err
	}
	msg, err := child.await(ctx, audioStartup, errAudioStartup)
	if err != nil {
		s.stopChild(child)
		return nil, audioMessage{}, err
	}
	return child, msg, nil
}

// A helper can die before its watcher gets mu to record the exit.
func (s *audioSource) coolingDown() bool {
	if time.Now().Before(s.retryAt) || (s.sound != nil && s.sound.exited() && s.sound.signaled) {
		return true
	}
	for _, mic := range s.mics {
		if mic.exited() && mic.signaled {
			return true
		}
	}
	return false
}

// EOF lets both helpers unregister their devices. Reap even a forced
// exit before another helper is allowed to start.
func (s *audioSource) stopChild(c *audioChild) {
	c.stopOnce.Do(func() {
		close(c.stopping)
		timer := time.AfterFunc(childWait, c.kill)
		defer timer.Stop()
		c.input.Close()
		<-c.done
		if c.signaled {
			s.retryAt = time.Now().Add(audioCooldown)
		}
	})
}
