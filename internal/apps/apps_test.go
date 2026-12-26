//go:build !windows

package apps

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/envsource"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/terminal"
	"github.com/repogoapp/host/internal/testwait"
)

// fakes is one device that hears every change, and no screens to follow.
type fakes struct {
	mu     sync.Mutex
	joined bool
	sent   []Changed
}

func (*fakes) Contain(p string) (string, error)              { return p, nil }
func (*fakes) All(emit.Event)                                {}
func (*fakes) Read([]string) map[string]envsource.ReadResult { return nil }
func (*fakes) Close(string) error                            { return nil }
func (*fakes) StartCommand(terminal.Command, func(int, bool)) (string, int, error) {
	return "", 0, nil
}
func (*fakes) Open(context.Context, string, string) error { return nil }
func (*fakes) Viewed() []string                           { return []string{"SIM"} }

func (*fakes) Front(ctx context.Context, _ string, changed func(string)) error {
	changed("app.shop")
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakes) Join(device.ID, emit.Room) emit.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joined = true
	return emit.Snapshot{}
}

func (f *fakes) Leave(device.ID, emit.Room) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joined = false
}

func (f *fakes) Members(emit.Room) []device.ID {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.joined {
		return nil
	}
	return []device.ID{"d"}
}

func (f *fakes) To(_ device.ID, ev emit.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := ev.(Changed); ok {
		f.sent = append(f.sent, c)
	}
	return nil
}

func (f *fakes) changes() []Changed {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func testService(t *testing.T, db *store.Store, change func(*Deps)) *Service {
	t.Helper()
	f, log := &fakes{}, slog.New(slog.DiscardHandler)
	acts, err := actions.New(actions.Deps{Paths: f, Store: db, Terminals: f, EnvSources: f, Events: f,
		Ended: func(string) {}, Logs: t.TempDir(), Redact: redact.New(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	d := Deps{Paths: f, Actions: acts, Store: db, Events: f, Screens: f, Log: log, Steps: t.TempDir(), Packages: t.TempDir(),
		Files:            func(context.Context, string) ([]string, error) { return nil, nil },
		Apps:             func(string) []project.App { return nil },
		Builds:           project.BuildsOf,
		Head:             func(context.Context, string) (string, string) { return "c0ffee", "main" },
		Root:             func(context.Context, string) string { return "f1257" },
		Sims:             func(context.Context) ([]screens.SimApp, error) { return nil, nil },
		Simulator:        func(context.Context, string) (screens.Screen, bool) { return screens.Screen{}, false },
		Emulator:         func(string) (screens.Screen, bool) { return screens.Screen{}, false },
		Boot:             func(context.Context, string) error { return nil },
		Phones:           func(context.Context, []string) []screens.Handset { return nil },
		Emulators:        func(context.Context, []string) []screens.Handset { return nil },
		RunningEmulators: func() []string { return nil },
		WatchFolders:     func([]string, func(string), func()) (func(), bool) { return nil, false },
	}
	change(&d)
	s, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func simApp(id string, installed, launched int64) screens.SimApp {
	return screens.SimApp{Install: screens.Install{Screen: screens.Screen{ID: "SIM", Name: "iPhone", Platform: screens.PlatformIOS, State: screens.StateBooted},
		BundleID: id, InstalledAt: installed, LaunchedAt: launched}, Name: "Shop"}
}

// A watching device hears what someone did outside RepoGo: an install, an
// open, a removal. Each is numbered one on from the last, with only what moved.
func TestChangesMadeOutsideAreSent(t *testing.T) {
	var mu sync.Mutex
	sims := []screens.SimApp{simApp("app.shop", 1000, 0), simApp("app.else", 900, 0)}
	set := func(to ...screens.SimApp) {
		mu.Lock()
		defer mu.Unlock()
		sims = to
	}
	s := testService(t, openStore(t), func(d *Deps) {
		d.Sims = func(context.Context) ([]screens.SimApp, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(sims), nil
		}
	})
	f := s.d.Events.(*fakes)
	first, err := s.List(t.Context(), "d", ListParams{})
	if err != nil || len(first.Installs) != 2 || len(first.Apps) != 2 || first.Installs[0].Running {
		t.Fatalf("first = %+v, %v", first, err)
	}
	go s.Watch(t.Context())
	// The app in front, from its follower.
	testwait.For(t, "the app in front", func() bool {
		all := f.changes()
		return len(all) > 0 && all[len(all)-1].Installs[0].Focused
	})
	before := len(f.changes())
	set(simApp("app.shop", 1000, 5000), simApp("app.new", 6000, 0))
	testwait.For(t, "the changes", func() bool { return len(f.changes()) > before })
	c := f.changes()[before]
	if c.Epoch != first.Epoch || c.Revision != first.Revision+int64(before)+1 {
		t.Fatalf("revision %d after %d and %d changes", c.Revision, first.Revision, before)
	}
	if len(c.Installs) != 2 || c.Installs[0].OpenedAt != 5000 || !c.Installs[0].Running || c.Installs[1].AppID != "app.new" ||
		c.Removed == nil || len(c.Removed.Installs) != 1 || c.Removed.Installs[0].AppID != "app.else" || c.Removed.Apps[0].ID != "app.else" {
		t.Fatalf("changed = %+v", c)
	}
	if len(c.Apps) != 1 || c.Apps[0].ID != "app.new" {
		t.Fatalf("an app that didn't change was sent: %+v", c.Apps)
	}
}

// An install belongs to the build that was installing when it went there. One
// made by Xcode since belongs to none.
func TestInstallsAreTiedToTheirBuild(t *testing.T) {
	db := openStore(t)
	installed := int64(20_000)
	s := testService(t, db, func(d *Deps) {
		d.Sims = func(context.Context) ([]screens.SimApp, error) {
			return []screens.SimApp{simApp("app.shop", installed, 0)}, nil
		}
	})
	for _, b := range []store.AppBuild{
		{ID: "old", StartedAt: 1000, InstallingAt: 5000, InstalledAt: 6000, EndedAt: 7000, Step: "done"},
		{ID: "ours", StartedAt: 10_000, InstallingAt: 19_000, InstalledAt: 21_000, EndedAt: 22_000, Step: "done", Code: "abc"},
		{ID: "failed", StartedAt: 30_000, EndedAt: 31_000, Step: "failed"},
	} {
		b.Platform, b.AppID, b.DeviceID, b.Project = "ios", "app.shop", "SIM", "/p"
		if err := db.InsertAppBuild(b); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List(t.Context(), "d", ListParams{})
	if err != nil || got.Installs[0].BuildID != "ours" || len(got.Builds) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	installed = 90_000
	if got, err = s.List(t.Context(), "d", ListParams{}); err != nil || got.Installs[0].BuildID != "" {
		t.Fatalf("an Xcode install was tied to a build: %+v, %v", got.Installs, err)
	}
}

func TestBuildStepsComeFromItsMarksAndItsRun(t *testing.T) {
	going := store.AppBuild{ID: "b", Step: "building", StartedAt: 1}
	code := 0
	for _, c := range []struct {
		name    string
		at      map[Step]int64
		run     store.ActionRun
		running bool
		want    Step
	}{
		{"started", nil, store.ActionRun{}, true, StepBuilding},
		{"installing", map[Step]int64{StepInstalling: 5}, store.ActionRun{}, true, StepInstalling},
		{"opening", map[Step]int64{StepInstalling: 5, StepOpening: 6}, store.ActionRun{}, true, StepOpening},
		{"done", map[Step]int64{StepInstalling: 5, StepOpening: 6, StepDone: 7}, store.ActionRun{Status: store.RunExited, EndedAt: 8, ExitCode: &code}, false, StepDone},
		// A host that restarted has no exit code for a run it adopted.
		{"done across a restart", map[Step]int64{StepOpening: 6, StepDone: 7}, store.ActionRun{Status: store.RunExited, EndedAt: 8}, false, StepDone},
		{"failed", map[Step]int64{StepInstalling: 5}, store.ActionRun{Status: store.RunExited, EndedAt: 8}, false, StepFailed},
		{"stopped", nil, store.ActionRun{Status: store.RunStopped, EndedAt: 8}, false, StepStopped},
	} {
		b := advanced(going, c.at, c.run, c.running)
		if b.Step != string(c.want) || (b.EndedAt == 0) != c.running || b.InstalledAt != c.at[StepOpening] {
			t.Errorf("%s: got %+v", c.name, b)
		}
	}
}

// The code's hash moves with an edit, a new file and a deletion, and comes
// back with the code, so undoing a change makes an install current again.
func TestCodeHash(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		// Same length and same instant would read as the same file.
		at := time.Now().Add(time.Duration(len(body)) * time.Second)
		if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	s := testService(t, openStore(t), func(d *Deps) {
		d.Files = func(_ context.Context, dir string) ([]string, error) {
			names, err := filepath.Glob(filepath.Join(dir, "*"))
			for i := range names {
				names[i] = filepath.Base(names[i])
			}
			return append(names, "deleted.swift"), err
		}
	})
	hash := func() string { return s.codeIn(t.Context(), []string{dir}).hash }
	write("a.swift", "one")
	first := hash()
	before := s.codeIn(t.Context(), []string{dir}).editedAt
	write("a.swift", "three")
	edited := hash()
	write("b.swift", "")
	added := hash()
	info, err := os.Stat(filepath.Join(dir, "a.swift"))
	if err != nil {
		t.Fatal(err)
	}
	if at := s.codeIn(t.Context(), []string{dir}).editedAt; at <= before || at != info.ModTime().UnixMilli() {
		t.Fatalf("edited at %d, was %d, want the newest file's %v", at, before, info.ModTime())
	}
	if first == "" || first == edited || edited == added {
		t.Fatalf("hashes %q %q %q", first, edited, added)
	}
	if err := os.Remove(filepath.Join(dir, "b.swift")); err != nil {
		t.Fatal(err)
	}
	write("a.swift", "one")
	if hash() != first {
		t.Fatal("undoing the change didn't bring the hash back")
	}
}

// The same code in another folder, as on another host, hashes the same, and
// the same package moved within the project doesn't.
func TestCodeHashIsTheSameInEveryClone(t *testing.T) {
	s := testService(t, openStore(t), func(d *Deps) {
		d.Files = func(context.Context, string) ([]string, error) { return []string{"a.swift"}, nil }
	})
	clone := func(pkg string) string {
		t.Helper()
		root := t.TempDir()
		folders := []string{filepath.Join(root, "app"), filepath.Join(root, pkg)}
		for i, dir := range folders {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "a.swift"), []byte{byte(i)}, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return s.codeIn(t.Context(), folders).hash
	}
	first := clone("kit")
	if first == "" || clone("kit") != first {
		t.Fatal("another clone of the same code hashed differently")
	}
	if clone("other") == first {
		t.Fatal("a moved package kept the hash")
	}
}

// A synced project's root commit is in the first list, without asking git.
func TestFirstListHasASyncedProjectsRootCommit(t *testing.T) {
	db := openStore(t)
	if _, err := db.SyncProjects([]store.Project{{Path: "/shop", RootCommit: "f1257"}}); err != nil {
		t.Fatal(err)
	}
	s := testService(t, db, func(d *Deps) {
		d.Root = func(context.Context, string) string { t.Error("asked git"); return "" }
	})
	s.addProject("/shop", false)
	if got := s.projects["/shop"].root; got != "f1257" {
		t.Fatalf("root commit %q", got)
	}
	s.readCode(t.Context())
}

// A project's apps are listed before they're on any screen, by the ID to offer
// on each platform, with an App Clip's only once it's installed. The phones
// follow as a change, so a slow one never holds up the list.
func TestAProjectsAppsAndPhones(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only a Mac builds an iOS app")
	}
	proj := xcodeProject(t)
	release := make(chan struct{})
	clip := simApp("app.shop.Clip", 1000, 0)
	var sims []screens.SimApp
	s := testService(t, openStore(t), func(d *Deps) {
		d.Apps = func(dir string) []project.App {
			apps := project.Apps(dir)
			apps[0].IDs = append(apps[0].IDs, clip.BundleID)
			return apps
		}
		d.Sims = func(context.Context) ([]screens.SimApp, error) { return sims, nil }
		d.Phones = func(context.Context, []string) []screens.Handset {
			<-release
			return []screens.Handset{{ID: "p", Name: "Mine", Platform: screens.PlatformIOS, Status: screens.PhoneReady}}
		}
	})
	got, err := s.List(t.Context(), "d", ListParams{Path: proj})
	if err != nil || len(got.Apps) != 1 || got.Apps[0].ID != "app.shop" || len(got.Phones) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if src := got.Apps[0].Projects[0]; src.Name != "Shop" || src.Kind != "swift" || src.Folder == "" || !src.Main ||
		src.Container != filepath.Join(proj, "Shop.xcodeproj") || src.Scheme != "Shop" {
		t.Fatalf("source = %+v", src)
	}
	close(release)
	testwait.For(t, "the phones", func() bool { return len(s.phonesNow()) == 1 })
	sims = []screens.SimApp{clip}
	if got, err = s.List(t.Context(), "d", ListParams{Path: proj}); err != nil || len(got.Apps) != 2 || len(got.Phones) != 1 || got.Phones[0].Name != "Mine" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, a := range got.Apps {
		if a.ID == clip.BundleID && (a.Projects[0].Main || a.Projects[0].Scheme != "") {
			t.Fatal("the Clip was offered as the app")
		}
	}
	sent := s.d.Events.(*fakes).changes()
	if len(sent) != 1 || len(sent[0].Phones) != 1 {
		t.Fatalf("sent %+v", sent)
	}
}

// A caller that can't hear changes, as a plugin, leaves nothing watching, and
// gets the project as it is now.
func TestListWithoutACallerWatchesNothing(t *testing.T) {
	var apps []project.App
	s := testService(t, openStore(t), func(d *Deps) {
		d.Apps = func(string) []project.App { return apps }
	})
	if got, err := s.List(t.Context(), "", ListParams{Path: "/p"}); err != nil || len(got.Apps) != 0 {
		t.Fatalf("got %+v, %v", got.Apps, err)
	}
	apps = []project.App{{Path: "/p", Name: "Shop", Platforms: []string{"android"}, IDs: []string{"app.shop"}},
		{Path: "/p/mac", Name: "Shop Mac", Platforms: []string{"macos"}, IDs: []string{"app.shop.mac"}}}
	if len(s.d.Events.Members(room)) != 0 {
		t.Fatal("watching")
	}
	if _, err := s.List(t.Context(), "", ListParams{Path: "/p"}); err != nil || len(s.projects["/p"].apps) != 2 {
		t.Fatalf("the project wasn't read again: %+v, %v", s.projects["/p"].apps, err)
	}
}

func TestRunRefusesWhatIsNotThere(t *testing.T) {
	proj := xcodeProject(t)
	s := testService(t, openStore(t), func(d *Deps) {
		d.Apps = project.Apps
		d.Simulator = func(_ context.Context, id string) (screens.Screen, bool) {
			return screens.Screen{ID: id, Platform: screens.PlatformIOS}, id == "SIM"
		}
		d.Emulator = func(id string) (screens.Screen, bool) {
			return screens.Screen{ID: id, Platform: screens.PlatformAndroid}, id == "Pixel"
		}
	})
	for _, c := range []struct {
		screen, app string
		want        error
	}{
		{"GONE", "app.shop", screens.ErrUnknown},
		{"SIM", "app.else", ErrUnknownApp},
		{"Pixel", "app.shop", ErrUnknownApp}, // the project's app with that ID is for iOS
	} {
		if _, err := s.Run(t.Context(), "d", RunParams{Path: proj, ScreenID: c.screen, AppID: c.app}); err != c.want {
			t.Errorf("%s on %s: got %v, want %v", c.app, c.screen, err, c.want)
		}
	}
}

// xcodeProject is a folder with one iOS app, app.shop.
func xcodeProject(t *testing.T) string {
	t.Helper()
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
	return dir
}

// A build made here is compared by its code. Anyone else's goes by the clock,
// and says nothing when an edit came between its build and its install.
func TestBuiltFrom(t *testing.T) {
	now := code{hash: "b", editedAt: 20}
	for name, c := range map[string]struct {
		now                code
		from               string
		built, installed   int64
		wantCurrent, known bool
	}{
		"our build, same code":       {now, "b", 10, 15, true, true},
		"our build, other code":      {now, "a", 30, 35, false, true},
		"code not read":              {code{}, "a", 30, 35, false, false},
		"built after the edit":       {now, "", 20, 30, true, true},
		"installed before the edit":  {now, "", 10, 15, false, true},
		"edited between the two":     {now, "", 10, 30, false, false},
		"a phone, before the edit":   {now, "", 0, 15, false, true},
		"a phone, after the edit":    {now, "", 0, 30, false, false},
		"a phone that gives no time": {now, "", 0, 0, false, false},
	} {
		if current, known := builtFrom(c.now, c.from, c.built, c.installed); current != c.wantCurrent || known != c.known {
			t.Errorf("%s: %v, %v", name, current, known)
		}
	}
}

// An install is compared with every project that builds it: one made from a
// checkout is stale in another that has moved on. A device that unwatches
// hears no more.
func TestInstallsAreComparedWithEachProject(t *testing.T) {
	db := openStore(t)
	s := testService(t, db, func(d *Deps) {
		d.Sims = func(context.Context) ([]screens.SimApp, error) {
			return []screens.SimApp{simApp("app.shop", 20_000, 0)}, nil
		}
	})
	if err := db.InsertAppBuild(store.AppBuild{ID: "b", Platform: "ios", AppID: "app.shop", DeviceID: "SIM", Project: "/a", Code: "one",
		StartedAt: 1000, InstallingAt: 19_000, InstalledAt: 20_000, EndedAt: 21_000, Step: "done"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/a", "/b", "/unread"} {
		app := project.App{Path: path, Platforms: []string{"ios"}, IDs: []string{"app.shop"}}
		src := source{apps: []project.App{app}, builds: s.d.Builds(path)}
		s.projects[path] = src
		if hash := map[string]string{"/a": "one", "/b": "two"}[path]; hash != "" {
			s.code[codeKey(src.builds.CodeFolders(app))] = code{hash: hash}
		}
	}
	got, err := s.List(t.Context(), "d", ListParams{})
	if err != nil || !slices.Equal(got.Installs[0].CurrentIn, []string{"/a"}) || !slices.Equal(got.Installs[0].StaleIn, []string{"/b"}) {
		t.Fatalf("got %+v, %v", got.Installs, err)
	}
	s.Unwatch("d")
	if len(s.d.Events.Members(room)) != 0 {
		t.Fatal("still watching")
	}
}

func TestIconUsesPlatformAndID(t *testing.T) {
	s := testService(t, openStore(t), func(*Deps) {})
	file := filepath.Join(t.TempDir(), "icon.png")
	if err := os.WriteFile(file, []byte("shop"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.icons = map[appKey]string{{screens.PlatformIOS, "app.shop"}: file}
	if _, err := s.Icon(IconParams{Platform: screens.PlatformAndroid, ID: "app.shop"}); err != ErrNoIcon {
		t.Fatalf("wrong platform: %v", err)
	}
	got, err := s.Icon(IconParams{Platform: screens.PlatformIOS, ID: "app.shop"})
	if err != nil || string(got.Bytes) != "shop" || got.Icon == "" {
		t.Fatalf("icon: %+v, %v", got, err)
	}
}

type openRecorder struct {
	fakes
	opened OpenParams
}

func (r *openRecorder) Open(_ context.Context, screenID, appID string) error {
	r.opened = OpenParams{ScreenID: screenID, AppID: appID}
	return nil
}

func TestOpenTargetsTheRequestedScreenAndApp(t *testing.T) {
	var recorder openRecorder
	var booted string
	s := testService(t, openStore(t), func(d *Deps) {
		d.Screens = &recorder
		d.Boot = func(_ context.Context, id string) error {
			booted = id
			return nil
		}
	})
	want := OpenParams{ScreenID: "SIM", AppID: "app.shop"}
	if err := s.Open(t.Context(), want); err != nil || booted != want.ScreenID || recorder.opened != want {
		t.Fatalf("booted %q, opened %+v, err %v", booted, recorder.opened, err)
	}
}
