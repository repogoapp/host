package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/repogoapp/host/internal/rpc/dev"
)

// callTimeout covers the longest a method waits by design: chats.wait's 5 minutes.
const callTimeout = 6 * time.Minute

// callCommand runs one host method with params read from stdin and prints its
// result as JSON. Generic, so it's how another host runs this one's tools over
// SSH (hosts.call) and how a person calls any method by hand.
func callCommand(ctx context.Context, _ *flag.FlagSet, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: repogo call <method> < params.json")
	}
	params, err := stdinJSON()
	if err != nil {
		return err
	}
	var out json.RawMessage
	if err := callWithin(ctx, callTimeout, args[0], params, &out); err != nil {
		return err
	}
	return printJSON(out)
}

// stdinJSON is the JSON piped in, or {} when nothing is.
func stdinJSON() (json.RawMessage, error) {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice != 0 {
		return json.RawMessage("{}"), nil
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		return nil, err
	}
	if len(in) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(in) {
		return nil, fmt.Errorf("params on stdin aren't JSON")
	}
	return in, nil
}

// emitCommand sends the running host's clients one event with the params on
// stdin, exactly as given, to try what a client does with it.
func emitCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: repogo emit <event> [--device ID] < params.json")
	}
	params, err := stdinJSON()
	if err != nil {
		return err
	}
	return call(ctx, "dev.emit_event", dev.EmitEventParams{
		Method: args[0], Params: params, Device: flagString(fs, "device"),
	}, nil)
}
