// Package clitool is every CLI this host finds, installs, updates and signs
// in: the agents, gh and the cloud CLIs. Each is a Tool value; one Inventory
// runs them all.
package clitool

import (
	"cmp"
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/repogoapp/host/internal/clilogin"
)

// Categories group the Environment screen's sections.
const (
	CategorySourceControl = "source_control"
	CategoryAgent         = "agent"
	CategoryCloud         = "cloud"
)

// Capabilities a tool has from its Spec. Agents add their own (run, models)
// beside these; the values are wire strings the app decodes.
const (
	CapabilityInstall = "install"
	CapabilityUpdate  = "update"
	CapabilityLogin   = "login"

	// Added per install by the inventory: sign-out when the CLI has one, and
	// uninstall when the host knows how the CLI got here.
	CapabilityLogout    = "logout"
	CapabilityUninstall = "uninstall"
)

// Tool is one CLI: who it is, where it shows, and how to find, install,
// update and sign it in.
type Tool struct {
	Kind string

	// Human name on every screen: "Claude", not "claude".
	Name string

	// Category is one of the Category constants.
	Category string

	// What this host can do with the tool, sent to the app, which gates its
	// rows on them.
	Capabilities []string

	// The CLI's config directory and the file naming its signed-in account,
	// resolved per host so tests can confine them.
	Home, AccountPath string

	Spec Spec
}

// Package is one release of a CLI shipped as a whole tree.
type Package struct {
	URL string
	// SHA256 is the archive's hex digest, checked before anything is
	// unpacked; a 128-digit one is SHA-512.
	SHA256 string
	// Dir is where the tree goes, one per version so a running copy keeps its
	// helpers while the next is unpacked: ~/.local/share/codex/rust-v0.167.0.
	Dir string
	// Entry is the binary within it that ~/.local/bin/Command links: bin/codex.
	Entry string
	// Brotli is set for an archive holding Entry brotli-compressed, as
	// Entry.br (npm's platform packages of grok); it is unpacked in place.
	Brotli bool
}

// Spec is everything tool-specific about finding and maintaining one CLI.
type Spec struct {
	// AuthProbe delegates credential checks to a CLI that exposes status.
	AuthProbe func(ctx context.Context, path string) (bool, string, *Account)

	Command string

	// npm package, which is also the registry key for "what is the latest".
	Pkg string

	// GitHub repository whose latest release is the latest version, for a
	// CLI that is not on npm.
	ReleaseRepo string

	// Latest is the newest version, for a CLI that publishes it neither on
	// npm nor as a GitHub release (Antigravity's own manifest).
	Latest func(ctx context.Context) (string, error)

	// Homebrew formula, when the CLI ships one. Empty means a binary under a
	// Homebrew prefix is reported but not updated through brew.
	Formula string

	// Relative to the tool's config directory; first existing wins.
	AuthPaths []string

	// macOS keychain service to fall back to. Claude stores its credentials
	// there on a Mac and in a file everywhere else.
	Keychain string

	// Environment variables that sign the CLI in by themselves, such as an
	// API key; one set in the host's environment counts as signed in.
	AuthEnv []string

	// APIKey signs the CLI in with a key saved through Connect; nil for a
	// CLI that takes none.
	APIKey *APIKey

	// A binary at one of these paths (relative to $HOME) came from the
	// tool's own installer or release build and updates through it.
	NativePaths []string
	// LinkFrom are installs another program keeps (Codex's own installer,
	// which updates itself): found and linked into ~/.local/bin, but never
	// updated or removed from here.
	LinkFrom     []string
	NativeUpdate []string

	// The tool's own installer, run by sh; empty installs with npm or brew.
	InstallScript string
	// Its installer on Windows, run by PowerShell; empty uses npm there.
	InstallScriptWindows string

	// The tool's release build for a system, fetched into ~/.local/bin when
	// there is no installer, npm or brew; it updates the same way.
	Release func(ctx context.Context, goos, goarch string) (url, member string, err error)

	// The tool's whole release package for a system, preferred over Release:
	// a CLI whose binary needs helpers beside it (Codex's code-mode host,
	// bwrap, rg) is unpacked whole and ~/.local/bin/Command links its entry.
	Package func(ctx context.Context, goos, goarch string) (Package, error)

	// Reads the account out of the file Tool.AccountPath names, and the key
	// of its seat (see AccountKey), "" when the file names no ids.
	Account func(path string) (account *Account, key string)

	// The CLI's browser sign-in, and how to read its link out of the output.
	LoginArgs []string
	LoginEnv  []string
	LoginRead func(line string, c *clilogin.Code) bool
	// LoginStyle is how the sign-in ends: clilogin.StyleDevice (the default),
	// StylePaste or StyleCallback.
	LoginStyle string
	// LoginTTY signs in on a pseudo-terminal, for a CLI that refuses without one.
	LoginTTY bool
	// LoginPort is the localhost port a callback sign-in's CLI listens on.
	LoginPort int

	// AfterSignIn runs once a sign-in succeeds, before the phones are told.
	AfterSignIn func(ctx context.Context, path string)

	// The CLI's own sign-out, run with LoginEnv; nil when it has none.
	LogoutArgs []string
	// AfterSignOut runs once its sign-out succeeds, before it is checked.
	AfterSignOut func()

	// Accounts lists a CLI's several accounts and picks one per project;
	// nil for a CLI with one sign-in.
	Accounts AccountsProvider
}

// PreferredExecutable is the binary a one-shot runs: the native install when
// there is one, else whatever PATH finds. The native build updates itself, while
// a package-manager copy left earlier on PATH can be too old to answer at all.
func PreferredExecutable(s Spec) string {
	home, _ := os.UserHomeDir()
	return cmp.Or(nativeBinary(home, s.NativePaths), s.Command)
}

// nativeBinary is the first executable at one of paths (relative to home), or "".
func nativeBinary(home string, paths []string) string {
	if home == "" {
		return ""
	}
	for _, rel := range paths {
		// LookPath on a path adds Windows' .exe and checks it can run.
		if path, err := exec.LookPath(filepath.Join(home, rel)); err == nil {
			return path
		}
	}
	return ""
}
