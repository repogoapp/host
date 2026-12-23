//go:build darwin

package hints

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/envsource"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/terminal"
)

type fakes struct{}

func (fakes) Contain(p string) (string, error)                                    { return p, nil }
func (fakes) To(device.ID, emit.Event) error                                      { return nil }
func (fakes) All(emit.Event)                                                      {}
func (fakes) Read([]string) map[string]envsource.ReadResult                       { return nil }
func (fakes) Close(string) error                                                  { return nil }
func (fakes) StartCommand(terminal.Command, func(int, bool)) (string, int, error) { return "", 0, nil }

// An app that's never been on a simulator can run on one, and its run shows
// until the simulator lists the app itself.
func TestFirstRun(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "Shop.xcodeproj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	pbx := "\t\tT1 /* Shop */ = {\n\t\t\tisa = PBXNativeTarget;\n\t\t\tbuildConfigurationList = L1 /* x */;\n\t\t\tname = Shop;\n\t\t\tproductType = \"com.apple.product-type.application\";\n\t\t};\n" +
		"\t\tL1 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC1 /* Debug */,\n\t\t\t);\n\t\t};\n" +
		"\t\tC1 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = app.shop;\n\t\t\t\tSDKROOT = iphoneos;\n\t\t\t};\n\t\t\tname = Debug;\n\t\t};\n"
	if err := os.WriteFile(filepath.Join(proj, "project.pbxproj"), []byte(pbx), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	log := slog.New(slog.DiscardHandler)
	acts, err := actions.New(actions.Deps{Paths: fakes{}, Store: db, Terminals: fakes{}, EnvSources: fakes{}, Events: fakes{},
		Ended: func(string) {}, Logs: t.TempDir(), Redact: redact.New(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	var sims []screens.Install
	phone := screens.Screen{ID: "SIM", Name: "iPhone", Platform: screens.PlatformIOS}
	s, err := New(System(Deps{Paths: fakes{}, Actions: acts, Store: db, Log: log}))
	if err != nil {
		t.Fatal(err)
	}
	s.d.Sims = func(context.Context, []string) ([]screens.Install, error) {
		return append([]screens.Install{}, sims...), nil
	}
	s.d.Phones = func(context.Context, []string) []screens.Handset { return nil }
	s.d.Simulator = func(_ context.Context, id string) (screens.Screen, bool) { return phone, id == phone.ID }
	read := func() Hints {
		t.Helper()
		h, err := s.Project(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	h := read()
	if len(h.Apps) != 1 || len(h.Apps[0].RunOn) != 1 || h.Apps[0].RunOn[0].Platform != screens.PlatformIOS || h.Apps[0].RunOn[0].AppID != "app.shop" || len(h.AppRuns) != 0 {
		t.Fatalf("got %+v", h)
	}
	now := time.Now().UnixMilli()
	insert := func(id, screen string, ended int64) {
		t.Helper()
		if err := db.InsertActionRun(store.ActionRun{ID: id, Path: dir, Action: runName(screen, "app.shop"), Mode: actions.ModeDetached, Status: store.RunRunning, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		if code := 65; ended > 0 {
			if _, err := db.SettleActionRun(id, store.RunExited, ended, &code); err != nil {
				t.Fatal(err)
			}
		}
	}
	insert("a", "SIM", 0)
	insert("b", "GONE", 0) // its simulator was deleted
	if h = read(); len(h.AppRuns) != 1 || h.AppRuns[0].Screen == nil || h.AppRuns[0].Screen.Name != "iPhone" || h.AppRuns[0].Last.ID != "a" {
		t.Fatalf("going: got %+v", h.AppRuns)
	}
	insert("c", "SIM", now+1)
	if h = read(); len(h.AppRuns) != 1 {
		t.Fatalf("just failed: got %+v", h.AppRuns)
	}
	sims = []screens.Install{{Screen: phone, BundleID: "app.shop", App: "Shop"}}
	if h = read(); len(h.AppRuns) != 1 || h.AppRuns[0].Screen != nil {
		t.Fatalf("installed: got %+v", h.AppRuns)
	}
	if _, err := s.RunApp(t.Context(), "", dir, "SIM", "app.else", ""); err != ErrUnknownApp {
		t.Fatalf("another project's app: %v", err)
	}
	sims = nil
	if _, err := s.RunApp(t.Context(), "", dir, "GONE", "app.shop", ""); err != screens.ErrUnknown {
		t.Fatalf("no such simulator: %v", err)
	}
}
