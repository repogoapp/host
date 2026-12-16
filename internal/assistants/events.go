package assistants

import "github.com/repogoapp/host/internal/emit"

func init() {
	emit.Register(Changed{})
}

// Changed is every assistant after any of them changes, whether RepoGo or
// the user changed it; sent to every paired device.
type Changed struct {
	Assistants []Assistant `json:"assistants" wire:"array"`
}

func (Changed) Method() string { return "assistants.changed" }
