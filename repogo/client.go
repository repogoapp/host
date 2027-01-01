package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/rpc/devices"
	"github.com/repogoapp/host/internal/rpc/pairing"
)

func call(ctx context.Context, method string, params, out any) error {
	return callWithin(ctx, 8*time.Second, method, params, out)
}

// runningConf is the running host's port and token, as it wrote them at start.
func runningConf() (localConf, error) {
	var conf localConf
	path, err := confPath()
	if err != nil {
		return conf, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return conf, notRunning("host is not running; run repogo start")
	}
	return conf, json.Unmarshal(data, &conf)
}

func callWithin(ctx context.Context, timeout time.Duration, method string, params, out any) error {
	conf, err := runningConf()
	if err != nil {
		return err
	}
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/v1/rpc/%s", conf.Port, strings.ReplaceAll(method, ".", "/")), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+conf.Token)
	req.Header.Set("Content-Type", "application/json")
	// Local authentication must never follow an HTTP redirect.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return notRunning("host is not reachable; run repogo start or repogo logs")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&failure); err != nil {
			return fmt.Errorf("host: %s", resp.Status)
		}
		return fmt.Errorf("host: %s", failure.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

func waitReady(ctx context.Context, version string) error {
	return waitReadyWithin(ctx, version, 30*time.Second)
}

// waitReadyWithin waits up to within for the host to answer, on version when
// one is named.
func waitReadyWithin(ctx context.Context, version string, within time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		var status hostinfo.Status
		if err := call(ctx, "host.status", nil, &status); err == nil && (version == "" || status.Version == version) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("host did not become ready: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func peers(ctx context.Context) ([]devices.Device, error) {
	var out devices.ListResult
	err := call(ctx, "devices.list", nil, &out)
	return out.Devices, err
}

// statusCommand prints host.status, as text or, with --json, exactly as the host answers it.
func statusCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if err := noArgs("status", args); err != nil {
		return err
	}
	if flagBool(fs, "json") {
		var status json.RawMessage
		if err := call(ctx, "host.status", nil, &status); err != nil {
			return err
		}
		return printJSON(status)
	}
	return printStatus(ctx)
}

func printStatus(ctx context.Context) error {
	var status hostinfo.Status
	if err := call(ctx, "host.status", nil, &status); err != nil {
		return err
	}
	paired, err := peers(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("%s · repogo %s · up %s · relay connected: %t\n", status.Name, status.Version, (time.Duration(status.Uptime) * time.Second).String(), status.RelayConnected)
	fmt.Printf("  host id: %s\n", status.HostID)
	if n := status.Network; n.LANPort != 0 {
		fmt.Printf("  local network: serving %s:%d (repogo network lan off closes it)\n", n.LANIP, n.LANPort)
	}
	if ts := status.Network.Tailscale; ts != nil && ts.Port != 0 {
		fmt.Printf("  tailscale: serving %s:%d\n", ts.IP, ts.Port)
	}
	for _, p := range paired {
		fmt.Printf("  %s (%s)\n", p.Label, p.ID)
	}
	return nil
}

// noteOlderHost says when the background host still runs an older release than
// this one. This binary is what the service starts, so a restart switches it.
func noteOlderHost(ctx context.Context) {
	var status hostinfo.Status
	if err := call(ctx, "host.status", nil, &status); release.Version != "dev" && err == nil && status.Install != "app" && status.Version != release.Version {
		fmt.Printf("The running host is %s and this is %s. Run repogo restart to switch.\n", status.Version, release.Version)
	}
}

// pairOrStatus shows a code and waits for a phone to use it, or the status
// once one is paired and force is off. via pairs straight with this machine,
// on "tailscale" or "lan", rather than through the relay.
func pairOrStatus(ctx context.Context, force bool, via, pairHost string) error {
	noteOlderHost(ctx)
	paired, err := peers(ctx)
	if err != nil {
		return err
	}
	if len(paired) > 0 && !force {
		return printStatus(ctx)
	}
	if err := offerRoute(ctx, cmp.Or(via, hostoptions.KeyRelay)); err != nil {
		return err
	}
	// Keyed by AddedAt too: re-pairing a known phone keeps its ID but restamps it.
	before := make(map[device.ID]int64)
	for _, p := range paired {
		before[p.ID] = p.AddedAt
	}
	var result pairing.BeginResult
	if err := call(ctx, "pair.begin", pairing.BeginParams{Via: via}, &result); err != nil {
		return err
	}
	switch {
	case via == "":
		if err := printPairingQR(ctx, result.QR, pairHost, false); err != nil {
			return err
		}
	case result.Code == "":
		return fmt.Errorf("the running host is too old to pair over %s; run repogo restart", via)
	default:
		if err := printDirectQR(result, pairHost); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		var status struct {
			Pending bool `json:"pending"`
		}
		if err := call(ctx, "pair.status", nil, &status); err != nil {
			return err
		}
		paired, err := peers(ctx)
		if err != nil {
			return err
		}
		for _, p := range paired {
			if added, ok := before[p.ID]; !ok || added != p.AddedAt {
				fmt.Printf("Paired with %s; the host keeps running in the background.\n", p.Label)
				offerVoice(ctx)
				offerPermissions(ctx)
				return nil
			}
		}
		if !status.Pending {
			return fmt.Errorf("pairing expired; run repogo pair for a new code")
		}
	}
}

// notRunning is the error for a host that isn't serving. The command exits
// with remotehost.ExitNotRunning for it, which another host reads over SSH.
type notRunning string

func (e notRunning) Error() string { return string(e) }
