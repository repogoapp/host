package screens

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

// micDevice names a phone's mic on the Mac, and gives it an ID that stays
// the same for that phone, so an app that picked it picks it again.
func micDevice(phone Phone) (uid, name string) {
	sum := sha256.Sum256([]byte(phone.ID))
	uid = capture.MicDevicePrefix + "." + hex.EncodeToString(sum[:6])
	name = "RepoGo Phone Mic"
	if label := strings.TrimSpace(phone.Name); label != "" {
		name = "RepoGo – " + label
	}
	return uid, name
}

// micIn forwards a phone's PCM to its mic helper while the stream asks.
type micIn struct {
	control audioSwitch
	c       *controller
	phone   Phone
	reply   func(any) error
	mu      sync.Mutex
	// audio queues the phone's PCM for the child, written by a goroutine of
	// its own: a child that stops reading fills it and loses audio, never
	// holding up the stream's other input.
	audio chan []byte
}

// micQueue is how many chunks wait for the child: half a second at the
// 20 ms the phones send.
const micQueue = 25

// write queues one chunk of the phone's PCM for the child; dropped while
// the mic is off, or when the child is a half second behind.
func (m *micIn) write(pcm []byte) {
	m.mu.Lock()
	audio := m.audio
	m.mu.Unlock()
	if audio == nil || len(pcm) == 0 {
		return
	}
	// One item with its length, so a full queue drops a whole chunk.
	select {
	case audio <- append(binary.BigEndian.AppendUint32(nil, uint32(len(pcm))), pcm...):
	default:
	}
}

func (m *micIn) say(err error) {
	mic := StreamMic{}
	if err != nil {
		if errors.Is(err, errAudioStalled) {
			mic.Error = "Your Mac's audio isn't responding, so the phone's mic is off. Remote Desktop still works."
		} else {
			mic.Error = err.Error()
		}
	}
	m.reply(StreamMessage{Type: "mic", Mic: &mic})
}

func (m *micIn) run(ctx context.Context) error {
	if m.c.d.Kind != KindDisplay {
		return errors.New("The phone's mic works only with a Mac's screen.")
	}
	source := m.c.m.audio
	uid, name := micDevice(m.phone)
	child, err := source.startMic(ctx, uid, name)
	if err != nil {
		return err
	}
	if child.feed {
		name = capture.RepoGoMicName
		changes := micDefaults(child.done, capture.StartRepoGoMic, capture.StopRepoGoMic)
		if err := changes.wait(); errors.Is(err, errAudioStalled) {
			source.stopMic(ctx, child)
			return err
		} else if err != nil {
			m.c.m.log.Warn("RepoGo Mic couldn't become the default input", "err", err)
		}
		defer func() {
			if err := changes.wait(); err != nil {
				m.c.m.log.Warn("the default input couldn't be put back", "err", err)
			}
		}()
	}
	defer source.stopMic(ctx, child)
	audio := make(chan []byte, micQueue)
	m.mu.Lock()
	m.audio = audio
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.audio = nil
		m.mu.Unlock()
	}()
	if err := m.reply(StreamMessage{Type: "mic", Mic: &StreamMic{On: true, Device: name}}); err != nil {
		return err
	}
	go child.writePCM(ctx, audio)
	select {
	case <-ctx.Done():
		return nil
	case <-child.done:
		if child.err != nil {
			return child.err
		}
		return errors.New("The phone's mic stopped.")
	}
}

type micChild struct {
	*audioChild
	uid  string
	pid  int
	feed bool
}

func (m *micChild) writePCM(ctx context.Context, audio <-chan []byte) {
	for {
		select {
		case chunk := <-audio:
			if _, err := m.input.Write(chunk); err != nil {
				return
			}
		case <-ctx.Done():
			return
		case <-m.done:
			return
		}
	}
}

// Even when claiming the input times out, release it once the claim
// returns. Calling Stop before Start finishes could lose the saved input.
type inputChanges chan error

func micDefaults(done <-chan struct{}, start, stop func() error) inputChanges {
	changes := make(inputChanges, 2)
	go func() {
		changes <- start()
		<-done
		changes <- stop()
	}()
	return changes
}

func (c inputChanges) wait() error {
	select {
	case err := <-c:
		return err
	case <-time.After(audioTimeout):
		return errAudioStalled
	}
}
