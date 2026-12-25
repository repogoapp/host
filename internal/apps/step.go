package apps

import (
	"cmp"
	"os"
	"path/filepath"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/store"
)

// stepsEnv names the folder a build marks its steps in: an empty file each,
// so its time is the step's, and a build that outlives this host still says
// how it went.
const stepsEnv = "REPOGO_STEPS"

// markStep defines step in a build's script; run by hand, it does nothing.
const markStep = `step() { [ -z "$` + stepsEnv + `" ] || : > "$` + stepsEnv + `/$` + actions.RunIDEnv + `.$1"; }`

var markedSteps = []Step{StepInstalling, StepOpening, StepDone}

// advance is the current builds, each running one brought up to date.
func (s *Service) advance() ([]store.AppBuild, error) {
	builds, err := s.d.Store.CurrentAppBuilds()
	if err != nil {
		return nil, err
	}
	for i, was := range builds {
		if was.EndedAt != 0 {
			continue
		}
		run, kept, err := s.d.Store.ActionRun(was.ID)
		if err != nil {
			return nil, err
		}
		at := map[Step]int64{}
		for _, step := range markedSteps {
			if info, err := os.Stat(s.stepFile(was.ID, step)); err == nil {
				at[step] = info.ModTime().UnixMilli()
			}
		}
		b := advanced(was, at, run, kept && run.Status == store.RunRunning)
		if b == was {
			continue
		}
		if err := s.d.Store.UpdateAppBuild(b); err != nil {
			return nil, err
		}
		if builds[i] = b; b.EndedAt != 0 {
			for _, step := range markedSteps {
				_ = os.Remove(s.stepFile(b.ID, step))
			}
		}
	}
	return builds, nil
}

func (s *Service) stepFile(id string, step Step) string {
	return filepath.Join(s.d.Steps, id+"."+string(step))
}

// advanced is b with the steps it has marked, ended once its run has.
func advanced(b store.AppBuild, at map[Step]int64, run store.ActionRun, running bool) store.AppBuild {
	b.InstallingAt, b.InstalledAt = at[StepInstalling], at[StepOpening]
	switch {
	case !running && at[StepDone] > 0:
		b.Step = string(StepDone)
	case !running && run.Status == store.RunStopped:
		b.Step = string(StepStopped)
	case !running:
		b.Step = string(StepFailed)
	case b.InstalledAt > 0:
		b.Step = string(StepOpening)
	case b.InstallingAt > 0:
		b.Step = string(StepInstalling)
	}
	if !running {
		b.EndedAt = cmp.Or(run.EndedAt, at[StepDone], time.Now().UnixMilli())
	}
	return b
}
