package screens

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type audioMessage struct {
	Audio *struct {
		SampleRate int `json:"sample_rate"`
		Channels   int `json:"channels"`
	} `json:"audio"`
	Mic *struct {
		PID  int  `json:"pid"`
		Feed bool `json:"feed"`
	} `json:"mic"`
	Updated bool `json:"updated"`
}

type audioChild struct {
	input    io.WriteCloser
	messages chan audioMessage
	done     chan struct{}
	stopping chan struct{}
	stopOnce sync.Once
	signaled bool // read after done closes
	kill     func()
	err      error // read after done closes
}

func startAudioChild(args []string, frame func([]byte) error) (*audioChild, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	var stderr tail
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &audioChild{
		input:    in,
		messages: make(chan audioMessage, 1),
		done:     make(chan struct{}),
		stopping: make(chan struct{}),
		kill:     func() { cmd.Process.Kill() },
	}
	go func() {
		defer close(child.done)
		err := readFrames(out, frame, func(data []byte) {
			var msg audioMessage
			if json.Unmarshal(data, &msg) == nil {
				select {
				case child.messages <- msg:
				case <-child.stopping:
				}
			}
		})
		if err != nil {
			in.Close()
		}
		child.err = cmd.Wait()
		if cmd.ProcessState != nil {
			status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
			child.signaled = ok && status.Signaled()
		}
		if why := stderr.String(); child.err != nil && why != "" {
			child.err = errors.New(why)
		} else if err != nil {
			child.err = err
		}
	}()
	return child, nil
}

func (c *audioChild) await(ctx context.Context, timeout time.Duration, timeoutErr error) (audioMessage, error) {
	select {
	case m := <-c.messages:
		return m, nil
	case <-c.done:
		if c.err != nil {
			return audioMessage{}, c.err
		}
		return audioMessage{}, errors.New("The audio helper stopped.")
	case <-ctx.Done():
		return audioMessage{}, ctx.Err()
	case <-time.After(timeout):
		return audioMessage{}, timeoutErr
	}
}

func (c *audioChild) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}
