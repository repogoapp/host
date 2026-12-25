package ports

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
)

// Port is one TCP socket listening on this machine, tagged with its owning
// process and, when portless is serving it, its `.localhost` name.
type Port struct {
	Port     int    `json:"port"`
	Command  string `json:"command"`
	Cwd      string `json:"cwd"`
	Portless string `json:"portless"`
}

// listener is one socket as the platform reports it; the pid stays here.
type listener struct {
	port    int
	pid     int
	command string
	cwd     string
}

// ListPorts enumerates listening sockets (see ports_*.go) that answer a web
// request (see probe.go), filtered to servers started inside dir when given.
// Servers whose working folder is the home folder itself are left out: those
// are installed tools and apps started from a bare terminal, not a project's
// dev server. Failure yields an empty list.
func ListPorts(ctx context.Context, dir string) []Port {
	others := askable(listPlatformPorts(ctx), os.Getpid())
	home, _ := os.UserHomeDir()
	return ports(others, webProbes.web(ctx, others), portlessRoutes(), dir, home)
}

// askable is the listeners a web request may go to: none of the host's own,
// nor any on a port the emulator has too, since a check dials the port alone.
func askable(all []listener, self int) []listener {
	emulators := map[int]bool{}
	for _, l := range all {
		if emulatorTool(l.command) {
			emulators[l.port] = true
		}
	}
	return slices.DeleteFunc(all, func(l listener) bool { return l.pid == self || emulators[l.port] })
}

// emulatorTool is whether command is the Android emulator or its network
// simulator, whose ports must never be sent a web request: the emulator reads
// one as a debugger's message gigabytes long, and its modem spins for good.
func emulatorTool(command string) bool {
	return strings.HasPrefix(command, "qemu-system") || strings.HasPrefix(command, "netsimd")
}

// ports keeps the listeners that serve pages, minus those running in home
// itself, and those under dir when given.
func ports(listeners []listener, web map[probeKey]bool, routes map[int]string, dir, home string) []Port {
	kept := make([]Port, 0, len(listeners))
	for _, l := range listeners {
		if !web[probeKey{l.pid, l.port}] || (dir != "" && !files.Within(dir, l.cwd)) {
			continue
		}
		if home != "" && filepath.Clean(l.cwd) == filepath.Clean(home) {
			continue
		}
		kept = append(kept, Port{Port: l.port, Command: l.command, Cwd: l.cwd, Portless: routes[l.port]})
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Port < kept[j].Port })
	return kept
}

// DevServers is ListPorts with only the servers worth opening, by the rule
// clients apply to ports.list.
func DevServers(ctx context.Context, dir string) []Port {
	return slices.DeleteFunc(ListPorts(ctx, dir), func(p Port) bool { return !devServer(p) })
}

// notServers are in the commands of tunnels and proxies, which run from a
// project but serve nothing of its own, and of an app's debugger.
var notServers = regexp.MustCompile(`cloudflared|tailscaled|ngrok|cursorsandbox|remote-debugging-port|\belectron\b`)

// devServer is a server with a name of its own, or one run from a real folder
// below the ports the system hands out for a while.
func devServer(p Port) bool {
	if p.Portless != "" {
		return true
	}
	cwd := strings.TrimSpace(p.Cwd)
	return cwd != "" && cwd != "/" && p.Port < 49152 && !notServers.MatchString(strings.ToLower(p.Command))
}

// ErrSelf refuses the host's own listener: a phone clearing a stuck dev
// server must not be able to take its own connection down.
var ErrSelf = errkind.New(errkind.Invalid, "ports: that port is the host's own")

// KillPort signals every listener on port, resolved now because a caller's scan
// may be stale, and counts the signals the OS accepted: none when nothing was
// listening or every listener refused. IPv4 and IPv6 rows are separate listeners.
func KillPort(ctx context.Context, port int, force bool) (int, error) {
	if port <= 0 {
		return 0, nil
	}
	killed := 0
	for _, l := range listPlatformPorts(ctx) {
		if l.port != port || l.pid <= 0 {
			continue
		}
		if l.pid == os.Getpid() {
			return 0, ErrSelf
		}
		if signalProcess(l.pid, force) == nil {
			killed++
		}
	}
	return killed, nil
}

// signalProcess asks a pid to stop, through os.Process rather than
// syscall.Kill, which Windows lacks. Windows has no graceful terminate for an
// unrelated process, so SIGTERM fails there and the fallback terminates.
func signalProcess(pid int, force bool) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if force {
		return process.Kill()
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		return process.Kill()
	}
	return nil
}

// portlessRoutes reads portless's live `{hostname, port}` table from
// `$PORTLESS_STATE_DIR/routes.json` (default `~/.portless`). A name holds only
// while portless serves the port; a missing file yields an empty map.
func portlessRoutes() map[int]string {
	dir := os.Getenv("PORTLESS_STATE_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(home, ".portless")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "routes.json"))
	if err != nil {
		return nil
	}
	var entries []struct {
		Hostname string `json:"hostname"`
		Port     int    `json:"port"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	out := make(map[int]string, len(entries))
	for _, entry := range entries {
		if entry.Hostname != "" && entry.Port > 0 {
			out[entry.Port] = entry.Hostname
		}
	}
	return out
}
