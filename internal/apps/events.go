package apps

import (
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/screens"
)

func init() { emit.Register(Changed{}) }

// room is the devices that listed the apps.
const room emit.Room = "apps"

// Changed is what moved since the revision before it: each app, install, build
// and phone that's new or different, whole, and those that are gone. It goes to
// the devices that called apps.list.
type Changed struct {
	Epoch    string    `json:"epoch"`
	Revision int64     `json:"revision"`
	Apps     []App     `json:"apps,omitempty"`
	Installs []Install `json:"installs,omitempty"`
	Builds   []Build   `json:"builds,omitempty"`
	Phones   []Phone   `json:"phones,omitempty"`
	Removed  *Removed  `json:"removed,omitempty"`
}

func (Changed) Method() string { return "apps.changed" }

// Removed names what's gone.
type Removed struct {
	Apps     []AppRef     `json:"apps,omitempty"`
	Installs []InstallRef `json:"installs,omitempty"`
	Builds   []string     `json:"builds,omitempty"`
	Phones   []string     `json:"phones,omitempty"`
}

type AppRef struct {
	Platform screens.Platform `json:"platform"`
	ID       string           `json:"id"`
}

type InstallRef struct {
	ScreenID string `json:"screen_id"`
	AppID    string `json:"app_id"`
}

type appKey = AppRef

func (a App) key() AppRef          { return AppRef{a.Platform, a.ID} }
func (in Install) key() InstallRef { return InstallRef{in.ScreenID, in.AppID} }
func (b Build) key() string        { return b.ID }
func (p Phone) key() string        { return p.ID }
