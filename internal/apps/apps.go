// Package apps is the apps people build and run on this machine: what they
// are, the simulators and phones they're on, and the builds that put them
// there. While a device watches, changes made anywhere reach it, by Xcode, a
// terminal or a finger on the simulator as much as by RepoGo.
package apps

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	gitcore "github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/projectwatch"
	"github.com/repogoapp/host/internal/randhex"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

var (
	ErrUnknownApp  = errkind.New(errkind.NotFound, "apps: the project has no app with that id")
	ErrCannotBuild = errkind.New(errkind.Invalid, "apps: the project has no Xcode scheme or Gradle wrapper that builds that app that way")
	ErrBuilding    = errkind.New(errkind.Invalid, "apps: that app is already building there with another configuration")
	ErrPhoneAway   = errkind.New(errkind.Invalid, "apps: that phone hasn't been found since RepoGo started; connect or unlock it and try again")
	ErrOnPhone     = errkind.New(errkind.Invalid, "apps: only a simulator or emulator can open an app without building it")
	ErrNoXcode     = errkind.New(errkind.Invalid, "apps: there's no Xcode at that path")
	ErrNoIcon      = errkind.New(errkind.NotFound, "apps: that app has no icon here")
)

// App is one app, by its platform and ID.
type App struct {
	Platform screens.Platform `json:"platform"`
	// ID is its bundle ID or package.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Icon changes with the icon apps.icon answers; absent when there's none.
	Icon string `json:"icon,omitempty"`
	// Projects is the folders that build it, of those asked about or built from
	// here: none for an app that came from elsewhere.
	Projects []Source `json:"projects,omitempty"`
}

// Source is one project that builds an app.
type Source struct {
	Path string `json:"path"`
	// Folder is the app's own, absolute, and Name and Kind the project's for it,
	// a kind as project.App has them. Entries that share a folder and name are
	// one app, on each platform.
	Folder string `json:"folder"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	// Main is whether this ID is the one to offer on its platform, when it can be
	// built. An App Clip's isn't.
	Main bool `json:"main,omitempty"`
	// RunsOn is the systems it runs on, of its platform's: ios and watchos, or
	// android. A device takes it when its os.name in lower case is one. An older
	// host leaves it out: then its platform is the only one.
	RunsOn []string `json:"runs_on,omitempty"`
	// RootCommit names the repository on every host, as a project's does. Absent
	// until it's been read, outside git, and in a shallow clone.
	RootCommit string `json:"root_commit,omitempty"`
	// Code is the app's code as it is now, hashed: the same for the same code on
	// any host. Absent until it's been read, and outside git.
	Code string `json:"code,omitempty"`
	// Configurations is what apps.run takes; absent when the project doesn't say how to build it.
	Configurations []string `json:"configurations,omitempty"`
	// Container and Scheme are what builds the Main app, for a caller that builds
	// it itself: the Xcode workspace or project, absolute, and its scheme, or the
	// folder of the Gradle wrapper, with no scheme. Absent as Configurations is.
	Container string `json:"container,omitempty"`
	Scheme    string `json:"scheme,omitempty"`
}

// Install is an app on a simulator, emulator or phone. One that's off is as last seen.
type Install struct {
	Platform screens.Platform `json:"platform"`
	AppID    string           `json:"app_id"`
	// ScreenID is the screen's in screens.list, or a phone's.
	ScreenID string `json:"screen_id"`
	// Phone is a real phone's name; absent for a simulator or emulator.
	Phone string `json:"phone,omitempty"`
	// BuildID is the build that put it there, absent when RepoGo didn't.
	BuildID string `json:"build_id,omitempty"`
	// Configuration is how it was built, in lower case; absent when it doesn't say.
	Configuration string `json:"configuration,omitempty"`
	// CurrentIn is the projects, by path, whose code as it is now this was built
	// from, and StaleIn those whose code has changed since. One in neither isn't known.
	CurrentIn []string `json:"current_in,omitempty"`
	StaleIn   []string `json:"stale_in,omitempty"`
	// InstalledAt and OpenedAt are in ms, absent when unknown.
	InstalledAt int64 `json:"installed_at,omitempty"`
	OpenedAt    int64 `json:"opened_at,omitempty"`
	Running     bool  `json:"running,omitempty"`
	// Focused is whether it's the app in front, known for emulators and for
	// simulators someone has open in RepoGo.
	Focused bool `json:"focused,omitempty"`
}

// Phone is a real phone paired with or connected to this host, as last checked,
// whether or not an app here is on it. apps.run takes its ID.
type Phone struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Platform screens.Platform `json:"platform"`
	OS       screens.OS       `json:"os"`
	Form     screens.Form     `json:"form"`
	// Status is ready, unreachable, developer_mode (an iPhone's is off) or
	// unauthorized (an Android phone hasn't allowed debugging from this host).
	Status screens.PhoneStatus `json:"status"`
}

// Step is how far a build has got.
type Step string

const (
	StepBuilding   Step = "building"
	StepInstalling Step = "installing"
	StepOpening    Step = "opening"
	StepDone       Step = "done"
	StepFailed     Step = "failed"
	StepStopped    Step = "stopped"
)

// Values are the steps a client draws; it takes one it doesn't know as text.
func (Step) Values() []string {
	return []string{string(StepBuilding), string(StepInstalling), string(StepOpening), string(StepDone), string(StepFailed), string(StepStopped)}
}

// Build is one build RepoGo started for a simulator, emulator or phone. Its
// ID is its run's, which actions.output and actions.stop take.
type Build struct {
	ID       string           `json:"id"`
	Platform screens.Platform `json:"platform"`
	AppID    string           `json:"app_id"`
	ScreenID string           `json:"screen_id"`
	// Path is the project's folder it was built from.
	Path string `json:"path"`
	// Code is the app's code as the build started; absent when it couldn't be read.
	Code   string `json:"code,omitempty"`
	Commit string `json:"commit,omitempty"`
	Branch string `json:"branch,omitempty"`
	// Configuration is absent for the project's default.
	Configuration string `json:"configuration,omitempty"`
	Step          Step   `json:"step"`
	// In ms; InstalledAt and EndedAt are absent until it gets there.
	StartedAt   int64 `json:"started_at"`
	InstalledAt int64 `json:"installed_at,omitempty"`
	EndedAt     int64 `json:"ended_at,omitempty"`
}

type ListParams struct {
	Path string `json:"path,omitempty" doc:"A project's folder, for its own apps too, on a screen or not"`
}

type IconParams struct {
	Platform screens.Platform `json:"platform"`
	ID       string           `json:"id"`
}

type OpenParams struct {
	ScreenID string `json:"screen_id"`
	AppID    string `json:"app_id"`
}

// Snapshot is every app, install, phone and current build here: for each app on
// each screen, its newest build and the one that's installed. An apps.changed whose
// revision is one more follows it; any other gap means reading it again.
type Snapshot struct {
	Epoch    string    `json:"epoch"`
	Revision int64     `json:"revision"`
	Apps     []App     `json:"apps" wire:"array"`
	Installs []Install `json:"installs" wire:"array"`
	Builds   []Build   `json:"builds" wire:"array"`
	Phones   []Phone   `json:"phones" wire:"array"`
}

// Icon is an app's icon image, and the App.Icon it belongs to.
type Icon struct {
	Icon  string `json:"icon"`
	Bytes []byte `json:"bytes"`
}

// Store is the projects, the builds, and what's known of the apps on each device.
type Store interface {
	InsertAppBuild(store.AppBuild) error
	UpdateAppBuild(store.AppBuild) error
	CurrentAppBuilds() ([]store.AppBuild, error)
	ActionRun(id string) (store.ActionRun, bool, error)
	ObserveApp(store.AppDevice) error
	AppDevices(kind string, ids []string) ([]store.AppDevice, error)
	AllAppDevices() ([]store.AppDevice, error)
	Project(path string) (store.Project, error)
}

// Events is who watches the apps, and how they hear.
type Events interface {
	Join(device.ID, emit.Room) emit.Snapshot
	Leave(device.ID, emit.Room)
	Members(emit.Room) []device.ID
	To(device.ID, emit.Event) error
}

// Screens is the simulators and emulators as people see and use them.
type Screens interface {
	Open(ctx context.Context, screenID, appID string) error
	Front(ctx context.Context, screenID string, changed func(appID string)) error
	Viewed() []string
}

type Deps struct {
	Paths   files.Container
	Actions *actions.Service
	Store   Store
	Events  Events
	Screens Screens
	// Files lists a folder's files as git has them, relative to it.
	Files func(ctx context.Context, dir string) ([]string, error)
	// Steps is the folder builds mark their steps in.
	Steps string
	// Packages is the folder packaged apps are left in, a folder each by run ID.
	Packages string
	Log      *slog.Logger

	// The rest read the machine; System is the real ones.
	Apps      func(dir string) []project.App
	Builds    func(dir string) project.Builds
	Head      func(ctx context.Context, dir string) (commit, branch string)
	Root      func(ctx context.Context, dir string) (commit string)
	Sims      func(ctx context.Context) ([]screens.SimApp, error)
	Simulator func(ctx context.Context, id string) (screens.Screen, bool)
	Emulator  func(id string) (screens.Screen, bool)
	// Boot starts a simulator or emulator, and waits for it.
	Boot func(ctx context.Context, screenID string) error
	// Phones and Emulators take up to seconds, so they run beside a call, never in it.
	Phones           func(ctx context.Context, ids []string) []screens.Handset
	Emulators        func(ctx context.Context, ids []string) []screens.Handset
	RunningEmulators func() []string
	WatchFolders     func(dirs []string, onPath func(string), lost func()) (stop func(), ok bool)
}

type Service struct {
	d Deps
	// moved wakes Watch when something may have changed.
	moved chan struct{}
	files hashes

	// sync is held for each look at the machine and what it sends, so changes
	// go out in order. It's taken before mu.
	sync sync.Mutex
	now  Snapshot
	sims []screens.SimApp // as last read

	mu       sync.Mutex
	projects map[string]source // by folder
	code     map[string]code   // an app's code folders, by codeKey, as last read
	phones   []screens.Handset // as last checked
	check    phoneCheck
	emulator emulatorCheck
	running  map[string][]string // the apps running on each phone and emulator
	front    map[string]string   // the app in front of each followed screen
	icons    map[appKey]string   // each app's icon file
}

// New refuses Deps with a field unset.
func New(d Deps) (*Service, error) {
	if d.Paths == nil || d.Actions == nil || d.Store == nil || d.Events == nil || d.Screens == nil || d.Files == nil || d.Steps == "" || d.Packages == "" || d.Log == nil ||
		d.Apps == nil || d.Builds == nil || d.Head == nil || d.Root == nil || d.Sims == nil || d.Simulator == nil || d.Emulator == nil || d.Boot == nil ||
		d.Phones == nil || d.Emulators == nil || d.RunningEmulators == nil || d.WatchFolders == nil {
		return nil, errors.New("apps: missing a dependency")
	}
	for _, dir := range []string{d.Steps, d.Packages} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return &Service{d: d, moved: make(chan struct{}, 1), projects: map[string]source{}, code: map[string]code{},
		running: map[string][]string{}, front: map[string]string{},
		now: Snapshot{Epoch: randhex.New(8), Apps: []App{}, Installs: []Install{}, Builds: []Build{}, Phones: []Phone{}}}, nil
}

// List is every app here, and sends caller each change from then on; with no
// caller it only answers and refreshes the project since nothing keeps it current.
func (s *Service) List(ctx context.Context, caller device.ID, p ListParams) (Snapshot, error) {
	if p.Path != "" {
		dir, err := s.d.Paths.Contain(p.Path)
		if err != nil {
			return Snapshot{}, err
		}
		s.addProject(dir, caller == "")
	}
	s.sync.Lock()
	defer s.sync.Unlock()
	if err := s.refresh(ctx); err != nil {
		return Snapshot{}, err
	}
	if caller != "" {
		s.d.Events.Join(caller, room)
	}
	// What the phones say comes as a change: they take seconds to answer.
	s.checkPhones(s.projectIDs(), phonesEvery, false)
	s.poke()
	return s.now, nil
}

// Unwatch stops sending caller changes until it lists again.
func (s *Service) Unwatch(caller device.ID) { s.d.Events.Leave(caller, room) }

// Icon is an app's icon, from what's installed or its project.
func (s *Service) Icon(p IconParams) (Icon, error) {
	s.mu.Lock()
	file := s.icons[appKey{p.Platform, p.ID}]
	s.mu.Unlock()
	if file == "" {
		return Icon{}, ErrNoIcon
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return Icon{}, ErrNoIcon
	}
	return Icon{Icon: s.files.of(file), Bytes: data}, nil
}

// Open opens an installed app on a simulator or emulator, starting one that's
// off first. It never builds.
func (s *Service) Open(ctx context.Context, p OpenParams) error {
	if s.phone(p.ScreenID) != nil {
		return ErrOnPhone
	}
	if err := s.d.Boot(ctx, p.ScreenID); err != nil {
		return err
	}
	err := s.d.Screens.Open(ctx, p.ScreenID, p.AppID)
	s.askEmulators()
	return err
}

// System is the real machine reads.
func System(d Deps) Deps {
	d.Apps, d.Builds, d.Head, d.Root = project.Apps, project.BuildsOf, gitcore.Head, gitcore.RootCommit
	d.Sims, d.Simulator, d.Emulator, d.Boot = screens.SimApps, screens.Simulator, screens.Emulator, screens.Boot
	d.Phones, d.Emulators, d.RunningEmulators = screens.Phones, screens.Emulators, screens.RunningEmulators
	d.WatchFolders = projectwatch.Tree
	return d
}
