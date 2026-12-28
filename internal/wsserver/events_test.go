package wsserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wsserver"
)

type eventStream struct {
	*bufio.Scanner
	resp *http.Response
}

func newEventStream(resp *http.Response) *eventStream {
	return &eventStream{bufio.NewScanner(resp.Body), resp}
}

// follow opens a Watch's event stream, past the host's answer.
func (r *remote) follow(t *testing.T, id *device.Identity) *eventStream {
	t.Helper()
	resp := r.send(t, httpCall{id: id, method: "events.open", path: "/events"})
	t.Cleanup(func() { resp.Body.Close() })
	s := newEventStream(resp)
	if m := s.next(t); m.Error != nil || string(m.ID) != `"1"` {
		t.Fatalf("opening answer = %+v", m)
	}
	return s
}

// next is the next message, empty lines skipped.
func (s *eventStream) next(t *testing.T) *jsonrpc.Message {
	t.Helper()
	for s.Scan() {
		if len(s.Bytes()) == 0 {
			continue
		}
		var m jsonrpc.Message
		if err := json.Unmarshal(s.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", s.Text(), err)
		}
		return &m
	}
	t.Fatalf("stream ended: %v", s.Err())
	return nil
}

func (s *eventStream) wantEnd(t *testing.T) {
	t.Helper()
	for s.Scan() {
		if len(s.Bytes()) > 0 {
			t.Fatalf("got %s, want the end", s.Text())
		}
	}
	if s.Err() != nil {
		t.Fatalf("still open: %v", s.Err())
	}
}

func (r *remote) wantGone(t *testing.T, id device.ID) {
	t.Helper()
	select {
	case got := <-r.gone:
		if got != id {
			t.Fatalf("%s disconnected, want %s", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host never saw it disconnect")
	}
}

func TestAWatchHearsItsChatsOverOneStream(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	s := r.follow(t, watch)
	if !r.srv.Online(watch.ID) {
		t.Fatal("not online while its stream is open")
	}
	for _, method := range []string{"projects.changed", "chats.changed", "host.battery", "chats.streaming"} {
		if err := r.pushes.Send(watch.ID, method, []byte("{\"text\":\"a\\nb\"}")); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"chats.changed", "chats.streaming"} {
		if m := s.next(t); m.Method != want || string(m.Params) != `{"text":"a\nb"}` {
			t.Fatalf("got %s %s, want %s", m.Method, m.Params, want)
		}
	}
	s.resp.Body.Close()
	r.wantGone(t, watch.ID)
	if err := r.pushes.Send(watch.ID, "chats.changed", []byte("{}")); err != emit.ErrNoRoute {
		t.Fatalf("send after it closed = %v", err)
	}
}

func TestAWatchHearsAnAssistantChange(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	s := r.follow(t, watch)
	for _, list := range []string{`{"assistants":[]}`, `{"assistants":[{"id":"skydive"}]}`} {
		if err := r.pushes.Send(watch.ID, "assistants.changed", []byte(list)); err != nil {
			t.Fatal(err)
		}
		if m := s.next(t); m.Method != "assistants.changed" || string(m.Params) != list {
			t.Fatalf("got %s %s, want %s", m.Method, m.Params, list)
		}
	}
}

func TestASlowWatchHoldsNoAssistantUp(t *testing.T) {
	wsserver.SlowWatchTakesAssistants(t, []byte("1"), []byte("2"), []byte("3"))
}

func TestANewerEventStreamTakesOver(t *testing.T) {
	r := newRemote(t)
	watch := r.pair(t)
	old, s := r.follow(t, watch), r.follow(t, watch)
	old.resp.Body.Close()
	if err := r.pushes.Send(watch.ID, "chats.changed", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	s.next(t)
	s.resp.Body.Close()
	r.wantGone(t, watch.ID)
	if len(r.gone) != 0 {
		t.Fatal("the older stream's end counted as a disconnect")
	}
}

func TestAnEventStreamIsRefused(t *testing.T) {
	r := newRemote(t)
	stranger, _ := device.Generate()
	watch := r.pair(t)
	wantCode(t, r.post(t, httpCall{id: stranger, method: "events.open", path: "/events"}), jsonrpc.CodeNotPaired)
	wantCode(t, r.post(t, httpCall{id: watch, method: "events.open", path: "/events", at: time.Now().Add(-time.Hour)}), jsonrpc.CodeUnavailable)
	wantCode(t, r.post(t, httpCall{id: watch, method: "chats.list", path: "/events"}), jsonrpc.CodeMethodNotFound)
	wantCode(t, r.post(t, httpCall{id: watch, method: "events.open"}), jsonrpc.CodeMethodNotFound)
	// A pairing code lets a stranger pair, never listen.
	if _, err := r.pairer.Begin("", ""); err != nil {
		t.Fatal(err)
	}
	wantCode(t, r.post(t, httpCall{id: stranger, method: "events.open", path: "/events"}), jsonrpc.CodeNotPaired)
	if m := r.post(t, httpCall{id: stranger, method: "pair.complete", path: "/events", params: `{"device_id":"` + string(stranger.ID) + `"}`}); m.Error == nil {
		t.Fatal("a pairing call opened events")
	}
}

// hostEnds is each way the host ends a Watch's long responses.
var hostEnds = map[string]func(*remote, *device.Identity) error{
	"revoked":     func(r *remote, id *device.Identity) error { return r.devices.Revoke(r.devices.Identity().ID, id.ID) },
	"key rotated": func(r *remote, _ *device.Identity) error { r.srv.CloseRemote(); return nil },
	"shut down": func(r *remote, _ *device.Identity) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return r.srv.Shutdown(ctx)
	},
}

func TestTheHostEndsAnEventStream(t *testing.T) {
	for name, end := range hostEnds {
		t.Run(name, func(t *testing.T) {
			r := newRemote(t)
			watch := r.pair(t)
			s := r.follow(t, watch)
			if err := end(r, watch); err != nil {
				t.Fatal(err)
			}
			s.wantEnd(t)
			r.wantGone(t, watch.ID)
		})
	}
}

func TestAQuietEventStreamStaysAlive(t *testing.T) {
	wsserver.ShortEventsPing(t, 10*time.Millisecond)
	r := newRemote(t)
	s := r.follow(t, r.pair(t))
	for range 3 {
		if !s.Scan() || len(s.Bytes()) != 0 {
			t.Fatalf("got %q %v, want an empty line", s.Text(), s.Err())
		}
	}
}
