package apps

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

const (
	// phonesEvery is how old a phone check may be before a list starts another.
	phonesEvery = 30 * time.Second
	// phonesWatched is the same for a device that only watches: each ask wakes the phones.
	phonesWatched = 2 * time.Minute
	// phonesTimeout bounds one check.
	phonesTimeout = 30 * time.Second
	// emulatorsEvery is how often running emulators are asked anyway, for an install that opens nothing.
	emulatorsEvery = 10 * time.Second
)

// phoneCheck is the latest check of the phones.
type phoneCheck struct {
	ids     []string // every app asked about so far
	started time.Time
	running bool
	again   bool // asked for while running, by something newer than it
}

// emulatorCheck is the latest check of the running emulators.
type emulatorCheck struct {
	readAt  time.Time
	running bool
	asked   bool
}

// ActionEnded counts what an action in dir may have built, so two builds in a
// row are two even with nobody looking.
func (s *Service) ActionEnded(dir string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), phonesTimeout)
		defer cancel()
		apps := s.d.Apps(dir)
		if ids := idsOn(apps, screens.PlatformIOS); len(ids) > 0 {
			if sims, err := s.d.Sims(ctx); err == nil {
				if err := s.countSims(sims, ids); err != nil {
					s.d.Log.Warn("apps: simulators not counted", "err", err)
				}
			}
		}
		s.checkPhones(idsOn(apps, screens.PlatformIOS, screens.PlatformAndroid), 0, true)
		s.poke()
	}()
}

// idsOn is the IDs of the apps that run on one of platforms.
func idsOn(apps []project.App, platforms ...screens.Platform) []string {
	var ids []string
	for _, a := range apps {
		if slices.ContainsFunc(platforms, func(p screens.Platform) bool { return slices.Contains(a.Platforms, string(p)) }) {
			ids = append(ids, a.IDs...)
		}
	}
	return ids
}

// checkPhones starts a check of ids on the phones and emulators when the last
// is older than every, is missing one of them, or fresh asks regardless.
func (s *Service) checkPhones(ids []string, every time.Duration, fresh bool) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &s.check
	for _, id := range ids {
		if !slices.Contains(c.ids, id) {
			c.ids, fresh = append(c.ids, id), true
		}
	}
	if c.running {
		c.again = c.again || fresh
		return
	}
	if !fresh && time.Since(c.started) < every {
		return
	}
	c.running, c.started = true, time.Now()
	go func() {
		for {
			s.mu.Lock()
			ids := slices.Clone(c.ids)
			s.mu.Unlock()
			s.readPhones(ids)
			s.poke()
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
}

// readPhones asks the phones and running emulators about ids and keeps what they say.
func (s *Service) readPhones(ids []string) {
	ctx, cancel := context.WithTimeout(context.Background(), phonesTimeout)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { s.readEmulators(ctx, ids) })
	phones := s.d.Phones(ctx, ids)
	for _, p := range phones {
		if p.Status == screens.PhoneReady { // else it didn't say what it has
			s.keepApps(p, store.OnPhone, ids)
		}
	}
	s.keepPhones(phones)
	wg.Wait()
}

// readEmulators asks the running emulators about every app on them.
func (s *Service) readEmulators(ctx context.Context, ids []string) {
	if len(s.d.RunningEmulators()) == 0 {
		return
	}
	rows, err := s.d.Store.AllAppDevices()
	if err != nil {
		s.d.Log.Warn("apps: emulators not read", "err", err)
		return
	}
	for _, e := range s.d.Emulators(ctx, ids) {
		asked := slices.Clone(ids)
		for _, a := range e.Apps {
			asked = append(asked, a.ID)
		}
		for _, r := range rows {
			if r.DeviceID == e.ID {
				asked = append(asked, r.AppID) // uninstalled, unless it's among e.Apps
			}
		}
		slices.Sort(asked)
		s.keepApps(e, store.OnSimulator, slices.Compact(asked))
	}
}

// keepApps keeps which of ids are on a phone or emulator, and which run there.
func (s *Service) keepApps(p screens.Handset, kind string, ids []string) {
	var running []string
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
			if a.Running {
				running = append(running, id)
			}
		}
		if err := s.d.Store.ObserveApp(row); err != nil {
			s.d.Log.Warn("apps: phone app not kept", "err", err)
		}
	}
	s.mu.Lock()
	s.running[p.ID] = running
	s.mu.Unlock()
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

// lookAtEmulators asks the running emulators when something there moved, or
// it has been a while, beside the caller.
func (s *Service) lookAtEmulators(ctx context.Context) {
	ids := s.projectIDs()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &s.emulator
	if c.running || !c.asked && time.Since(c.readAt) < emulatorsEvery {
		return
	}
	c.running, c.asked, c.readAt = true, false, time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(ctx, phonesTimeout)
		defer cancel()
		s.readEmulators(ctx, ids)
		s.mu.Lock()
		c.running = false
		s.mu.Unlock()
		s.poke()
	}()
}

// askEmulators has the running emulators asked at the next look.
func (s *Service) askEmulators() {
	s.mu.Lock()
	s.emulator.asked = true
	s.mu.Unlock()
	s.poke()
}

// phonesNow is the phones as last checked, those ready first.
func (s *Service) phonesNow() []Phone {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Phone{}
	for _, p := range s.phones {
		out = append(out, Phone{p.ID, p.Name, p.Platform, p.OS, p.Form, p.Status})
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
