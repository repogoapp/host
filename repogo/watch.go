package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/hostclient"
)

// joins is every --join: a method that puts this client in a room, with its
// params, as "chats.subscribe {...}".
type joins []string

func (j *joins) String() string     { return strings.Join(*j, "; ") }
func (j *joins) Set(v string) error { *j = append(*j, v); return nil }

func watchFlags(fs *flag.FlagSet) {
	fs.Var(&joins{}, "join", "a method to call first, with its params, to hear a room's events: 'chats.subscribe {\"chat_id\":\"…\"}'; repeatable")
}

// watched is one line of output: an event as the host sent it, or a --join's
// result, which carries the room's state as this client joined it.
type watched struct {
	At     int64           `json:"at"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// watchCommand prints the events the running host sends a client on this
// machine, one JSON object per line, until interrupted. Words name the events
// to keep: a whole name (chats.changed) or a family (chats).
func watchCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	conf, err := runningConf()
	if err != nil {
		return err
	}
	// A fresh identity each run: a watcher is no paired device, and the token
	// is its proof.
	id, err := device.Generate()
	if err != nil {
		return err
	}
	c, err := hostclient.Dial(ctx, hostclient.Config{
		URL:        fmt.Sprintf("ws://127.0.0.1:%d/ws", conf.Port),
		Identity:   id,
		Label:      "repogo watch",
		LocalToken: conf.Token,
		Unsigned:   true,
	})
	if err != nil {
		return notRunning("host is not reachable; run repogo start or repogo logs")
	}
	defer c.Close()

	out := json.NewEncoder(os.Stdout)
	for _, join := range *fs.Lookup("join").Value.(*joins) {
		method, params, _ := strings.Cut(strings.TrimSpace(join), " ")
		if params = strings.TrimSpace(params); params == "" {
			params = "{}"
		}
		if !json.Valid([]byte(params)) {
			return fmt.Errorf("--join %s: params aren't JSON", method)
		}
		var result json.RawMessage
		if err := c.Call(ctx, method, json.RawMessage(params), &result); err != nil {
			return fmt.Errorf("--join %s: %w", method, err)
		}
		if err := out.Encode(watched{At: time.Now().UnixMilli(), Method: method, Result: result}); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-c.Notifications:
			if !ok {
				return errors.New("the host closed the connection")
			}
			if !wanted(args, msg.Method) {
				continue
			}
			if err := out.Encode(watched{At: time.Now().UnixMilli(), Method: msg.Method, Params: msg.Params}); err != nil {
				return err
			}
		}
	}
}

// wanted reports whether an event is one the words name; no words is all.
func wanted(words []string, method string) bool {
	for _, w := range words {
		if method == w || strings.HasPrefix(method, w+".") {
			return true
		}
	}
	return len(words) == 0
}
