// Package projects is the `projects.*` methods: the project list, adding and
// creating projects, and the user's marks on them.
package projects

import (
	"context"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/hints"
	projectcore "github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/projectsync"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

type Deps struct {
	Projects *projectcore.Service
	// Self stamps every listed project, because a phone holds more than one host's.
	Self  device.ID
	Store *store.Store
	// Sync recomputes the project set; a list asks it for a pass.
	Sync *projectsync.Syncer
	// Files makes a folder a project root; containment lives there.
	Files *files.Service
	// Hints is a project's sims, ports and last actions.
	Hints *hints.Service
}

type AddParams struct {
	Path string `json:"path"`
}

type DeleteParams struct {
	Path string `json:"path"`
}

type CreateParams struct {
	Name string `json:"name"`

	// Parent is a folder the picker can show; empty makes it under ~/RepoGo.
	Parent string `json:"parent"`
}

type DetectIconParams struct {
	Path        string `json:"path"`
	IfNoneMatch string `json:"if_none_match"`
}

type HintsParams struct {
	Path string `json:"path" doc:"The project's folder"`
}

type RunAppParams struct {
	Path     string `json:"path" doc:"The project's folder"`
	ScreenID string `json:"screen_id" doc:"The simulator or emulator, as screens.list gives it, or the phone, as projects.hints does"`
	AppID    string `json:"app_id" doc:"The app's id there, as projects.hints gives it"`
	// Configuration is one of the project's; empty is the installed build's, else the project's default.
	Configuration string `json:"configuration,omitempty"`
}

type RunAppResult struct {
	Run actions.Run `json:"run"`
}

type ListResult struct {
	Projects []store.Project `json:"projects" wire:"array"`
}

type RenameParams struct {
	Path string `json:"path"`
	// Blank clears the rename, back to the repository or folder name.
	Name string `json:"name"`
	// When the user renamed it, in ms. A phone stamps every checkout's write
	// with the same time; 0 is now, for an agent's call.
	UpdatedAt int64 `json:"updated_at,omitempty"`
}

type PinParams struct {
	Path   string `json:"path"`
	Pinned bool   `json:"pinned"`
	// When the user pinned or unpinned it, in ms; 0 is now, as for a rename.
	UpdatedAt int64 `json:"updated_at,omitempty"`
}

// Remote-reachable: every project listed is a folder fs.* would already serve.
func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "projects.list", d.list, rpc.MCP, rpc.Tool("The projects on this environment, with each one's folder "+
		"(the cwd chats take), name, pin and changed files."), rpc.Read, rpc.LiveOn("projects.changed"))
	rpc.Add(r, "projects.detect_icon", d.detectIcon)
	// hints is what helps the user pick a project back up beside its chat:
	// the simulators holding its apps, its running dev servers, its last actions.
	rpc.Add(r, "projects.hints", d.hints)
	// run_app builds one of the project's apps, installs it on a simulator or
	// emulator, starting one that's off, or a phone, and opens it. hints' run_on says which can. It answers once started: actions.output has its log,
	// actions.stop ends it and actions.changed says when it did.
	rpc.Add(r, "projects.run_app", d.runApp)
	// The user's marks on a listed project. Each answers the project's row and,
	// when it was written, sends it to every other device as projects.changed;
	// one older than what the host holds is ignored.
	rpc.Add(r, "projects.rename", d.rename, rpc.MCP, rpc.Tool("Rename a project, by its folder as projects.list gives it. "+
		"A blank name clears the rename, back to the repository or folder name."), rpc.Write)
	rpc.Add(r, "projects.pin", d.pin, rpc.MCP, rpc.Tool("Pin a project, or unpin it, by its folder as projects.list gives it."), rpc.Write)
	// add is the folder picker's Select, making a folder it could only see a root.
	// add and create answer the new project's row, listed at once.
	rpc.Add(r, "projects.add", d.add)
	rpc.Add(r, "projects.create", d.create)
	// delete moves the folder to the Trash, or deletes it on a host with none
	// (host.status leaves out "trash"); the phone asks for its name first.
	rpc.Add(r, "projects.delete", d.delete)
}

func (d Deps) list(_ context.Context, _ rpc.Caller, _ rpc.None) (ListResult, error) {
	// Answers from the table rather than waiting on a sweep, which reads every
	// project folder; a project that appeared since arrives as projects.changed.
	d.Sync.Nudge()
	projects, err := d.Store.ListProjects(string(d.Self))
	return ListResult{Projects: projects}, err
}

func (d Deps) hints(ctx context.Context, _ rpc.Caller, a HintsParams) (hints.Hints, error) {
	return d.Hints.Project(ctx, a.Path)
}

func (d Deps) runApp(ctx context.Context, c rpc.Caller, a RunAppParams) (RunAppResult, error) {
	run, err := d.Hints.RunApp(ctx, c.Device, a.Path, a.ScreenID, a.AppID, a.Configuration)
	return RunAppResult{Run: run}, err
}

func (d Deps) rename(_ context.Context, _ rpc.Caller, a RenameParams) (store.Project, error) {
	row, written, err := d.Store.Rename(a.Path, a.Name, stampOrNow(a.UpdatedAt))
	return d.marked(row, written, err)
}

func (d Deps) pin(_ context.Context, _ rpc.Caller, a PinParams) (store.Project, error) {
	row, written, err := d.Store.SetPinned(a.Path, a.Pinned, stampOrNow(a.UpdatedAt))
	return d.marked(row, written, err)
}

// stampOrNow is a mark's time: the device's, or now for a call without one.
func stampOrNow(updatedAt int64) int64 {
	if updatedAt > 0 {
		return updatedAt
	}
	return time.Now().UnixMilli()
}

// marked answers a row the user marked, stamped as listed, and announces it
// when the mark was written.
func (d Deps) marked(row store.Project, written bool, err error) (store.Project, error) {
	if err != nil {
		return store.Project{}, err
	}
	if written {
		d.Sync.Announce(row)
	}
	row.HostID = string(d.Self)
	return row, nil
}

func (d Deps) detectIcon(ctx context.Context, _ rpc.Caller, a DetectIconParams) (projectcore.Icon, error) {
	return d.Projects.DetectIcon(ctx, a.Path, a.IfNoneMatch)
}

func (d Deps) add(ctx context.Context, _ rpc.Caller, a AddParams) (store.Project, error) {
	path, err := d.Files.AddProject(a.Path)
	return d.listed(ctx, path, err)
}

func (d Deps) create(ctx context.Context, _ rpc.Caller, a CreateParams) (store.Project, error) {
	path, err := d.Files.NewProject(a.Parent, a.Name)
	return d.listed(ctx, path, err)
}

// listed makes a pass now rather than at the next nudge, so the new folder's
// row exists to answer and every device hears it as projects.changed. A folder
// already listed was picked again, which moves its used_at: that row goes out here.
func (d Deps) listed(ctx context.Context, path string, err error) (store.Project, error) {
	if err != nil {
		return store.Project{}, err
	}
	_, lookup := d.Store.Project(path)
	wasListed := lookup == nil
	d.Sync.Once(ctx)
	row, err := d.Store.Project(path)
	if wasListed {
		return d.marked(row, true, err)
	}
	if err != nil {
		return store.Project{}, err
	}
	row.HostID = string(d.Self)
	return row, nil
}

func (d Deps) delete(_ context.Context, _ rpc.Caller, a DeleteParams) (rpc.Ack, error) {
	if _, err := d.Store.Project(a.Path); err != nil {
		return rpc.Ack{}, err
	}
	if err := d.Files.DeleteProject(a.Path); err != nil {
		return rpc.Ack{}, err
	}
	if err := d.Store.ForgetMarks(a.Path); err != nil {
		return rpc.Ack{}, err
	}
	// The pass finds the folder gone and sends its removal to every device.
	d.Sync.Nudge()
	return rpc.OK, nil
}
