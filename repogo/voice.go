package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/micdriver"
)

func voiceFlags(fs *flag.FlagSet) {
	fs.Bool("on", false, "install RepoGo Mic (asks for your password)")
	fs.Bool("off", false, "remove RepoGo Mic and put the default input back (asks for your password)")
}

// voiceCommand installs, removes or reports RepoGo Mic, the driver that
// makes a phone's mic in Remote Desktop this Mac's default input. On and off
// are flags or words: repogo voice --on, repogo voice on.
func voiceCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	sub := "status"
	if flagBool(fs, "on") {
		sub = "on"
	}
	if flagBool(fs, "off") {
		sub = "off"
	}
	if len(args) > 0 {
		sub = args[0]
	}
	if len(args) > 1 {
		return fmt.Errorf("unexpected arguments: %v", args[1:])
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("the phone as this computer's default mic needs a Mac")
	}
	switch sub {
	case "status":
		printVoiceStatus(micdriver.Read())
		return nil
	case "on":
		fmt.Println("Installing RepoGo Mic. Sound on this Mac, calls and recordings included, stops briefly\n" +
			"while Core Audio restarts; if a phone's mic is on in Remote Desktop, turn it off and on again after.")
		if err := micdriver.Install(ctx, micdriver.Terminal); err != nil {
			return err
		}
		fmt.Println("RepoGo Mic is installed. When you turn on the mic in Remote Desktop, it becomes this\n" +
			"Mac's default input, so voice apps hear your phone; turning it off puts your input back.")
		return nil
	case "off":
		fmt.Println("Removing RepoGo Mic. Sound on this Mac stops briefly while Core Audio restarts.")
		leftDefault, err := micdriver.Remove(ctx)
		if leftDefault != nil {
			fmt.Fprintln(os.Stderr, "Couldn't change the default input back:", leftDefault)
		}
		if err != nil {
			return err
		}
		fmt.Println("RepoGo Mic removed. The phone's mic still works in apps that let you pick an input.")
		return nil
	default:
		return fmt.Errorf("unknown voice command %q; use on, off, or nothing for the status", sub)
	}
}

func printVoiceStatus(s micdriver.Status) {
	switch s.State() {
	case micdriver.StateUnbundled, micdriver.StateNotInstalled:
		fmt.Println("RepoGo Mic isn't installed. Run repogo voice on to let your phone's mic be this\n" +
			"Mac's default input while Remote Desktop's mic is on.")
	case micdriver.StateRestart:
		fmt.Println("RepoGo Mic is installed but not loaded; restart the Mac to finish.")
	case micdriver.StateUpdate:
		fmt.Println("This host has a newer RepoGo Mic; run repogo voice on to update it.")
	default:
		fmt.Println("RepoGo Mic is installed and ready.")
	}
}

// offerVoice asks once whether to install RepoGo Mic, after a phone pairs,
// an update or a bare repogo: only on a Mac, at a terminal, with the driver
// bundled and not installed. Asking is remembered, so it's never asked twice.
func offerVoice(ctx context.Context) {
	if runtime.GOOS != "darwin" || !stdin.terminal() {
		return
	}
	asked, err := apphome.Path("voice-offered")
	if err != nil {
		return
	}
	if _, err := os.Stat(asked); err == nil {
		return
	}
	if s := micdriver.Read(); s.Present || s.Bundled == "" {
		return
	}
	_ = apphome.WriteFile(asked, nil, 0o600)
	if confirm("\nLet your phone's mic be this Mac's default input in Remote Desktop, for voice apps?\n"+
		"It installs RepoGo Mic and asks for your password (later: repogo voice on).", false) != nil {
		return
	}
	if err := micdriver.Install(ctx, micdriver.Terminal); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	fmt.Println("RepoGo Mic is installed.")
}
