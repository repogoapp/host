package emulator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
)

// sharedSize holds any frame an emulator draws (4096 by 4096), as large as
// the messages readFrame takes. Only the pages a frame fills cost memory.
const sharedSize = 64 << 20

// Screen hands each the frames the main display draws, at its own size, until
// ctx ends; a frame's pixels are good until each returns. They come through
// shared memory (as messages, over 600 MB a second), or in messages from an
// emulator that can't share. One read late can hold part of the next frame,
// which comes right after.
func (c *Client) Screen(ctx context.Context, each func(Frame) error) error {
	for {
		if err := c.screen(ctx, each); !errors.Is(err, errResized) {
			return err
		}
	}
}

// errResized is a display that changed how many pixels it has: a fold. The
// emulator writes only frames as large as a stream's first to its shared
// memory: after, it says the new size over the old picture (checked 12-24 on
// 37.4.1). A new stream has the new size; a turn, as many pixels, is fine.
var errResized = errors.New("the emulator's display changed size")

// screen is one stream of Screen's.
func (c *Client) screen(ctx context.Context, each func(Frame) error) error {
	var shared []byte
	var path, handle string
	if c.shares {
		var err error
		if shared, path, err = shareMemory(); err != nil {
			return err
		}
		defer syscall.Munmap(shared)
		defer os.Remove(path)
		handle = "file://" + path
	}
	opened, first := false, 0
	return c.Stream(ctx, "streamScreenshot", screenFormat(handle), func(m []byte) error {
		if c.shares && !opened {
			// Both ends have it open: without a name, it goes when they do.
			os.Remove(path)
			opened = true
		}
		frame, err := parseImage(m)
		if err != nil {
			return err
		}
		size := frame.Width * frame.Height * 4
		if c.shares && len(frame.Pixels) == 0 {
			if size > len(shared) {
				return fmt.Errorf("emulator drew a %d by %d frame, larger than its shared memory", frame.Width, frame.Height)
			}
			if first == 0 {
				first = size
			} else if size != 0 && size != first {
				return errResized
			}
			frame.Pixels = shared[:size]
		}
		// An inactive display sends an empty frame; the last one stays.
		if size == 0 || len(frame.Pixels) < size {
			return nil
		}
		return each(frame)
	})
}

// shareMemory maps a new file only this user can open, and answers its path.
func shareMemory() ([]byte, string, error) {
	f, err := os.CreateTemp("", "repogo-screen-*")
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	err = f.Truncate(sharedSize)
	if err == nil {
		var shared []byte
		if shared, err = syscall.Mmap(int(f.Fd()), 0, sharedSize, syscall.PROT_READ, syscall.MAP_SHARED); err == nil {
			return shared, f.Name(), nil
		}
	}
	os.Remove(f.Name())
	return nil, "", err
}
