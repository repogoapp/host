package dev_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc/dev"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// local is a client on the host's machine, as the desktop app or the CLI is.
func local(t *testing.T, url string) (*hostclient.Client, device.ID) {
	t.Helper()
	id, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := hostclient.Dial(ctx, hostclient.Config{URL: url, Identity: id, LocalToken: testhost.Token, Unsigned: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, id.ID
}

func next(t *testing.T, c *hostclient.Client) *jsonrpc.Message {
	t.Helper()
	select {
	case msg := <-c.Notifications:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no event arrived")
		return nil
	}
}

// An event sent by hand reaches the device it names, or every attached one,
// with its params untouched; a name no producer declared, or a device with no
// socket, is refused.
func TestEmitEvent(t *testing.T) {
	h := testhost.New(t)
	addr, err := h.Listen()
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("ws://%s/ws", addr)
	sender, _ := local(t, url)
	watcher, watcherID := local(t, url)
	params := json.RawMessage(`{"chat_id":"c1","made_up":true}`)

	if err := sender.Call(t.Context(), "dev.emit_event", dev.EmitEventParams{
		Method: "chats.approval", Params: params, Device: string(watcherID),
	}, nil); err != nil {
		t.Fatal(err)
	}
	if msg := next(t, watcher); msg.Method != "chats.approval" || string(msg.Params) != string(params) {
		t.Fatalf("got %s %s", msg.Method, msg.Params)
	}

	if err := sender.Call(t.Context(), "dev.emit_event", dev.EmitEventParams{Method: "approvals.changed"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*hostclient.Client{sender, watcher} {
		if msg := next(t, c); msg.Method != "approvals.changed" || string(msg.Params) != "{}" {
			t.Fatalf("got %s %s", msg.Method, msg.Params)
		}
	}

	for name, tc := range map[string]struct {
		params dev.EmitEventParams
		code   int
	}{
		"unknown event": {dev.EmitEventParams{Method: "chats.nope"}, jsonrpc.CodeInvalidParams},
		"offline":       {dev.EmitEventParams{Method: "approvals.changed", Device: "gone"}, jsonrpc.CodeUnavailable},
	} {
		err := sender.Call(t.Context(), "dev.emit_event", tc.params, nil)
		if e, ok := err.(*jsonrpc.Error); !ok || e.Code != tc.code {
			t.Errorf("%s: got %v, want code %d", name, err, tc.code)
		}
	}
}

// A host with no relay has nothing to send an alert through, and says so.
func TestSendAlertNeedsARelay(t *testing.T) {
	h := testhost.New(t)
	addr, err := h.Listen()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := local(t, fmt.Sprintf("ws://%s/ws", addr))
	err = c.Call(t.Context(), "dev.send_alert", dev.SendAlertParams{Title: "Test"}, nil)
	if e, ok := err.(*jsonrpc.Error); !ok || e.Code != jsonrpc.CodeUnavailable {
		t.Fatalf("got %v, want unavailable", err)
	}
}

// An approval asked by hand is a real one: it is listed while it waits, and
// the call answers how a phone decided it.
func TestAskApprovalWaitsForTheAnswer(t *testing.T) {
	h := testhost.New(t)
	addr, err := h.Listen()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := local(t, fmt.Sprintf("ws://%s/ws", addr))
	got := make(chan approvals.Answer, 1)
	go func() {
		var res approvals.Answer
		if err := c.Call(t.Context(), "dev.ask_approval", dev.AskApprovalParams{
			Title: "Ring Ada?", Method: "phone.ring", Input: json.RawMessage(`{"who":"Ada"}`),
		}, &res); err != nil {
			t.Error(err)
		}
		got <- res
	}()

	testwait.For(t, "the approval to open", func() bool { return len(h.Config.Approvals.List("").Approvals) > 0 })
	open := h.Config.Approvals.List("").Approvals[0]
	if open.Title != "Ring Ada?" || open.Asker != "Test" || open.Method != "phone.ring" || string(open.Input) != `{"who":"Ada"}` {
		t.Fatalf("open approval %+v", open)
	}
	if _, err := h.Config.Approvals.Answer("phone", approvals.AnswerParams{ID: open.ID, Option: "allow"}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-got:
		if res.Decision != approvals.Allowed {
			t.Fatalf("decision %q, want allowed", res.Decision)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call never answered")
	}
}
