// Command simswitch alternates a fresh capture and a source change to the
// same simulator. Pass a host binary and the UDIDs of two booted simulators.
// Reports time to a self-contained first picture without keeping any video.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: simswitch <host> <first> <second>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := measure(ctx, os.Args[1], os.Args[2:]); err != nil {
		log.Fatal(err)
	}
}

type source struct {
	cmd      *exec.Cmd
	commands io.WriteCloser
	frames   *bufio.Reader
}

func open(ctx context.Context, host, id string) (*source, error) {
	cmd := exec.CommandContext(ctx, host, "simcap", id, "universal")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	return &source{cmd, in, bufio.NewReader(out)}, nil
}

func (s *source) close() {
	s.commands.Close()
	io.Copy(io.Discard, s.frames)
	s.cmd.Wait()
}

func measure(ctx context.Context, host string, ids []string) error {
	live, err := open(ctx, host, ids[0])
	if err != nil {
		return err
	}
	defer live.close()
	if err = live.picture(0); err != nil {
		return err
	}
	fmt.Println("target,cold_ms,select_ms")
	for i := 1; i <= 10; i++ {
		target := ids[i%2]
		start := time.Now()
		cold, err := open(ctx, host, target)
		if err != nil {
			return err
		}
		err = cold.picture(0)
		fresh := time.Since(start)
		cold.close()
		if err != nil {
			return err
		}
		start = time.Now()
		request := capture.Input{Action: capture.ActionSelect, ID: i, Value: target, Universal: true}
		if err = json.NewEncoder(live.commands).Encode(request); err != nil {
			return err
		}
		if err = live.picture(i); err != nil {
			return err
		}
		fmt.Printf("%d,%d,%d\n", i%2, fresh.Milliseconds(), time.Since(start).Milliseconds())
	}
	return nil
}

func (s *source) picture(id int) error {
	boundary := id == 0
	for {
		var n uint32
		if err := binary.Read(s.frames, binary.BigEndian, &n); err != nil {
			return err
		}
		size := n & 0x7fffffff
		if size > 16<<20 {
			return fmt.Errorf("oversize frame %d", size)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(s.frames, data); err != nil {
			return err
		}
		if n != size {
			var message struct {
				Selected int    `json:"selected"`
				Error    string `json:"selection_error"`
			}
			if err := json.Unmarshal(data, &message); err != nil {
				return err
			}
			if message.Error != "" {
				return fmt.Errorf("selection %d: %s", id, message.Error)
			}
			if message.Selected != 0 {
				boundary = message.Selected == id
			}
			continue
		}
		if !boundary {
			continue
		}
		if len(data) < 8 {
			return io.ErrUnexpectedEOF
		}
		var sps, pps, idr bool
		for data = data[8:]; len(data) >= 5; {
			size := int(binary.BigEndian.Uint32(data))
			if size == 0 || size > len(data)-4 {
				return io.ErrUnexpectedEOF
			}
			switch data[4] & 31 {
			case 7:
				sps = true
			case 8:
				pps = true
			case 5:
				idr = true
			}
			data = data[4+size:]
		}
		if !sps || !pps || !idr {
			return fmt.Errorf("selection %d didn't start with an independent keyframe", id)
		}
		return nil
	}
}
