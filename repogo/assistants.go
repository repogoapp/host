package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/assistants"
	assistantsrpc "github.com/repogoapp/host/internal/rpc/assistants"
)

func assistantsFlags(fs *flag.FlagSet) {
	fs.String("id", "", "the assistant, from the list")
	fs.Bool("muted", true, "mute: off (--muted=false) to unmute")
	fs.Bool("json", false, "print the method's result as JSON")
}

// assistantsCommand is the assistants.* methods: list, or get, start, stop
// or mute one, by --id or as the word after. unmute is mute --muted=false.
func assistantsCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	id := flagString(fs, "id")
	if id == "" && len(args) == 1 {
		id, args = args[0], nil
	}
	if len(args) > 0 {
		return fmt.Errorf("unexpected arguments: %v", args)
	}
	if sub == "list" {
		var res assistantsrpc.ListResult
		if err := call(ctx, "assistants.list", nil, &res); err != nil {
			return err
		}
		if flagBool(fs, "json") {
			return printJSON(res)
		}
		for _, a := range res.Assistants {
			fmt.Printf("%-10s %s\n", a.ID, describe(a))
		}
		return nil
	}
	var params any
	switch sub {
	case "get":
		params = assistantsrpc.GetParams{ID: id}
	case "start":
		params = assistantsrpc.StartParams{ID: id}
	case "stop":
		params = assistantsrpc.StopParams{ID: id}
	case "mute", "unmute":
		params = assistantsrpc.MuteParams{ID: id, Muted: sub == "mute" && flagBool(fs, "muted")}
		sub = "mute"
	default:
		return fmt.Errorf("unknown assistants command %q; use list, get, start, stop, mute or unmute", sub)
	}
	if id == "" {
		return fmt.Errorf("usage: repogo assistants %s <id>; repogo assistants lists them", sub)
	}
	var a assistants.Assistant
	// Changes wait for the app, up to the service's 10 s.
	if err := callWithin(ctx, 15*time.Second, "assistants."+sub, params, &a); err != nil {
		return err
	}
	if flagBool(fs, "json") {
		return printJSON(a)
	}
	fmt.Printf("%s is %s.\n", a.Name, describe(a))
	return nil
}

func describe(a assistants.Assistant) string {
	if a.State == assistants.Unavailable {
		return "unavailable: " + a.Problem
	}
	return strings.ReplaceAll(string(a.State), "_", " ")
}
