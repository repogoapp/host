package apps

import (
	"context"
	"slices"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

// Run builds the app, installs it on that simulator, starting one that's
// off, or that phone, and opens it, as one of the project's action runs. An empty
// configuration is the installed build's, else the project's own default. One
// already going is answered, unless another configuration was asked for.
func (s *Service) Run(ctx context.Context, caller device.ID, path, screenID, appID, configuration string) (actions.Run, error) {
	dir, err := s.d.Paths.Contain(path)
	if err != nil {
		return actions.Run{}, err
	}
	in, phone, err := s.target(ctx, screenID, appID)
	if err != nil {
		return actions.Run{}, err
	}
	apps := s.d.Apps(dir)
	// An iOS app and an Android one can share an ID.
	a := slices.IndexFunc(apps, func(a project.App) bool {
		return slices.Contains(a.IDs, appID) && slices.Contains(a.Platforms, string(in.Screen.Platform))
	})
	if a < 0 {
		return actions.Run{}, ErrUnknownApp
	}
	asked := configuration != ""
	if configuration == "" {
		configuration = in.Configuration
	}
	how := s.d.Builds(dir)
	cmd, ok := script(how, in, phone, configuration)
	if !ok {
		return actions.Run{}, ErrCannotBuild
	}
	// Read before the build starts: an edit made during it may not be in it.
	folders := how.CodeFolders(apps[a])
	code := s.codeIn(ctx, folders)
	s.mu.Lock()
	s.code[codeKey(folders)] = code
	s.mu.Unlock()
	commit, branch := s.d.Head(ctx, dir)
	s.sync.Lock()
	defer s.sync.Unlock()
	cmd = "env " + stepsEnv + "=" + quote(s.d.Steps) + " " + cmd
	run, err := s.d.Actions.StartCommand(caller, dir, "run_app "+appID+" "+screenID, cmd)
	if err != nil {
		return actions.Run{}, err
	}
	builds, err := s.d.Store.CurrentAppBuilds()
	if err != nil {
		s.d.Log.Warn("apps: builds not read", "err", err)
	}
	if slices.ContainsFunc(builds, func(b store.AppBuild) bool { return b.ID == run.ID }) {
		// It was going already.
		if kept, ok, err := s.d.Store.ActionRun(run.ID); asked && err == nil && ok && kept.Cmd != cmd {
			return actions.Run{}, ErrBuilding
		}
		return run, nil
	}
	if err := s.d.Store.InsertAppBuild(store.AppBuild{ID: run.ID, Platform: string(in.Screen.Platform), AppID: appID, DeviceID: screenID, Project: dir,
		Code: code.hash, Commit: commit, Branch: branch, Configuration: configuration, Step: string(StepBuilding), StartedAt: run.StartedAt}); err != nil {
		s.d.Log.Warn("apps: build not kept", "run", run.ID, "err", err)
	}
	// Sent now, so the caller holds the build before it hears its id.
	if err := s.refresh(ctx); err != nil {
		s.d.Log.Debug("apps: not read", "err", err)
	}
	if phone == nil {
		// It boots during the build. An emulator is the host's to start, not the
		// run's, so stopping the run leaves it on.
		go func() {
			if err := s.d.Boot(context.WithoutCancel(ctx), screenID); err != nil {
				s.d.Log.Warn("apps: simulator not started", "screen", screenID, "err", err)
			}
		}()
	}
	return run, nil
}

// target is where Run puts the app, with what's known of the copy there now.
// phone is set when it's a real one.
func (s *Service) target(ctx context.Context, screenID, appID string) (in screens.Install, phone *screens.Handset, err error) {
	in.BundleID = appID
	kind := store.OnSimulator
	if phone = s.phone(screenID); phone != nil {
		in.Screen, kind = screens.Screen{ID: phone.ID, Name: phone.Name, Platform: phone.Platform}, store.OnPhone
	} else if screen, ok := s.d.Simulator(ctx, screenID); ok {
		in.Screen = screen
		sims, err := s.d.Sims(ctx)
		if i := slices.IndexFunc(sims, func(a screens.SimApp) bool { return a.Screen.ID == screenID && a.BundleID == appID }); i >= 0 {
			in = sims[i].Install
		}
		return in, nil, err
	} else if in.Screen, ok = s.d.Emulator(screenID); !ok {
		kept, err := s.d.Store.AppDevices(store.OnPhone, []string{appID})
		if err == nil && slices.ContainsFunc(kept, func(r store.AppDevice) bool { return r.DeviceID == screenID }) {
			return in, nil, ErrPhoneAway
		}
		return in, nil, screens.ErrUnknown
	}
	rows, err := s.d.Store.AppDevices(kind, []string{appID})
	if i := slices.IndexFunc(rows, func(r store.AppDevice) bool { return r.DeviceID == screenID }); i >= 0 {
		in.Configuration = rows[i].Configuration
	}
	return in, phone, err
}

// configurations is what Run takes as configuration for a platform's app:
// Debug and Release, or the project's own. Nil when it doesn't say how to build it.
func configurations(builds project.Builds, platform screens.Platform, id string) []string {
	if _, ok := script(builds, screens.Install{Screen: screens.Screen{Platform: platform}, BundleID: id}, nil, ""); !ok {
		return nil
	}
	if platform == screens.PlatformIOS {
		return append([]string{}, builds.Configurations(id)...)
	}
	return []string{"Debug", "Release"} // every Android module has these
}
