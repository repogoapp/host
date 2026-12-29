package wsserver_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// gatedConn is a phone's connection whose host writes can be made to wait, as
// they do once a phone stops reading and every buffer on the way is full.
type gatedConn struct {
	net.Conn
	armed   atomic.Bool
	entered chan struct{} // closed when a write starts waiting
	release chan struct{} // closed to let writes through again
	closed  chan struct{}

	enter, free, shut sync.Once
}

func (c *gatedConn) Write(b []byte) (int, error) {
	if c.armed.Load() {
		c.enter.Do(func() { close(c.entered) })
		select {
		case <-c.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(b)
}

func (c *gatedConn) Close() error {
	c.shut.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *gatedConn) open() { c.free.Do(func() { close(c.release) }) }

// gatedListener hands each connection it accepts to the test as a gatedConn.
type gatedListener struct {
	net.Listener
	accepted chan *gatedConn
}

func (l *gatedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	gated := &gatedConn{Conn: conn, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	l.accepted <- gated
	return gated, nil
}

// turnFeeds is a TurnStream whose turns the test feeds by id.
type turnFeeds map[string]chan agent.Event

func (f turnFeeds) Subscribe(turnID string) (<-chan agent.Event, func(), error) {
	events, ok := f[turnID]
	if !ok {
		return nil, nil, errors.New("no such turn")
	}
	return events, func() {}, nil
}

type noSubagents struct{}

func (noSubagents) SyncChildren(session.Meta) ([]string, error) { return nil, nil }

// liveChats is a chat manager that pushes over r's sockets.
func liveChats(t *testing.T, r *remote, turns chatlive.TurnStream) (*chatlive.Manager, *emit.Emitter) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	log := slog.New(slog.DiscardHandler)
	emitter := emit.New(r.pushes, func() []device.ID { return nil }, log)
	return chatlive.New(t.Context(), chatlive.Deps{
		Sessions: session.NewStore(), Store: db, Emit: emitter, Turns: turns, Log: log,
		Attention: func(chatlive.Attention) {}, Wire: chatwire.New(nil), Children: noSubagents{},
		Client: func(device.ID) device.Client { return device.Client{Platform: "ios"} },
	}), emitter
}

// streamedText waits for a push of chatID's text that contains want.
func streamedText(c *hostclient.Client, chatID, want string, within time.Duration) bool {
	deadline := time.After(within)
	for {
		select {
		case msg, ok := <-c.Notifications:
			if !ok {
				return false
			}
			var push struct {
				ChatID string `json:"chat_id"`
				Text   string `json:"text"`
			}
			if msg.Method == "chats.streaming" && json.Unmarshal(msg.Params, &push) == nil &&
				push.ChatID == chatID && strings.Contains(push.Text, want) {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// A phone that stopped taking data holds up its own pushes, never the text of
// a chat another device is watching.
func TestBlockedPhoneDoesNotDelayAnotherChat(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lis := &gatedListener{Listener: inner, accepted: make(chan *gatedConn, 4)}
	r := newRemoteOn(t, func(*device.Identity) net.Listener { return lis })
	r.url = "wss://" + inner.Addr().String() + "/ws"

	slowID, healthyID := r.pair(t), r.pair(t)
	slow, err := r.dial(t, slowID, r.pin)
	if err != nil {
		t.Fatal(err)
	}
	gate := <-lis.accepted
	t.Cleanup(gate.open)
	healthy, err := r.dial(t, healthyID, r.pin)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*hostclient.Client{slow, healthy} {
		if err := call(t, c, "devices.list", nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	turns := turnFeeds{"slow-turn": make(chan agent.Event, 4), "healthy-turn": make(chan agent.Event, 4)}
	chats, rooms := liveChats(t, r, turns)
	rooms.Join(slowID.ID, "chat:claude:slow")
	rooms.Join(healthyID.ID, "chat:claude:healthy")

	// Block inside a large message, past the size at which the host splits it.
	large := strings.Repeat("stream ", 16<<10)
	gate.armed.Store(true)
	turns["slow-turn"] <- agent.Event{Kind: agent.EventText, Text: large, At: 1}
	slowStarted := make(chan struct{})
	go func() {
		chats.StreamTurn("claude:slow", "slow-turn", "", nil)
		close(slowStarted)
	}()
	select {
	case <-gate.entered:
	case <-slowStarted:
		t.Fatal("the slow push returned without reaching the gated socket")
	case <-time.After(testwait.Timeout):
		t.Fatal("the host never wrote to the slow phone")
	}

	turns["healthy-turn"] <- agent.Event{Kind: agent.EventTurnStarted, At: 1}
	turns["healthy-turn"] <- agent.Event{Kind: agent.EventText, Text: "hello", At: 2}
	healthyStarted := make(chan struct{})
	start := time.Now()
	go func() {
		chats.StreamTurn("claude:healthy", "healthy-turn", "", nil)
		close(healthyStarted)
	}()
	if !streamedText(healthy, "claude:healthy", "hello", time.Second) {
		t.Error("a blocked phone held up the text of a chat another device watches")
	} else {
		t.Logf("other chat received text in %v with the slow write blocked", time.Since(start))
	}
	// The healthy phone's socket itself was never the problem.
	if err := call(t, healthy, "devices.list", nil, nil); err != nil {
		t.Errorf("the healthy phone's calls: %v", err)
	}

	gate.open()
	if !streamedText(slow, "claude:slow", large, testwait.Timeout) {
		t.Error("the slow phone lost its text")
	}
	for name, started := range map[string]chan struct{}{"slow": slowStarted, "healthy": healthyStarted} {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("the %s chat's turn never started once the phone read again", name)
		}
	}
}
