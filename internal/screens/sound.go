package screens

import (
	"context"
	"errors"
)

type soundOut struct {
	control audioSwitch
	c       *controller
	framed  *framer
	reply   func(any) error
}

func (s *soundOut) say(err error) {
	a := StreamAudio{}
	if err != nil {
		a.Error = err.Error()
	}
	s.reply(StreamMessage{Type: "audio", Audio: &a})
}

func (s *soundOut) run(ctx context.Context) error {
	if s.c.d.Kind != KindDisplay {
		return errors.New("Sound comes only from a Mac's screen for now.")
	}
	source := s.c.m.audio
	l, config, err := source.join(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if l != nil {
			source.leave(l)
		}
	}()
	if err := s.reply(StreamMessage{Type: "audio", Audio: &config}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-l.failed:
			l = nil // already detached; report before a stuck child times out
			return err
		case frame := <-l.frames:
			if err := s.framed.audio(frame); err != nil {
				return err
			}
		}
	}
}
