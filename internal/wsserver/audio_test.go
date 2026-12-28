package wsserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/wsserver"
)

// testStream is echoStream, or for a call the Mac's side of it: ready, a word
// for each switch turned on, then the mic played back until the call ends.
func testStream(ctx context.Context, c rpc.Caller, request []byte, send func([]byte) error, reply func(any) error, input <-chan []byte) error {
	var req screens.StreamRequest
	if json.Unmarshal(request, &req) != nil || !req.AudioOnly {
		return echoStream(ctx, c, request, send, reply, input)
	}
	if req.Screen != screens.DisplayID || len(req.Versions) == 0 {
		return errors.New("bad request")
	}
	reply(screens.StreamMessage{Type: "ready"})
	for {
		select {
		case <-ctx.Done():
			return nil
		case b, ok := <-input:
			if !ok {
				return nil
			}
			var in screens.StreamInput
			json.Unmarshal(b, &in)
			switch {
			case in.Sound != nil:
				reply(screens.StreamMessage{Type: "audio", Audio: &screens.StreamAudio{On: in.Sound.On}})
			case in.Mic != nil:
				reply(screens.StreamMessage{Type: "mic", Mic: &screens.StreamMic{On: in.Mic.On}})
			case in.MicAudio != nil && string(in.MicAudio.PCM) == "fail":
				return errors.New("the Mac went away")
			case in.MicAudio != nil:
				send(in.MicAudio.PCM)
			}
		}
	}
}

type audioCall struct {
	*eventStream
	key string
}

// call opens a Watch's call, past the Mac turning its sound and mic on.
func (r *remote) call(t *testing.T, id *device.Identity) *audioCall {
	t.Helper()
	c := r.open(t, id, `{"sound":true,"mic":true}`, "ready", "audio", "mic")
	if len(c.key) < 32 {
		t.Fatalf("key = %q", c.key)
	}
	return c
}

// open is audio.open with params, past the messages it says first.
func (r *remote) open(t *testing.T, id *device.Identity, params string, says ...string) *audioCall {
	t.Helper()
	resp := r.send(t, httpCall{id: id, method: "audio.open", path: "/audio", params: params})
	t.Cleanup(func() { resp.Body.Close() })
	c := &audioCall{eventStream: newEventStream(resp)}
	var opened wsserver.AudioOpened
	if m := c.next(t); m.Error != nil || json.Unmarshal(m.Result, &opened) != nil {
		t.Fatalf("opening answer = %+v", m)
	}
	c.key = opened.Key
	for _, want := range says {
		var got screens.StreamMessage
		if m := c.next(t); m.Method != "audio.message" || json.Unmarshal(m.Params, &got) != nil || got.Type != want {
			t.Fatalf("got %s %s, want %s", m.Method, m.Params, want)
		}
	}
	return c
}

// speak opens the mic's upload; what is written to it is heard on the Mac.
// The answer's status comes once it ends.
func (r *remote) speak(t *testing.T, key string) (*io.PipeWriter, <-chan int) {
	t.Helper()
	body, mic := io.Pipe()
	req, _ := http.NewRequest("PUT", strings.TrimSuffix(strings.Replace(r.url, "wss://", "https://", 1), "/ws")+"/audio", body)
	req.Header.Set(wsserver.AudioHeader, key)
	ended := make(chan int, 1)
	go func() {
		resp, err := r.client().Do(req)
		if err != nil {
			ended <- 0
			return
		}
		resp.Body.Close()
		ended <- resp.StatusCode
	}()
	t.Cleanup(func() { mic.Close() })
	return mic, ended
}

func (c *audioCall) wantFrame(t *testing.T, want string) {
	t.Helper()
	var got wsserver.AudioFrame
	if m := c.next(t); m.Method != "audio.frame" || json.Unmarshal(m.Params, &got) != nil || string(got.Frame) != want {
		t.Fatalf("got %s %q, want %q", m.Method, got.Frame, want)
	}
}

func wantStatus(t *testing.T, ended <-chan int, want int) {
	t.Helper()
	select {
	case got := <-ended:
		if got != want {
			t.Fatalf("the mic ended with %d, want %d", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the mic is still open")
	}
}

func TestAWatchTalksAndHearsOnACall(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	events := r.follow(t, watch)
	c := r.call(t, watch)
	mic, ended := r.speak(t, c.key)
	mic.Write([]byte("abcd"))
	c.wantFrame(t, "abcd")
	// Half a sample waits for its other half.
	mic.Write([]byte("efg"))
	c.wantFrame(t, "ef")
	mic.Write([]byte("h"))
	c.wantFrame(t, "gh")

	// The chats go on beside it.
	if err := r.pushes.Send(watch.ID, "chats.changed", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if m := events.next(t); m.Method != "chats.changed" {
		t.Fatalf("got %s", m.Method)
	}

	// Hanging up ends the mic and forgets its key.
	c.resp.Body.Close()
	wantStatus(t, ended, http.StatusOK)
	_, ended = r.speak(t, c.key)
	wantStatus(t, ended, http.StatusForbidden)
}

func TestAMicThatCameBackIsTheOneHeard(t *testing.T) {
	r := newRemote(t)
	c := r.call(t, r.pair(t))
	first, ended := r.speak(t, c.key)
	first.Write([]byte("ab"))
	c.wantFrame(t, "ab")
	second, _ := r.speak(t, c.key)
	second.Write([]byte("cd"))
	c.wantFrame(t, "cd")
	// The one it replaced is cut off at once, and nothing more of it is heard.
	wantStatus(t, ended, http.StatusOK)
	first.Write([]byte("xx"))
	second.Write([]byte("ef"))
	c.wantFrame(t, "ef")
}

func TestSoundAloneTakesNoMic(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	c := r.open(t, watch, `{"sound":true}`, "ready", "audio")
	if c.key != "" {
		t.Fatalf("got a mic's key, %q", c.key)
	}
	_, ended := r.speak(t, "")
	wantStatus(t, ended, http.StatusForbidden)
	// Talking too is another stream, and says nothing of the sound left out.
	mic := r.open(t, watch, `{"mic":true}`, "ready", "mic")
	c.wantEnd(t)
	voice, _ := r.speak(t, mic.key)
	voice.Write([]byte("ab"))
	mic.wantFrame(t, "ab")
}

func TestANewCallEndsTheOldOne(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	old := r.call(t, watch)
	c := r.call(t, watch)
	old.wantEnd(t)
	_, ended := r.speak(t, old.key)
	wantStatus(t, ended, http.StatusForbidden)
	mic, _ := r.speak(t, c.key)
	mic.Write([]byte("ab"))
	c.wantFrame(t, "ab")
	// Another device's call is its own.
	r.call(t, r.pair(t))
	mic.Write([]byte("cd"))
	c.wantFrame(t, "cd")
}

func TestTheMacSaysWhyACallEnded(t *testing.T) {
	r := newRemote(t)
	c := r.call(t, r.pair(t))
	mic, ended := r.speak(t, c.key)
	mic.Write([]byte("fail"))
	var got screens.StreamMessage
	if m := c.next(t); json.Unmarshal(m.Params, &got) != nil || got.Failed == nil || got.Failed.Error != "the Mac went away" {
		t.Fatalf("got %s", m.Params)
	}
	c.wantEnd(t)
	wantStatus(t, ended, http.StatusOK)
}

func TestACallIsRefused(t *testing.T) {
	r := newRemote(t)
	stranger, _ := device.Generate()
	watch := r.pair(t)
	wantCode(t, r.post(t, httpCall{id: stranger, method: "audio.open", path: "/audio"}), jsonrpc.CodeNotPaired)
	for _, params := range []string{`{}`, `{"sound":false,"mic":false}`, `{"sound":"yes"}`} {
		wantCode(t, r.post(t, httpCall{id: watch, method: "audio.open", path: "/audio", params: params}), jsonrpc.CodeInvalidParams)
	}
	wantCode(t, r.post(t, httpCall{id: watch, method: "events.open", path: "/audio"}), jsonrpc.CodeMethodNotFound)
	wantCode(t, r.post(t, httpCall{id: watch, method: "audio.open", path: "/events"}), jsonrpc.CodeMethodNotFound)
	for _, key := range []string{"", "nope"} {
		_, ended := r.speak(t, key)
		wantStatus(t, ended, http.StatusForbidden)
	}
}

func TestTheHostEndsACall(t *testing.T) {
	for name, end := range hostEnds {
		t.Run(name, func(t *testing.T) {
			r := newRemote(t)
			watch := r.pair(t)
			c := r.call(t, watch)
			mic, ended := r.speak(t, c.key)
			mic.Write([]byte("ab"))
			c.wantFrame(t, "ab")
			if err := end(r, watch); err != nil {
				t.Fatal(err)
			}
			c.wantEnd(t)
			wantStatus(t, ended, http.StatusOK)
		})
	}
}
