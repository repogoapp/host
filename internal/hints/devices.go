package hints

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

const (
	// phonesEvery is how old a project's phone check may be before Project starts another.
	phonesEvery = 30 * time.Second
	// phonesTimeout bounds one check.
	phonesTimeout = 30 * time.Second
)

// Device is a real phone one of the project's apps is on, as last checked.
type Device struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Platform screens.Platform `json:"platform"`
	// AppID is which of the app's ids this is: an app and its Clip are counted apart.
	AppID   string `json:"app_id"`
	Version string `json:"version"`
	// Configuration is debug or release; absent on an iPhone, which doesn't say.
	Configuration string `json:"configuration,omitempty"`
	// Builds is how many installs the host has seen, the first it found included.
	Builds int `json:"builds"`
	// LastBuildAt is in ms; absent until an iPhone, which gives no time, gets a new build.
	LastBuildAt int64 `json:"last_build_at,omitempty"`
	Opens       int   `json:"opens"`
	// OpensFrom is device when the phone counts its own opens, seen when it's the launches the host noticed.
	OpensFrom  string `json:"opens_from"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
	CheckedAt  int64  `json:"checked_at"`
}

// Phone is a real phone projects.run_app can put an app on, by its id.
type Phone struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Model    string           `json:"model,omitempty"`
	Platform screens.Platform `json:"platform"`
	OS       screens.OS       `json:"os"`
	Form     screens.Form     `json:"form"`
	// Status is ready, unreachable, developer_mode (an iPhone's is off) or
	// unauthorized (an Android phone hasn't allowed debugging from this host).
	Status screens.PhoneStatus `json:"status"`
}

func (s *Service) phonesNow() []Phone {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Phone
	for _, p := range s.phones {
		out = append(out, Phone{p.ID, p.Name, p.Model, p.Platform, p.OS, p.Form, p.Status})
	}
	return out
}

// phone is the phone with that id, nil when it's no phone's.
func (s *Service) phone(id string) *screens.Handset {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.phones {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

// keepPhones is a check's phones, with those it no longer found as unreachable, the ready ones first.
func (s *Service) keepPhones(found []screens.Handset) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.phones {
		// One waiting to be allowed is known by another id once it is.
		if p.Status != screens.PhoneUnauthorized && !slices.ContainsFunc(found, func(f screens.Handset) bool { return f.ID == p.ID }) {
			p.Status = screens.PhoneUnreachable
			found = append(found, p)
		}
	}
	slices.SortStableFunc(found, func(a, b screens.Handset) int {
		if ready := a.Status == screens.PhoneReady; ready != (b.Status == screens.PhoneReady) {
			if ready {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	s.phones = found
}

// App is one of the project's apps and the phones it's on.
type App struct {
	project.App
	Devices []Device `json:"devices,omitempty"`
	// RunOn is where projects.run_app can build and open it, on any simulator,
	// emulator or phone there, whether or not the app has been on it.
	RunOn []Target `json:"run_on,omitempty"`
}

// Target is one platform an app runs on, and the app's id there.
type Target struct {
	Platform screens.Platform `json:"platform"`
	AppID    string           `json:"app_id"`
	// Configurations is what projects.run_app takes as configuration there: Debug and Release, or the project's own.
	Configurations []string `json:"configurations,omitempty"`
}

// Store keeps the counts.
type Store interface {
	ObserveApp(store.AppDevice) error
	AppDevices(kind string, ids []string) ([]store.AppDevice, error)
}

// phoneCheck is one project's latest check of the phones and emulators.
type phoneCheck struct {
	started time.Time
	running bool
	again   bool // asked for while running, by something newer than it
}

// idsOn is the IDs of the apps that run on one of platforms.
func idsOn(apps []project.App, platforms ...string) []string {
	var ids []string
	for _, a := range apps {
		if slices.ContainsFunc(platforms, func(p string) bool { return slices.Contains(a.Platforms, p) }) {
			ids = append(ids, a.IDs...)
		}
	}
	return ids
}

// countSims adds each install's builds and opens, keeping any it hasn't seen.
func (s *Service) countSims(sims []screens.Install, ids []string) error {
	kept, err := s.counted(ids)
	if err != nil {
		return err
	}
	changed := false
	for _, in := range sims {
		row := store.AppDevice{DeviceID: in.Screen.ID, AppID: in.BundleID, Kind: store.OnSimulator, Platform: string(in.Screen.Platform), DeviceName: in.Screen.Name,
			Install: strconv.FormatInt(in.InstalledAt, 10), LastBuildAt: in.InstalledAt, OpensFrom: store.OpensSeen,
			LastUsedAt: in.LaunchedAt, CheckedAt: time.Now().UnixMilli()}
		if in.LaunchedAt > 0 {
			row.Launch = strconv.FormatInt(in.LaunchedAt, 10)
		}
		if k, ok := kept[[2]string{row.DeviceID, row.AppID}]; ok && k.Install == row.Install && (row.Launch == "" || k.Launch == row.Launch) {
			continue
		}
		if err := s.d.Store.ObserveApp(row); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		if kept, err = s.counted(ids); err != nil {
			return err
		}
	}
	for i := range sims {
		k := kept[[2]string{sims[i].Screen.ID, sims[i].BundleID}]
		sims[i].Builds, sims[i].Opens = k.Builds, k.Opens
	}
	return nil
}

// installs is the apps on simulators, counted, and on emulators as last
// checked, newest install first. A read that fails costs only its own.
func (s *Service) installs(ctx context.Context, apps []project.App) []screens.Install {
	ids := idsOn(apps, "ios")
	out, err := s.d.Sims(ctx, ids)
	if err != nil {
		s.d.Log.Warn("hints: simulators not read", "err", err)
		out = []screens.Install{}
	}
	if err := s.countSims(out, ids); err != nil {
		s.d.Log.Warn("hints: simulators not counted", "err", err)
	}
	rows, err := s.d.Store.AppDevices(store.OnSimulator, idsOn(apps, "android"))
	if err != nil {
		s.d.Log.Warn("hints: emulators not read", "err", err)
	}
	for _, r := range rows {
		if r.Platform != string(screens.PlatformAndroid) {
			continue
		}
		screen, ok := screens.Emulator(r.DeviceID)
		if !ok {
			continue
		}
		name := r.AppID
		if i := slices.IndexFunc(apps, func(a project.App) bool {
			return slices.Contains(a.Platforms, "android") && slices.Contains(a.IDs, r.AppID)
		}); i >= 0 {
			name = apps[i].Name
		}
		out = append(out, screens.Install{Screen: screen, BundleID: r.AppID, App: name, InstalledAt: r.LastBuildAt,
			Configuration: r.Configuration, Builds: r.Builds, Opens: r.Opens})
	}
	slices.SortStableFunc(out, func(a, b screens.Install) int { return cmp.Compare(b.InstalledAt, a.InstalledAt) })
	return out
}

func (s *Service) counted(ids []string) (map[[2]string]store.AppDevice, error) {
	rows, err := s.d.Store.AppDevices(store.OnSimulator, ids)
	out := make(map[[2]string]store.AppDevice, len(rows))
	for _, r := range rows {
		out[[2]string{r.DeviceID, r.AppID}] = r
	}
	return out, err
}

// withPhones is apps with the phones each is on, as last checked.
func (s *Service) withPhones(apps []project.App) ([]App, error) {
	rows, err := s.d.Store.AppDevices(store.OnPhone, idsOn(apps, "ios", "android"))
	out := make([]App, len(apps))
	for i, a := range apps {
		out[i].App = a
		for _, r := range rows {
			if !slices.Contains(a.IDs, r.AppID) || !slices.Contains(a.Platforms, r.Platform) {
				continue
			}
			out[i].Devices = append(out[i].Devices, Device{ID: r.DeviceID, Name: r.DeviceName, Platform: screens.Platform(r.Platform),
				AppID: r.AppID, Version: r.Version, Configuration: r.Configuration, Builds: r.Builds, LastBuildAt: r.LastBuildAt,
				Opens: r.Opens, OpensFrom: r.OpensFrom, LastUsedAt: r.LastUsedAt, CheckedAt: r.CheckedAt})
		}
	}
	return out, err
}

// checkPhones starts a check of dir's apps on the phones, unless one ran
// within phonesEvery; fresh asks for one regardless. It answers whether one
// is running.
func (s *Service) checkPhones(dir string, apps []project.App, fresh bool) bool {
	ids := idsOn(apps, "ios", "android")
	if len(ids) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.checks[dir]
	if c == nil {
		c = &phoneCheck{}
		s.checks[dir] = c
	}
	if c.running {
		c.again = c.again || fresh
		return true
	}
	if !fresh && time.Since(c.started) < phonesEvery {
		return false
	}
	c.running, c.started = true, time.Now()
	go func() {
		for {
			s.readPhones(ids)
			s.mu.Lock()
			if !c.again {
				c.running = false
				s.mu.Unlock()
				return
			}
			c.again, c.started = false, time.Now()
			s.mu.Unlock()
		}
	}()
	return true
}

// readPhones asks the phones and running emulators about ids and keeps what they say.
func (s *Service) readPhones(ids []string) {
	ctx, cancel := context.WithTimeout(context.Background(), phonesTimeout)
	defer cancel()
	var phones []screens.Handset
	for _, p := range s.d.Phones(ctx, ids) {
		kind := store.OnPhone
		if p.Emulator {
			kind = store.OnSimulator
		} else {
			phones = append(phones, p)
			if p.Status != screens.PhoneReady {
				continue // it didn't say what it has
			}
		}
		for _, id := range ids {
			row := store.AppDevice{DeviceID: p.ID, AppID: id, Kind: kind, Platform: string(p.Platform), DeviceName: p.Name,
				OpensFrom: store.OpensSeen, CheckedAt: time.Now().UnixMilli()}
			if i := slices.IndexFunc(p.Apps, func(a screens.PhoneApp) bool { return a.ID == id }); i >= 0 {
				a := p.Apps[i]
				row.Version, row.Configuration, row.Install, row.Launch = a.Version, a.Configuration, a.Install, a.Launch
				row.LastBuildAt, row.LastUsedAt = a.InstalledAt, a.UsedAt
				if a.Opens >= 0 {
					row.Opens, row.OpensFrom = a.Opens, store.OpensDevice
				}
			}
			if err := s.d.Store.ObserveApp(row); err != nil {
				s.d.Log.Warn("hints: phone app not kept", "err", err)
			}
		}
	}
	s.keepPhones(phones)
}

// ActionEnded counts what an action in dir may have built, so two builds in a
// row are two even with nobody looking.
func (s *Service) ActionEnded(dir string) {
	go func() {
		apps := s.d.Apps(dir)
		if ids := idsOn(apps, "ios"); len(ids) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), phonesTimeout)
			defer cancel()
			if sims, err := s.d.Sims(ctx, ids); err == nil {
				if err := s.countSims(sims, ids); err != nil {
					s.d.Log.Warn("hints: simulators not counted", "err", err)
				}
			}
		}
		s.checkPhones(dir, apps, true)
	}()
}
