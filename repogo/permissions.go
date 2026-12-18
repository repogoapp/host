package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/permissions"
	rpchost "github.com/repogoapp/host/internal/rpc/host"
)

// What each permission is called and what it's for, as the terminal says.
var permissionNames = map[permissions.ID]struct{ name, use string }{
	permissions.IDAppControl:      {"App control", "Skydive, window controls and swipes in Remote Desktop"},
	permissions.IDScreenRecording: {"Screen Recording", "Skydive's replies on your phone"},
}

// waitForSwitch is how long the terminal waits for the user to turn a
// permission on in System Settings.
const waitForSwitch = 5 * time.Minute

// permissionsCommand lists the macOS permissions the host uses, and offers
// to ask for each one missing. The running host asks, so macOS grants it to
// RepoGo Host and not to the terminal.
func permissionsCommand(ctx context.Context, _ *flag.FlagSet, args []string) error {
	if err := noArgs("permissions", args); err != nil {
		return err
	}
	if runtime.GOOS != "darwin" {
		fmt.Println("Nothing to allow: only macOS asks for these.")
		return nil
	}
	list, err := hostPermissions(ctx)
	if err != nil {
		return err
	}
	for _, p := range list {
		n := permissionNames[p.ID]
		state := "off"
		if p.Granted {
			state = "on"
		}
		fmt.Printf("%-17s %-4s for %s\n", n.name, state, n.use)
	}
	for _, p := range list {
		if p.Granted || !stdin.terminal() {
			continue
		}
		n := permissionNames[p.ID]
		if err := confirm("\nAsk for "+n.name+" now, for "+n.use+"?", false); err != nil {
			if errors.Is(err, errDeclined) {
				continue
			}
			return err
		}
		if err := askPermission(ctx, p.ID); err != nil {
			return err
		}
	}
	return nil
}

// offerPermissions asks once, at the Mac after pairing, an update or a bare
// repogo, to allow app control: the one most of Remote Desktop's Mac
// features need. Screen Recording waits until Skydive is first used.
func offerPermissions(ctx context.Context) {
	// Over SSH nobody is at the Mac to answer macOS, and Settings would open there.
	if runtime.GOOS != "darwin" || !stdin.terminal() || os.Getenv("SSH_CONNECTION") != "" {
		return
	}
	asked, err := apphome.Path("permissions-offered")
	if err != nil {
		return
	}
	if _, err := os.Stat(asked); err == nil {
		return
	}
	list, err := hostPermissions(ctx)
	if err != nil {
		return
	}
	for _, p := range list {
		if p.ID != permissions.IDAppControl {
			continue
		}
		_ = apphome.WriteFile(asked, nil, 0o600)
		if p.Granted {
			return
		}
		if confirm("\nLet RepoGo control apps on this Mac, for Skydive, window controls and swipes in Remote Desktop?\n"+
			"macOS asks you to allow "+permissions.Owner()+" (later: repogo permissions).", false) != nil {
			// A no is an answer: a phone opening the screen doesn't ask again.
			permissions.MarkAsked(p.ID)
			return
		}
		if err := askPermission(ctx, p.ID); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
}

// askPermission has the host ask macOS and open System Settings, then waits
// for the user to turn it on.
func askPermission(ctx context.Context, id permissions.ID) error {
	if err := call(ctx, "host.permissions_ask", rpchost.PermissionsAskParams{ID: id}, nil); err != nil {
		return err
	}
	list, err := hostPermissions(ctx)
	if err != nil {
		return err
	}
	for _, p := range list {
		if p.ID == id {
			fmt.Println(p.Steps)
		}
	}
	fmt.Println("Waiting for the switch in System Settings… (Ctrl-C to stop)")
	deadline := time.Now().Add(waitForSwitch)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
		list, err := hostPermissions(ctx)
		if err != nil {
			continue
		}
		for _, p := range list {
			if p.ID == id && p.Granted {
				if strings.Contains(p.Steps, "restarts by itself") {
					fmt.Println(permissionNames[id].name + " is on. RepoGo restarts to use it once nothing is running.")
				} else {
					fmt.Println(permissionNames[id].name + " is on. Run repogo restart to use it.")
				}
				return nil
			}
		}
	}
	fmt.Println("Still off. Turn it on in System Settings whenever you like; repogo permissions shows where.")
	return nil
}

func hostPermissions(ctx context.Context) ([]permissions.Permission, error) {
	var result rpchost.PermissionsResult
	if err := callWithin(ctx, 15*time.Second, "host.permissions", nil, &result); err != nil {
		return nil, err
	}
	return result.Permissions, nil
}
