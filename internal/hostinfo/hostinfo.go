// Package hostinfo reports host health and available releases.
package hostinfo

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/release"
)

// Status is this running host's health. Whether a newer release is out is
// Release, which host.setup carries.
type Status struct {
	// HostID is this host's device identity, the id phones pair with; it
	// tells one host apart when it's reached by two names. Optional on the
	// wire: an older host doesn't send it.
	HostID string `json:"host_id,omitempty"`
	// Name is what this host is called: the name a device gave it, else
	// DefaultName. Optional, as HostID.
	Name string `json:"name,omitempty"`
	// DefaultName is the machine's own name, what Name falls back to, so a
	// phone's name field shows it as its placeholder.
	DefaultName string `json:"default_name,omitempty"`
	Version     string `json:"version"`
	HostVersion string `json:"host_version,omitempty"`
	// Install is how this host came to run (release.Install): "app" inside
	// the desktop app, "cli" a release on its own, "dev" a working tree. The
	// desktop app restarts or takes over only a host it can tell is its own.
	// Absent from an older host, which the app treats as not its own.
	Install        string `json:"install,omitempty"`
	Uptime         int64  `json:"uptime_seconds"`
	RelayConnected bool   `json:"relay_connected"`
	// UpdateFailed says why the last update was rolled back, for a phone
	// waiting on a restart.
	UpdateFailed string `json:"update_failed,omitempty"`
	// UpdateWaiting is a host the desktop app has replaced on disk, still
	// running until its work ends; host.update with now restarts it at once.
	UpdateWaiting *hostupdate.Waiting `json:"update_waiting,omitempty"`
	// Absent off macOS, and until the host has read the battery once.
	Battery *power.Battery `json:"battery,omitempty"`
	// Absent when the home volume can't be read.
	Storage *Storage `json:"storage,omitempty"`
	// What kind of machine this is; absent only when the startup read
	// hasn't finished in time.
	Device  *Device `json:"device,omitempty"`
	Network Network `json:"network"`
	// TLS is the key phones pin to reach this host.
	TLS *TLSKey `json:"tls,omitempty"`
	// Capabilities are what a phone may ask of this host, such as
	// CapabilitySchedules; a phone filters its pickers on them.
	Capabilities []string `json:"capabilities,omitempty"`
}

// The capabilities a host reports. Schedules need a host that stays up to run
// on time, which a bounded session doesn't; usage is the agents' history;
// devices are the phones paired with it, which every host lists and revokes.
const (
	CapabilityDevices   = "devices"
	CapabilitySchedules = "schedules"
	CapabilityUsage     = "usage"
	// CapabilityUsageProjects is a host whose usage.history takes a cwd and
	// answers for that project alone. An older one ignores the param and
	// answers for everything, so the phone asks only a host reporting this.
	CapabilityUsageProjects = "usage_projects"
	// CapabilityUsageRepos is a host whose usage.history takes a root_commit
	// and answers for every checkout of that repository it has.
	CapabilityUsageRepos = "usage_repos"
	// CapabilityUsageTime is a host that stores devices' screen time
	// (usage.record_time) and answers usage.time.
	CapabilityUsageTime = "usage_time"
	// CapabilityUsageTimeLocal is a host whose usage.record_time takes an
	// app's on this machine too (the desktop app, with the local token). An
	// older one takes paired devices' alone, so the desktop sends its own
	// machine's time only to a host reporting this.
	CapabilityUsageTimeLocal = "usage_time_local"
	// CapabilityAgentTime is a host whose usage.time includes agents' work.
	CapabilityAgentTime = "agent_time"
	// CapabilityTrash is a host that moves deleted files and projects to the
	// Trash rather than deleting them for good.
	CapabilityTrash = "trash"
	// CapabilityApprovals is a host that asks the user questions through
	// approvals.list, approvals.answer and approvals.changed.
	CapabilityApprovals = "approvals"
	// CapabilitySubscribeCursor is a host whose chats.subscribe takes tail and
	// have and answers with the page, the chat's row and reset. An older one
	// would ignore them and push every row from since_index, so the phone
	// sends them only here.
	CapabilitySubscribeCursor = "subscribe_cursor"
	// CapabilityChatAgent means chats.send honors the agent picked by the device.
	CapabilityChatAgent = "chat_send_agent"
	// CapabilityMultiSubscribe is a host that keeps several live chats for one
	// device: chats.subscribe takes multi and chats.unsubscribe a chat_id. An
	// older one ignores both, so its windows would take the chat from each other.
	CapabilityMultiSubscribe = "multi_subscribe"
	// CapabilityScreensChanged is a host that sends screens.changed. An older
	// one's screens move unsaid, so the phone asks for the list on a timer.
	CapabilityScreensChanged = "screens_changed"
	// CapabilityStreamAudioOnly is a host whose /stream takes audio_only: a
	// call to the Mac, its sound out and the phone's mic in, with no picture,
	// no Screen Sharing sign-in and no password. An older one ignores the
	// flag and sends the screen.
	CapabilityStreamAudioOnly = "stream_audio_only"
	// CapabilityAgentTurnRows is a host that saves an agent_turn row where an
	// agent began a turn no one prompted (a background task reporting back),
	// so a device can seat that turn as its own reply before the row lands.
	CapabilityAgentTurnRows = "agent_turn_rows"
	// CapabilityAttachments is a host whose chats.attachments lists a chat's
	// files with their thumbnails, for its gallery.
	CapabilityAttachments = "chat_attachments"
	// CapabilityScreens is a host with live screens to show: its display on a
	// Mac, simulators with Xcode, emulators with the Android SDK. screens.*
	// lists, boots and stops them, and a /stream shows one.
	CapabilityScreens = "screens"
	// CapabilitySwiftPreview requires a local compiler and the Catalyst SDK.
	CapabilitySwiftPreview = "swiftui_preview"
	// CapabilityPairInvite is a host whose pair.invite gives a paired device
	// a code to pair another with.
	CapabilityPairInvite = "pair_invite"
	// CapabilityHosts is a host that finds the other hosts it reaches over
	// SSH (hosts.list) and lets a device switch each on for its agents
	// (hosts.authorize).
	CapabilityHosts = "hosts"
	// CapabilityAskWrites is a host whose plugins.call and mcp.call take
	// ask: "writes" and answer CONFIRM before anything that isn't a read. The
	// phone's voice agent sends it only here; on an older host it asks the
	// user before every call, reads included.
	CapabilityAskWrites = "ask_writes"
	// CapabilityForkAfterTurn is a host whose chats.send takes fork_after_turn
	// and a fork with no message. An older one ignores the first, so the copy
	// would have the whole chat.
	CapabilityForkAfterTurn = "fork_after_turn"
	// CapabilityForkCwd is a host whose chats.send takes fork_cwd. An older one
	// ignores it and runs the copy in the chat's own folder.
	CapabilityForkCwd = "fork_cwd"
	// CapabilityStartWorktree is a host whose chats.start takes worktree. An
	// older one ignores it and runs the chat in the project folder, so a
	// device offers the choice only here.
	CapabilityStartWorktree   = "start_worktree"
	CapabilityWorktreeChanges = "worktree_changes"
)

// Battery is the machine's last power reading.
type Battery interface {
	Battery() (power.Battery, bool)
}

type Deps struct {
	// HostID is what Status reports as host_id.
	HostID string
	// DefaultName is the machine's own name: device.Label.
	DefaultName string
	// SavedName is the name a device gave this host, "" for none: store.HostName.
	SavedName func() string
	// SaveName saves a device's name for this host, "" clearing it: store.SetHostName.
	SaveName func(string) error
	// NameChanged tells every device a rename or a clear: the host's emitter.
	NameChanged func(NameChanged)
	Power       Battery
	// Relay reports whether the relay link is attached; false on a host without one.
	Relay func() bool
	// LooksForUpdates reports whether Release may ask for a newer one: the
	// updates option.
	LooksForUpdates func() bool
	// UpdateFailed is why the last update was rolled back, reported until the host restarts.
	UpdateFailed string
	// UpdateWaiting is hostupdate.Updater.Waiting; nil reports none.
	UpdateWaiting func() *hostupdate.Waiting
	// Trash is whether deleted files and projects go to the Trash: files.TrashDir.
	Trash bool
	// Screens reports whether this machine can have live screens:
	// screens.Supported. Nil reports none.
	Screens func() bool
	// SwiftPreview checks the selected toolchain on supported Macs.
	SwiftPreview func() bool
	// ReadDevice reads what kind of machine this is, once; nil is the system's.
	ReadDevice func() Device
	// TLSKey is the key phones pin now; nil reports none.
	TLSKey func() *TLSKey
}

// deviceWait is how long host.status waits on the startup device read, so a
// phone that connects as the host starts still gets its icon.
const deviceWait = 2 * time.Second

type Service struct {
	d       Deps
	started time.Time
	mu      sync.Mutex
	latest  string
	checked time.Time
	failed  string

	port        int
	tailnetIP   string
	tailnetPort int
	lanIP       string
	lanPort     int

	device     *Device
	deviceRead chan struct{}

	capabilities      []string
	capabilitiesReady chan struct{}

	// renaming holds one rename from its save to its event, so two that
	// cross tell devices the name that was saved last.
	renaming sync.Mutex
}

func New(d Deps) *Service {
	s := &Service{d: d, started: time.Now(), deviceRead: make(chan struct{}), capabilitiesReady: make(chan struct{})}
	go func() {
		s.capabilities = discoverCapabilities(d)
		close(s.capabilitiesReady)
	}()
	read := d.ReadDevice
	if read == nil {
		read = readDevice
	}
	go func() {
		device := read()
		s.mu.Lock()
		s.device = &device
		s.mu.Unlock()
		close(s.deviceRead)
	}()
	return s
}

// Release is this host's build and whether a newer one is out, in the fields
// an agent's install reports its own.
type Release struct {
	Version string `json:"version"`
	Latest  string `json:"latest,omitempty"`
	// current | behind | unknown: unknown until a check succeeds, and always
	// for a development build.
	Status string `json:"status"`
	// CanUpdate is false for a development build, which host.update refuses.
	CanUpdate   bool   `json:"can_update"`
	UpdateError string `json:"update_error,omitempty"`
	// UpdateFailed says why the last update was rolled back.
	UpdateFailed string `json:"update_failed,omitempty"`
}

// releaseCheckEvery keeps a new release showing soon after it ships, well
// inside GitHub's 60 unauthenticated requests an hour.
const releaseCheckEvery = 10 * time.Minute

// Release checks GitHub at most every releaseCheckEvery and outside the lock;
// a failed check is reported in the release rather than failing it.
//
// A host inside the desktop app carries the app's version and checks the
// app's feed; host.update hands the update to the app.
func (s *Service) Release(ctx context.Context) Release {
	canUpdate, latestOf := release.Version != "dev" && release.Repository != "", release.Latest
	if release.InApp() != "" {
		canUpdate, latestOf = release.Version != "dev", release.LatestApp
	}
	s.mu.Lock()
	due := canUpdate && time.Since(s.checked) > releaseCheckEvery && s.d.LooksForUpdates()
	if due {
		s.checked = time.Now()
	}
	s.mu.Unlock()
	if due {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		latest, err := latestOf(ctx)
		cancel()
		s.mu.Lock()
		if err != nil {
			s.failed = err.Error()
		} else {
			s.latest, s.failed = latest.Version, ""
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Release{
		Version:      release.Version,
		Latest:       s.latest,
		Status:       "unknown",
		CanUpdate:    canUpdate,
		UpdateError:  s.failed,
		UpdateFailed: s.d.UpdateFailed,
	}
	switch {
	case !out.CanUpdate || out.Latest == "":
	case release.Newer(out.Latest, out.Version):
		out.Status = "behind"
	default:
		out.Status = "current"
	}
	return out
}

// Status is the host as it runs now; it asks nothing over the network.
// TLSKey is the host's TLS key as phones pin it: its SPKI hash in hex, and the
// counter a rotation raises.
type TLSKey struct {
	SPKI    string `json:"spki_sha256"`
	Counter int64  `json:"counter"`
}

// Name is what this host is called: the name a device gave it, else the
// machine's own. Everything that tells a device or another host the name
// calls this.
func (s *Service) Name() string {
	if name := s.d.SavedName(); name != "" {
		return name
	}
	return s.d.DefaultName
}

func (s *Service) Status() Status {
	local := localNetwork()
	storage, hasStorage := homeStorage()
	select {
	case <-s.deviceRead:
	case <-time.After(deviceWait):
	}
	<-s.capabilitiesReady
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Status{
		HostID:         s.d.HostID,
		Name:           s.Name(),
		DefaultName:    s.d.DefaultName,
		Version:        release.Version,
		HostVersion:    release.HostVersion(),
		Install:        release.Install(),
		Uptime:         int64(time.Since(s.started).Seconds()),
		UpdateFailed:   s.d.UpdateFailed,
		RelayConnected: s.d.Relay(),
		Network:        s.network(local),
	}
	if s.d.UpdateWaiting != nil {
		out.UpdateWaiting = s.d.UpdateWaiting()
	}
	if s.d.TLSKey != nil {
		out.TLS = s.d.TLSKey()
	}
	if b, ok := s.d.Power.Battery(); ok {
		out.Battery = &b
	}
	if hasStorage {
		out.Storage = &storage
	}
	if s.device != nil {
		device := *s.device
		out.Device = &device
	}
	out.Capabilities = slices.Clone(s.capabilities)
	return out
}

// ReadyCapabilities lets a hello skip discovery in progress. Only host.status waits.
func (s *Service) ReadyCapabilities() []string {
	select {
	case <-s.capabilitiesReady:
		return slices.Clone(s.capabilities)
	default:
		return nil
	}
}

func discoverCapabilities(d Deps) []string {
	var preview, screens bool
	var probes sync.WaitGroup
	if d.SwiftPreview != nil {
		probes.Go(func() { preview = d.SwiftPreview() })
	}
	if d.Screens != nil {
		probes.Go(func() { screens = d.Screens() })
	}
	probes.Wait()

	caps := []string{CapabilityDevices, CapabilityUsage, CapabilityUsageProjects, CapabilityUsageRepos,
		CapabilityUsageTime, CapabilityUsageTimeLocal, CapabilityAgentTime, CapabilitySubscribeCursor, CapabilityChatAgent, CapabilityMultiSubscribe, CapabilityStreamAudioOnly, CapabilityAgentTurnRows, CapabilityAttachments, CapabilityPairInvite, CapabilityHosts, CapabilityAskWrites, CapabilityApprovals, CapabilityForkAfterTurn, CapabilityForkCwd, CapabilityStartWorktree, CapabilityWorktreeChanges}
	if d.Trash {
		caps = append(caps, CapabilityTrash)
	}
	if preview {
		caps = append(caps, CapabilitySwiftPreview)
	}
	if screens {
		caps = append(caps, CapabilityScreens, CapabilityScreensChanged)
	}
	caps = append(caps, CapabilitySchedules)
	return caps
}
