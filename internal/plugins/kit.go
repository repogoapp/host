package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"time"
)

// kitMarker names the file in an installed kit that says which host build
// wrote it; a kit without it came from npm or a hand install.
const kitMarker = ".repogo-host"

// kitDocs are the SDK's reference and its pages' script types, which every
// installed kit carries so they match the host.
var kitDocs = []string{"README.md", "page/repogo.d.ts"}

// InstallKit puts this host's own @repogo/plugins in the plugins folder's
// node_modules, so plugins' tests and types use the kit the host runs: a
// release's bundled kit, or on a dev host (sdk) a package of the SDK's source.
// It skips a kit already this build's, does nothing without a plugins folder
// or a bundled kit, and adds zod with bun, the kit's one dependency, when missing.
func InstallKit(ctx context.Context, bun *Bun, plugins, sdk string) error {
	if info, err := os.Stat(plugins); err != nil || !info.IsDir() {
		return nil
	}
	files, err := kitFiles(sdk)
	if err != nil || len(files) == 0 {
		return err
	}
	modules := filepath.Join(plugins, "node_modules")
	// zod first: `bun add` reinstalls the folder's packages, npm's kit too.
	if _, err := os.Stat(filepath.Join(modules, "zod")); errors.Is(err, fs.ErrNotExist) {
		if err := addZod(ctx, bun, plugins); err != nil {
			return err
		}
	}
	stamp := kitStamp(files)
	target := filepath.Join(modules, "@repogo", "plugins")
	if old, err := os.ReadFile(filepath.Join(target, kitMarker)); err == nil && string(old) == stamp {
		return nil
	}
	files[kitMarker] = []byte(stamp)
	return writeKit(target, files)
}

// kitFiles is the kit to install, by path inside the package.
func kitFiles(sdk string) (map[string][]byte, error) {
	if sdk != "" {
		return sourceKit(sdk)
	}
	files := map[string][]byte{}
	err := fs.WalkDir(bundled, "runtime/kit", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := bundled.ReadFile(name)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("runtime/kit", filepath.FromSlash(name))
		files[filepath.ToSlash(rel)] = body
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		// A dev build carries no kit, as it carries no runtime.
		return nil, nil
	}
	return files, err
}

// sourceKit is a package whose entries re-export the SDK's source, which Bun
// and TypeScript both read as is: a dev host's kit, current with every edit.
func sourceKit(sdk string) (map[string][]byte, error) {
	src, err := filepath.Abs(filepath.Join(sdk, "src"))
	if err != nil {
		return nil, err
	}
	pkg, err := json.MarshalIndent(map[string]any{
		"name":    "@repogo/plugins",
		"version": "0.0.0-dev",
		"type":    "module",
		"exports": map[string]string{".": "./index.ts", "./testing": "./testing.ts"},
		"types":   "./index.ts",
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	entry := func(file string) []byte {
		quoted, _ := json.Marshal(filepath.ToSlash(filepath.Join(src, file)))
		return fmt.Appendf(nil, "// The SDK's source on this dev host, written by the host.\nexport * from %s;\n", quoted)
	}
	files := map[string][]byte{
		"package.json": append(pkg, '\n'),
		"index.ts":     entry("index.ts"),
		"testing.ts":   entry("testing.ts"),
	}
	// What agents are told to read beside the kit (clientprompt's apps.md).
	for _, doc := range kitDocs {
		if files[doc], err = os.ReadFile(filepath.Join(sdk, filepath.FromSlash(doc))); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// kitStamp names a kit by its contents.
func kitStamp(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintf(h, "%s %d\n", name, len(files[name]))
		h.Write(files[name])
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// writeKit stages the kit beside target and swaps it in, so a test never
// loads half of one; whatever was there (npm's copy, a link) goes.
func writeKit(target string, files map[string][]byte) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".plugins-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for name, body := range files {
		file := filepath.Join(stage, filepath.FromSlash(path.Clean(name)))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, body, 0o644); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return os.Rename(stage, target)
}

// addZod installs zod into the plugins folder, as `bun add` would have with
// the kit from npm.
func addZod(ctx context.Context, bunner *Bun, plugins string) error {
	bun, err := bunner.Path(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bun, "add", "zod@^4")
	cmd.Dir = plugins
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bun add zod: %w: %s", err, out)
	}
	return nil
}
