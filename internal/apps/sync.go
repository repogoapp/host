package apps

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

// lookEvery is how often the simulators are looked at while a device watches.
// A look takes a few ms, so no file watcher has to catch every way an app moves.
const lookEvery = time.Second

// source is a project's apps and how they're built, as last read.
type source struct {
	apps   []project.App
	builds project.Builds
	root   string // its repository's first commit, "" until read
}

// Watch sends each change to the devices that listed the apps, until ctx
// ends. With none it reads nothing.
func (s *Service) Watch(ctx context.Context) {
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	code, fronts := codeWatch{s: s}, followers{s: s, on: map[string]*follower{}}
	defer code.stop()
	defer fronts.going.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.moved:
		}
		if len(s.d.Events.Members(room)) == 0 {
			code.stop()
			fronts.stop()
			continue
		}
		s.sync.Lock()
		if err := s.refresh(ctx); err != nil && ctx.Err() == nil {
			s.d.Log.Warn("apps: not read", "err", err)
		}
		s.sync.Unlock()
		code.look(ctx)
		fronts.look(ctx)
		s.lookAtEmulators(ctx)
		s.checkPhones(s.projectIDs(), phonesWatched, false)
	}
}

// refresh reads what's quick to read, and sends what changed; s.sync held.
func (s *Service) refresh(ctx context.Context) error {
	builds, err := s.advance()
	if err != nil {
		return err
	}
	for _, b := range builds {
		s.addProject(b.Project, false)
	}
	sims, err := s.d.Sims(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.d.Log.Debug("apps: simulators not read", "err", err)
		sims = s.sims
	}
	if !slices.Equal(sims, s.sims) {
		if err := s.countSims(sims, s.projectIDs()); err != nil {
			return err
		}
		s.sims = sims
	}
	rows, err := s.d.Store.AllAppDevices()
	if err != nil {
		return err
	}
	next := Snapshot{Epoch: s.now.Epoch, Revision: s.now.Revision + 1, Installs: s.installsNow(sims, rows, builds), Builds: []Build{}, Phones: s.phonesNow()}
	next.Apps = s.appsNow(sims, next.Installs)
	for _, b := range builds {
		next.Builds = append(next.Builds, Build{ID: b.ID, Platform: screens.Platform(b.Platform), AppID: b.AppID, ScreenID: b.DeviceID, Path: b.Project,
			Code: b.Code, Commit: b.Commit, Branch: b.Branch, Configuration: b.Configuration, Step: Step(b.Step),
			StartedAt: b.StartedAt, InstalledAt: b.InstalledAt, EndedAt: b.EndedAt})
	}
	changed, any := difference(s.now, next)
	if !any {
		return nil
	}
	s.now = next
	for _, d := range s.d.Events.Members(room) {
		if err := s.d.Events.To(d, changed); err != nil {
			s.d.Log.Debug("apps: change not delivered", "device", d, "err", err)
		}
	}
	return nil
}

// addProject reads a project's apps, unless they already are and fresh doesn't ask again.
func (s *Service) addProject(dir string, fresh bool) {
	s.mu.Lock()
	was, known := s.projects[dir]
	s.mu.Unlock()
	if known && !fresh {
		return
	}
	src := source{apps: s.d.Apps(dir), builds: s.d.Builds(dir), root: was.root}
	// The first list has it for a project already synced; readCode asks git for the rest.
	if p, err := s.d.Store.Project(dir); err == nil && src.root == "" {
		src.root = p.RootCommit
	}
	s.mu.Lock()
	s.projects[dir] = src
	s.mu.Unlock()
}

// countSims adds each simulator install's builds and opens, keeping any it hasn't seen.
func (s *Service) countSims(sims []screens.SimApp, ids []string) error {
	rows, err := s.d.Store.AppDevices(store.OnSimulator, ids)
	if err != nil {
		return err
	}
	kept := make(map[InstallRef]store.AppDevice, len(rows))
	for _, r := range rows {
		kept[InstallRef{r.DeviceID, r.AppID}] = r
	}
	for _, in := range sims {
		if !slices.Contains(ids, in.BundleID) {
			continue
		}
		row := store.AppDevice{DeviceID: in.Screen.ID, AppID: in.BundleID, Kind: store.OnSimulator, Platform: string(in.Screen.Platform), DeviceName: in.Screen.Name,
			Install: strconv.FormatInt(in.InstalledAt, 10), LastBuildAt: in.InstalledAt, OpensFrom: store.OpensSeen,
			LastUsedAt: in.LaunchedAt, CheckedAt: time.Now().UnixMilli()}
		if in.LaunchedAt > 0 {
			row.Launch = strconv.FormatInt(in.LaunchedAt, 10)
		}
		if k, ok := kept[InstallRef{row.DeviceID, row.AppID}]; ok && k.Install == row.Install && (row.Launch == "" || k.Launch == row.Launch) {
			continue
		}
		if err := s.d.Store.ObserveApp(row); err != nil {
			return err
		}
	}
	return nil
}

// projectIDs is the IDs of the known projects' iOS and Android apps.
func (s *Service) projectIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, src := range s.projects {
		ids = append(ids, idsOn(src.apps, screens.PlatformIOS, screens.PlatformAndroid)...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// installsNow is every app on the simulators as read, and on the emulators and phones as kept.
func (s *Service) installsNow(sims []screens.SimApp, rows []store.AppDevice, builds []store.AppBuild) []Install {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := map[InstallRef]store.AppDevice{}
	for _, r := range rows {
		kept[InstallRef{r.DeviceID, r.AppID}] = r
	}
	out := []Install{}
	seen, builtAt := map[InstallRef]bool{}, map[InstallRef]int64{}
	for _, a := range sims {
		in := Install{Platform: a.Screen.Platform, AppID: a.BundleID, ScreenID: a.Screen.ID, Configuration: a.Configuration, InstalledAt: a.InstalledAt,
			Running: a.LaunchedAt > 0}
		if seen[in.key()] {
			continue // a copy the simulator hasn't cleared away
		}
		seen[in.key()] = true
		builtAt[in.key()] = a.BuiltAt
		in.OpenedAt = max(a.LaunchedAt, kept[in.key()].LastUsedAt)
		out = append(out, in)
	}
	for _, r := range rows {
		on := true
		in := Install{Platform: screens.Platform(r.Platform), AppID: r.AppID, ScreenID: r.DeviceID, Configuration: r.Configuration,
			InstalledAt: r.LastBuildAt, OpenedAt: r.LastUsedAt}
		if r.Kind == store.OnPhone {
			in.Phone = r.DeviceName
		} else {
			screen, exists := s.d.Emulator(r.DeviceID)
			if in.Platform != screens.PlatformAndroid || !exists {
				continue
			}
			on = screen.Booted()
		}
		in.Running = on && slices.Contains(s.running[r.DeviceID], r.AppID)
		out = append(out, in)
	}
	for i := range out {
		in := &out[i]
		if in.Focused = s.front[in.ScreenID] == in.AppID; in.Focused {
			in.Running = true
		}
		from := ""
		for _, b := range slices.Backward(builds) {
			if b.DeviceID == in.ScreenID && b.AppID == in.AppID && putThere(b, *in) {
				in.BuildID, from = b.ID, b.Code
				break
			}
		}
		s.compareLocked(in, from, builtAt[in.key()])
	}
	return out
}

const (
	// installSlack is how far a device's time for an install may sit outside its build's own.
	installSlack = 5 * time.Second
	// phoneSlack is the same for an iPhone, whose installs are timed by the check that finds them.
	phoneSlack = time.Minute
)

// putThere is whether b made the install: it went there while b was installing.
func putThere(b store.AppBuild, in Install) bool {
	if b.InstallingAt == 0 || in.InstalledAt < b.InstallingAt-installSlack.Milliseconds() {
		return false
	}
	end, slack := cmp.Or(b.InstalledAt, b.EndedAt), installSlack
	if in.Phone != "" && in.Platform == screens.PlatformIOS {
		end, slack = b.EndedAt, phoneSlack
	}
	return end == 0 || in.InstalledAt <= end+slack.Milliseconds()
}

// compareLocked fills in the projects in is current and stale in. from is the
// code of the build that made it, "" for one made elsewhere, as by Xcode.
func (s *Service) compareLocked(in *Install, from string, builtAt int64) {
	for _, path := range slices.Sorted(maps.Keys(s.projects)) {
		src := s.projects[path]
		i := slices.IndexFunc(src.apps, func(a project.App) bool {
			return slices.Contains(a.IDs, in.AppID) && slices.Contains(a.Platforms, string(in.Platform))
		})
		if i < 0 {
			continue
		}
		if current, known := builtFrom(s.code[codeKey(src.builds.CodeFolders(src.apps[i]))], from, builtAt, in.InstalledAt); !known {
			continue
		} else if current {
			in.CurrentIn = append(in.CurrentIn, path)
		} else {
			in.StaleIn = append(in.StaleIn, path)
		}
	}
}

// builtFrom is whether an install was built from now, by the code its build
// had, else by the clock. Code written to after the install can't be in it. Code
// written between the build and the install may be: a build with nothing to do
// installs an old binary that is current.
func builtFrom(now code, from string, builtAt, installedAt int64) (current, known bool) {
	switch {
	case now.hash == "":
		return false, false
	case from != "":
		return from == now.hash, true
	case builtAt > 0 && now.editedAt <= builtAt:
		return true, true
	}
	return false, installedAt > 0 && installedAt < now.editedAt
}

// appsNow is the installed apps, with the projects that build each, then the
// rest of those projects' apps.
func (s *Service) appsNow(sims []screens.SimApp, installs []Install) []App {
	s.mu.Lock()
	defer s.mu.Unlock()
	apps, icons := map[AppRef]*App{}, map[AppRef]string{}
	add := func(key AppRef, name, icon string) *App {
		a := apps[key]
		if a == nil {
			a = &App{Platform: key.Platform, ID: key.ID}
			apps[key] = a
		}
		a.Name = cmp.Or(a.Name, name)
		icons[key] = cmp.Or(icons[key], icon)
		return a
	}
	for _, in := range sims {
		add(AppRef{in.Screen.Platform, in.BundleID}, in.Name, in.Icon)
	}
	for _, in := range installs {
		add(AppRef{in.Platform, in.AppID}, "", "")
	}
	for path, src := range s.projects {
		for _, a := range src.apps {
			for _, platform := range []screens.Platform{screens.PlatformIOS, screens.PlatformAndroid} {
				if !slices.Contains(a.Platforms, string(platform)) {
					continue
				}
				code, main := s.code[codeKey(src.builds.CodeFolders(a))], ""
				for _, id := range a.IDs {
					key := AppRef{platform, id}
					how := configurations(src.builds, platform, id)
					if main == "" && how != nil {
						main = id
					}
					// Not on any screen, one ID is enough: the rest are its Clip's, or its other platform's.
					if apps[key] == nil && id != main {
						continue
					}
					app := add(key, a.Name, a.Icon)
					from := Source{Path: path, Folder: a.Path, Name: a.Name, Kind: a.Kind, Main: id == main,
						RootCommit: src.root, Code: code.hash, Configurations: how}
					if from.Main {
						from.Container, from.Scheme = builtWith(src.builds, platform, id)
					}
					app.Projects = append(app.Projects, from)
				}
			}
		}
	}
	s.icons = icons
	out := make([]App, 0, len(apps))
	for key, a := range apps {
		a.Name = cmp.Or(a.Name, a.ID)
		a.Icon = s.files.of(icons[key])
		slices.SortFunc(a.Projects, func(a, b Source) int { return cmp.Compare(a.Path, b.Path) })
		out = append(out, *a)
	}
	slices.SortFunc(out, func(a, b App) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Platform, b.Platform))
	})
	return out
}

// difference is what a device holding was needs to hold now, false when it already does.
func difference(was, now Snapshot) (Changed, bool) {
	c := Changed{Epoch: now.Epoch, Revision: now.Revision}
	var gone Removed
	c.Apps, gone.Apps = moved(was.Apps, now.Apps, App.key)
	c.Installs, gone.Installs = moved(was.Installs, now.Installs, Install.key)
	c.Builds, gone.Builds = moved(was.Builds, now.Builds, Build.key)
	c.Phones, gone.Phones = moved(was.Phones, now.Phones, Phone.key)
	if len(gone.Apps)+len(gone.Installs)+len(gone.Builds)+len(gone.Phones) > 0 {
		c.Removed = &gone
	}
	return c, c.Removed != nil || len(c.Apps)+len(c.Installs)+len(c.Builds)+len(c.Phones) > 0
}

func moved[T any, K comparable](was, now []T, key func(T) K) (changed []T, gone []K) {
	old := make(map[K]T, len(was))
	for _, v := range was {
		old[key(v)] = v
	}
	for _, v := range now {
		before, had := old[key(v)]
		delete(old, key(v))
		if !had || !reflect.DeepEqual(before, v) {
			changed = append(changed, v)
		}
	}
	for _, v := range was {
		if _, left := old[key(v)]; left {
			gone = append(gone, key(v))
		}
	}
	return changed, gone
}

func (s *Service) poke() {
	select {
	case s.moved <- struct{}{}:
	default:
	}
}
