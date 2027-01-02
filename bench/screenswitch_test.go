package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/testhost"
)

// Measure just the transport cost on loopback. Echoing the first request
// or selection takes Screen Sharing, Face ID and encoding out of both times.
func BenchmarkDesktopSwitchTransport(b *testing.B) {
	check := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	devices, err := device.Open(filepath.Join(b.TempDir(), "devices.json"))
	check(err)
	phone, err := device.Generate()
	check(err)
	check(devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}))
	echo := func(_ context.Context, _ rpc.Caller, first []byte, send func([]byte) error, _ func(any) error, input <-chan []byte) error {
		if err := send(first); err != nil {
			return err
		}
		for in := range input {
			if err := send(in); err != nil {
				return err
			}
		}
		return nil
	}
	server := testhost.ServeWithStream(b, devices, rpc.New(slog.New(slog.DiscardHandler)), echo)
	cfg := hostclient.Config{
		URL: strings.TrimSuffix(server.Remote, "/ws") + "/stream", TLS: testhost.PinnedTLS(server.Pin),
		Identity: phone, Platform: "ios", Label: "Phone",
		Stream: []byte(`{"versions":[1],"codecs":["h264"],"screen":"display","password":"fixture"}`),
	}
	selectMac := []byte(`{"type":"select_screen","select_screen":{"id":1,"screen":"display","password":"fixture"}}`)
	ctx := b.Context()
	receive := func(c *hostclient.Client, want []byte) {
		binary, got, err := c.Next(ctx)
		check(err)
		if !binary || string(got) != string(want) {
			b.Fatal("missing screen response")
		}
	}
	var reopen, reuse time.Duration
	for b.Loop() {
		start := time.Now()
		c, err := hostclient.Dial(ctx, cfg)
		check(err)
		receive(c, cfg.Stream)
		reopen += time.Since(start)
		start = time.Now()
		check(c.Send(ctx, selectMac))
		receive(c, selectMac)
		reuse += time.Since(start)
		c.Close()
	}
	b.ReportMetric(float64(reopen.Microseconds())/float64(b.N), "open-us")
	b.ReportMetric(float64(reuse.Microseconds())/float64(b.N), "select-us")
}
