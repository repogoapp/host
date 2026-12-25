package project

import (
	"path/filepath"
	"slices"
	"strings"
)

// App is one app a project holds that can be run.
type App struct {
	// Name is the one shown under its icon, else its target's, folder's or package's.
	Name string `json:"name"`
	// Kind is what it's built with: swift, android, expo, react-native, electron, tauri, next, nuxt,
	// sveltekit, astro, remix, react-router, tanstack-start, angular, gatsby, react, vite, or vite with
	// its UI library (vite-react, vite-vue). A client draws one it doesn't know as a plain app.
	Kind string `json:"kind"`
	// Platforms is where it runs: ios, macos, watchos, tvos, visionos, android, web or desktop.
	Platforms []string `json:"platforms" wire:"array"`
	// Path is its folder, absolute.
	Path string `json:"path"`
	// IDs is its bundle IDs and Android package, an App Clip's included.
	IDs []string `json:"ids,omitempty"`
	// Icon is its icon's image file, absolute; absent when it has none a client can draw.
	Icon string `json:"icon,omitempty"`

	// proj is the .xcodeproj a swift app came from, target and settings its
	// target's, configs its configurations, product the bundle it makes, X.app, and
	// packages the local Swift packages it uses, from the project's folder.
	proj     string
	target   string
	settings map[string]string
	configs  []string
	product  string
	packages []string
}

// appDepth is how far below the project Apps looks: apps/ios/X.xcodeproj is three down.
// An android folder keeps its app in one of its own, so there it looks one further.
const appDepth = 4

// notApps are folders that hold builds, dependencies and samples, never the project's own app.
var notApps = map[string]bool{
	"node_modules": true, "Pods": true, "build": true, "DerivedData": true, "vendor": true, "dist": true, "target": true,
	"out": true, "coverage": true, "_legacy": true, "fixtures": true, "testdata": true, "archive": true,
}

// Apps is every app under root, by folder. What it read is remembered, so a
// repeat only checks for changes.
func Apps(root string) []App {
	apps := foldGenerated(found(root))
	for i := range apps {
		if apps[i].Icon == "" {
			apps[i].Icon = appIcon(apps[i])
		}
	}
	slices.SortFunc(apps, func(a, b App) int { return strings.Compare(a.Path+"\x00"+a.Name, b.Path+"\x00"+b.Name) })
	return apps
}

// found is every app under root as its own files have it, generated ones too.
func found(root string) []App {
	var apps []App
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		for _, e := range seen.list(dir) {
			path := filepath.Join(dir, e.name)
			switch {
			case e.dir && strings.HasSuffix(e.name, ".xcodeproj"):
				apps = append(apps, xcodeApps(path)...)
			case e.dir:
				if (depth < appDepth || filepath.Base(dir) == "android") && !strings.HasPrefix(e.name, ".") && !notApps[e.name] && !strings.HasSuffix(e.name, ".xcassets") {
					walk(path, depth+1)
				}
			case e.name == "package.json":
				if a, ok := jsApp(path); ok {
					apps = append(apps, a)
				}
			case e.name == "build.gradle" || e.name == "build.gradle.kts":
				if a, ok := androidApp(path); ok {
					apps = append(apps, a)
				}
			}
		}
	}
	walk(root, 1)
	return apps
}

// foldGenerated drops the ios and android projects an Expo or React Native
// app generates inside its own folder, and gives it their IDs.
func foldGenerated(apps []App) []App {
	native := func(a App) bool { return a.Kind == "swift" || a.Kind == "android" }
	var out []App
	for _, a := range apps {
		if !native(a) {
			out = append(out, a)
		}
	}
	hosts := len(out)
	for _, a := range apps {
		if !native(a) {
			continue
		}
		i := slices.IndexFunc(out[:hosts], func(h App) bool {
			return (h.Kind == "expo" || h.Kind == "react-native") && strings.HasPrefix(a.Path, h.Path+string(filepath.Separator))
		})
		if i < 0 {
			out = append(out, a)
			continue
		}
		out[i].IDs = append(out[i].IDs, a.IDs...)
	}
	for i := range out {
		slices.Sort(out[i].IDs)
		out[i].IDs = slices.Compact(out[i].IDs)
	}
	return out
}
