package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/micdriver"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/service"
)

// table is every command, in the order `repogo help` lists them.
func table() []command {
	return []command{
		{name: "", summary: "Install, start and show a pairing code (first run)", flags: withDirect(withPairHost(nil)), run: setup("")},
		{name: "pair", args: "[tailscale|lan]", summary: "Show a pairing code for another device; tailscale or lan pairs straight with this machine",
			details: pairDetails, flags: withPairHost(func(fs *flag.FlagSet) {
				// Development builds only: for App Review's machine (pair.reusable).
				if release.IsDev() {
					fs.String("reusable", "", "an invite many devices may join with, for days or hours (14d, 36h), or off")
				}
			}), run: runPair},
		{name: "network", args: "[<name> on|off]", summary: "Show how phones reach this host and what it sends out, or turn one on or off", details: networkDetails, run: networkCommand},
		{name: "status", args: "[--json]", summary: "Whether the host is running, its name and version", flags: func(fs *flag.FlagSet) {
			fs.Bool("json", false, "print the host's answer as JSON")
		}, run: statusCommand},

		{name: "start", args: "[--lan] [--tailscale=false]", summary: "Start the background host; the network flags are saved", gap: true, flags: withDirect(nil), run: setup("start")},
		{name: "stop", summary: "Stop the background host", run: runStop},
		{name: "restart", summary: "Restart the background host", run: runRestart},
		{name: "logs", summary: "Follow the host's logs", run: runLogs},
		{name: "update", args: "[--now]", summary: "Update to the latest version; --now stops running work first", flags: func(fs *flag.FlagSet) {
			fs.Bool("now", false, "stop running chats, terminals and actions before updating")
		}, run: runUpdate},

		{name: "devices", args: "[revoke <id> | revoke --all [--yes]]", summary: "List paired devices, or remove one or every one", gap: true, flags: func(fs *flag.FlagSet) {
			fs.Bool("all", false, "revoke: every paired device; pair again with repogo pair")
			fs.Bool("yes", false, "revoke --all: don't ask first")
		}, run: devicesCommand},
		{name: "host", args: "rename <name>", summary: "Rename this host for every device; \"\" for the machine's own name", run: hostCommand},
		{name: "call", args: "<method> < params.json", summary: "Run one host method, params on stdin, and print its result", run: callCommand},
		{name: "emit", args: "<event> [--device ID] < params.json", summary: "Send the host's clients one event, params on stdin, to try what a client does with it", hidden: true, flags: func(fs *flag.FlagSet) {
			fs.String("device", "", "the device to send it to (default: every device)")
		}, run: emitCommand},
		{name: "watch", args: "[--join 'method {params}'] [event…]", summary: "Print the events the host sends, one JSON object per line, until interrupted", hidden: true, flags: watchFlags, run: watchCommand},
		{name: "hosts", args: "[list] [--refresh] [--json]", summary: "List the other RepoGo hosts you reach over SSH", flags: func(fs *flag.FlagSet) {
			fs.Bool("refresh", false, "look again now rather than reuse a look under two minutes old")
			fs.Bool("json", false, "print the host's answer as JSON")
		}, run: hostsCommand},
		{name: "tunnels", args: "[close <slug>]", summary: "List open public tunnels, or close one", run: tunnelsCommand},
		{name: "plugins", args: "[new <name> [--title T] [--no-page]]", summary: "List plugins and any load errors, or start one from the starter", flags: func(fs *flag.FlagSet) {
			fs.String("title", "", "new: the name devices show; the name in words when unset")
			fs.Bool("no-page", false, "new: no page and no Plugins tab entry, for a plugin only agents call")
		}, run: pluginsCommand},
		{name: "urls", args: "[<plugin>]", summary: "List the plugin methods that answer plain HTTP and their URLs", run: urlsCommand},
		{name: "keys", args: "[<plugin> [--new | --delete]]", summary: "Show a plugin's key for its HTTP methods, making it if needed", flags: func(fs *flag.FlagSet) {
			fs.Bool("new", false, "replace the plugin's key; the old one stops working")
			fs.Bool("delete", false, "remove the plugin's key; its methods that take one answer no one")
		}, run: keysCommand},
		{name: "tls", args: "[rotate [--yes]]", summary: "Show the TLS key phones pin, or make a new one", flags: withYes, run: tlsCommand},
		{name: "keep-awake", args: "[status|enable|disable]", summary: "Keep a Mac awake with its lid closed", run: keepAwakeCommand},
		{name: "permissions", summary: "Show the macOS permissions RepoGo uses, and ask for any that are off",
			run: permissionsCommand},
		{name: "voice", args: "[on|off]", summary: "Make a phone's mic in Remote Desktop this Mac's default input, for voice apps",
			flags: voiceFlags, run: voiceCommand},
		{name: "assistants", args: "[list | get|start|stop <id>] [--json]", summary: "List voice assistants like Skydive and what they're doing; start or stop one",
			flags: assistantsFlags, run: assistantsCommand},
		{name: "screens", args: "<command> [--screen ID]", summary: "Drive a simulator or emulator: read its screen, tap, type, fold, screenshot, record",
			details: screensCommands, flags: screensFlags, run: screensCommand},

		{name: "install", args: "[--lan] [--tailscale=false]", summary: "Reinstall the background service and start it", gap: true, flags: withDirect(nil), run: setup("install")},
		{name: "uninstall", args: "[--yes]", summary: "Remove the service and agent hooks; keeps ~/.repogo", flags: withYes, run: runUninstall},
		{name: "serve", args: "[--port N] [--relay host:port] [--lan] [-v]", summary: "Run in the foreground (development); flags last this run only", flags: serveFlags, run: runServe},
		{name: "version", summary: "Print the version", flags: func(fs *flag.FlagSet) {
			fs.Bool("host", false, "print the environment version inside the desktop app")
		}, run: func(_ context.Context, fs *flag.FlagSet, args []string) error {
			if err := noArgs("version", args); err != nil {
				return err
			}
			if flagBool(fs, "host") {
				fmt.Println(release.HostVersion())
			} else {
				fmt.Println(release.Version)
			}
			return nil
		}},
		{name: "switch-environment", hidden: true, run: switchCommand},
		{name: "help", args: "[command]", summary: "This list, or one command's flags", run: runHelp},
		{name: "simcap", args: "<udid> [universal] [input]", summary: "Stream a booted iOS simulator's screen, or play its input (run by the host for live views)",
			hidden: true, run: simcapCommand},
		{name: "screencap", summary: "Stream this Mac's screen from Screen Sharing (run by the host for a live view)",
			hidden: true, run: func(ctx context.Context, _ *flag.FlagSet, _ []string) error {
				return capture.RunScreen(ctx, os.Stdout, os.Stdin)
			}},
		{name: "audiocap", args: "[mute] [excluded PIDs as JSON]", summary: "Stream this Mac's sound as AAC (run by the host for a live view's sound)",
			hidden: true, run: func(ctx context.Context, _ *flag.FlagSet, args []string) error {
				mute := len(args) > 0 && args[0] == "mute"
				exclude := "[]"
				if len(args) > 1 {
					exclude = args[1]
				}
				return capture.RunAudio(os.Stdin, os.Stdout, mute, exclude)
			}},
		{name: "miccap", args: "<device id> <name>", summary: "Make a phone's microphone an input on this Mac (run by the host for a live view)",
			hidden: true, run: func(ctx context.Context, _ *flag.FlagSet, args []string) error {
				if len(args) != 2 {
					return fmt.Errorf("usage: repogo miccap <device id> <name>")
				}
				return capture.RunMic(os.Stdin, os.Stdout, args[0], args[1], capture.RepoGoMicFeedUID)
			}},
		{name: "androidcap", args: "<console port> [share=<service>/<token>]", summary: "Stream a running Android emulator's screen (run by the host for a live view)",
			hidden: true, run: func(ctx context.Context, _ *flag.FlagSet, args []string) error {
				usage := fmt.Errorf("usage: repogo androidcap <console port> [share=<service>/<token>]")
				if len(args) < 1 || len(args) > 2 {
					return usage
				}
				port, err := strconv.Atoi(args[0])
				if err != nil {
					return usage
				}
				var share string
				if len(args) == 2 {
					to, sharing := strings.CutPrefix(args[1], "share=")
					if !sharing {
						return usage
					}
					share = to
				}
				return capture.RunAndroid(ctx, port, share, os.Stdout, os.Stdin)
			}},
	}
}

// simcapCommand is the child process the host starts for each live view of
// an iOS simulator, H.264 on stdout, and the one, with input, that plays
// every view's and agent's touches and keys from stdin.
func simcapCommand(_ context.Context, _ *flag.FlagSet, args []string) error {
	usage := fmt.Errorf("usage: repogo simcap <udid> [universal] [input] [share=<service>/<token>]")
	if len(args) < 1 || len(args) > 4 {
		return usage
	}
	var universal, input bool
	var share string
	for _, a := range args[1:] {
		to, sharing := strings.CutPrefix(a, "share=")
		switch {
		case a == "universal":
			universal = true
		case a == "input":
			input = true
		case sharing:
			share = to
		default:
			return usage
		}
	}
	dir, err := screens.DeveloperDir()
	if err != nil {
		return err
	}
	if input {
		return capture.RunInput(dir, args[0], universal, os.Stdout, os.Stdin)
	}
	return capture.Run(dir, args[0], universal, share, os.Stdout, os.Stdin)
}

func withYes(fs *flag.FlagSet) { fs.Bool("yes", false, "don't ask first") }

func withPairHost(more func(*flag.FlagSet)) func(*flag.FlagSet) {
	return func(fs *flag.FlagSet) {
		fs.String("pair-host", defaultPairHost, "pairing link origin")
		if more != nil {
			more(fs)
		}
	}
}

// withDirect adds --lan and --tailscale, which are saved, so the background
// host keeps them across restarts.
func withDirect(more func(*flag.FlagSet)) func(*flag.FlagSet) {
	return func(fs *flag.FlagSet) {
		fs.Bool("lan", false, "also serve phones on this machine's local network (--lan=false turns it off)")
		fs.Bool("tailscale", true, "serve phones on this machine's Tailscale address (--tailscale=false turns it off)")
		if more != nil {
			more(fs)
		}
	}
}

func flagString(fs *flag.FlagSet, name string) string { return fs.Lookup(name).Value.String() }
func flagBool(fs *flag.FlagSet, name string) bool {
	return fs.Lookup(name) != nil && fs.Lookup(name).Value.String() == "true"
}

// setFlags is which flags the command line named, not just their values.
func setFlags(fs *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

func runHelp(_ context.Context, _ *flag.FlagSet, args []string) error {
	if len(args) == 0 {
		printHelp(os.Stdout)
		return nil
	}
	c, ok := find(args[0])
	if !ok || len(args) > 1 {
		return fmt.Errorf("no command %q; run repogo help", strings.Join(args, " "))
	}
	printCommand(os.Stdout, c)
	return nil
}

// setup installs the service when it isn't running this binary, starts it,
// then answers as the command does: bare and install show the status, or a
// pairing code when nothing is paired; start says it is running.
func setup(name string) func(context.Context, *flag.FlagSet, []string) error {
	return func(ctx context.Context, fs *flag.FlagSet, args []string) error {
		if err := noArgs(name, args); err != nil {
			return err
		}
		err := changeService(ctx, name == "install" || name == "" && os.Getenv("REPOGO_INSTALLER") == "1", func() error {
			flagged := networkFlags(fs)
			// Before the start, so a first one never serves what was turned off.
			if err := saveDirect(flagged[hostoptions.KeyLAN], flagged[hostoptions.KeyTailscale]); err != nil {
				return err
			}
			if err := installAndStart(ctx, name == "install"); err != nil {
				return err
			}
			for _, key := range directFlags {
				if on := flagged[key]; on != nil {
					if err := setOption(ctx, key, *on); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if errors.Is(err, service.ErrDesktopApp) && name == "" && len(setFlags(fs)) == 0 {
			return printStatus(ctx)
		}
		if err != nil {
			return err
		}
		if name == "start" {
			noteOlderHost(ctx)
			fmt.Println("Host is running in the background.")
			return nil
		}
		if err := pairOrStatus(ctx, false, "", pairHostOf(fs)); err != nil {
			return err
		}
		// Hosts paired before RepoGo Mic was asked about it here, once.
		offerVoice(ctx)
		offerPermissions(ctx)
		return nil
	}
}

func pairHostOf(fs *flag.FlagSet) string {
	if fs.Lookup("pair-host") == nil {
		return defaultPairHost
	}
	return flagString(fs, "pair-host")
}

// directFlags are the options withDirect also takes as flags.
var directFlags = []string{hostoptions.KeyLAN, hostoptions.KeyTailscale}

// networkFlags is --lan and --tailscale, by option, where the command line
// named them.
func networkFlags(fs *flag.FlagSet) map[string]*bool {
	named := map[string]*bool{}
	set := setFlags(fs)
	for _, key := range directFlags {
		if set[key] {
			on := flagBool(fs, key)
			named[key] = &on
		}
	}
	return named
}

// installAndStart installs the service when it doesn't run this binary (or
// always, for install), puts repogo on PATH, and starts it.
func installAndStart(ctx context.Context, reinstall bool) error {
	s, err := service.New()
	if err != nil {
		return err
	}
	installed, err := s.Installed()
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	current, err := s.Runs(binary)
	if err != nil {
		return err
	}
	if !current || reinstall {
		if installed {
			if err := s.Stop(ctx); err != nil {
				return err
			}
		}
		if err := s.Install(ctx, binary); err != nil {
			return err
		}
		if err := service.Linger(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	// Every setup, so a host installed before the link gets one too.
	linkOnPath(os.Stdout)
	if err := s.Start(ctx); err != nil {
		return err
	}
	if err := waitReady(ctx, ""); err != nil {
		return fmt.Errorf("%w; run repogo logs", err)
	}
	return nil
}

func runPair(ctx context.Context, fs *flag.FlagSet, args []string) error {
	via := ""
	if len(args) > 0 {
		via = args[0]
	}
	if len(args) > 1 || !slices.Contains([]string{"", hostoptions.KeyTailscale, hostoptions.KeyLAN}, via) {
		return fmt.Errorf("usage: repogo pair [tailscale|lan]")
	}
	// Release builds don't define --reusable (see table).
	if f := fs.Lookup("reusable"); f != nil && f.Value.String() != "" {
		return pairReusable(ctx, f.Value.String(), pairHostOf(fs))
	}
	// Not running yet: set it up first, as a bare repogo does.
	if err := call(ctx, "host.status", nil, nil); err != nil {
		if err := changeService(ctx, false, func() error { return installAndStart(ctx, false) }); err != nil {
			return err
		}
	}
	return pairOrStatus(ctx, true, via, pairHostOf(fs))
}

func runStop(ctx context.Context, _ *flag.FlagSet, args []string) error {
	if err := noArgs("stop", args); err != nil {
		return err
	}
	s, err := service.New()
	if err != nil {
		return err
	}
	if err := changeService(ctx, false, func() error { return s.Stop(ctx) }); err != nil {
		return err
	}
	fmt.Println("Host stopped. Phones can't reach it until repogo start.")
	return nil
}

func runRestart(ctx context.Context, _ *flag.FlagSet, args []string) error {
	if err := noArgs("restart", args); err != nil {
		return err
	}
	s, err := service.New()
	if err != nil {
		return err
	}
	if err := changeService(ctx, false, func() error { return s.Restart(ctx) }); err != nil {
		return err
	}
	if err := waitReady(ctx, ""); err != nil {
		return fmt.Errorf("%w; run repogo logs", err)
	}
	fmt.Println("Host restarted.")
	return nil
}

func runLogs(_ context.Context, _ *flag.FlagSet, args []string) error {
	if err := noArgs("logs", args); err != nil {
		return err
	}
	s, err := service.New()
	if err != nil {
		return err
	}
	return s.Logs()
}

func runUpdate(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if err := noArgs("update", args); err != nil {
		return err
	}
	if err := update(ctx, flagBool(fs, "now")); err != nil {
		return err
	}
	offerVoice(ctx)
	offerPermissions(ctx)
	return nil
}

func runUninstall(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if err := noArgs("uninstall", args); err != nil {
		return err
	}
	if err := confirm("Remove the background service and agent hooks? Pairings and chats stay in ~/.repogo.", flagBool(fs, "yes")); err != nil {
		return err
	}
	s, err := service.New()
	if err != nil {
		return err
	}
	// Inside RepoGo.app the app owns the login item: the hooks still go.
	inApp := false
	if err := changeService(ctx, false, func() error { return s.Uninstall(ctx) }); errors.Is(err, service.ErrDesktopApp) {
		inApp = true
	} else if err != nil {
		return err
	}
	if err := removeHooks(); err != nil {
		return err
	}
	unlinkFromPath()
	if inApp {
		fmt.Println("Agent hooks removed. RepoGo runs the host itself: choose Stop Host on This Mac in its menu, or switch it off in Login Items. Pairings and chat data are kept in ~/.repogo.")
	} else {
		fmt.Println("Background service and agent hooks removed. Pairings and chat data are kept in ~/.repogo.")
	}
	if _, err := os.Stat(micdriver.Installed); err == nil {
		fmt.Println("The RepoGo Mic driver stays; remove it with repogo voice off.")
	}
	if !power.Enabled() {
		return nil
	}
	// Removing the rule needs sudo's password, so only with someone at the terminal.
	if !flagBool(fs, "yes") && stdin.terminal() {
		fmt.Println("Removing the lid-hold sudoers rule; this asks for your password.")
		if err := power.Disable(ctx, power.Terminal); err == nil {
			fmt.Println("Lid hold removed. The Mac sleeps when its lid closes.")
			return nil
		}
	}
	fmt.Println("The lid-hold sudoers rule stays; remove it with repogo keep-awake disable.")
	return nil
}
