package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// jsKinds is most specific first: a Nuxt app has vue and vite too.
var jsKinds = []struct{ dep, kind string }{
	{"expo", "expo"}, {"react-native", "react-native"}, {"electron", "electron"}, {"@tauri-apps/cli", "tauri"},
	{"next", "next"}, {"nuxt", "nuxt"}, {"@sveltejs/kit", "sveltekit"}, {"astro", "astro"},
	{"@remix-run/react", "remix"}, {"@react-router/dev", "react-router"}, {"@tanstack/react-start", "tanstack-start"},
	{"@angular/core", "angular"}, {"gatsby", "gatsby"}, {"vite", "vite"}, {"react-scripts", "react"},
}

type packageJSON struct {
	Name            string
	Scripts         map[string]string
	Dependencies    map[string]string
	DevDependencies map[string]string
	Peer            map[string]string `json:"peerDependencies"`
}

func jsApp(path string) (App, bool) {
	p, ok := remembered(path, func(data []byte) (p packageJSON) {
		if json.Unmarshal(data, &p) != nil {
			return packageJSON{}
		}
		return p
	})
	if !ok {
		return App{}, false
	}
	// A library has nothing to run, or names its framework as a peer.
	if p.Scripts["dev"] == "" && p.Scripts["start"] == "" {
		return App{}, false
	}
	dir := filepath.Dir(path)
	for _, k := range jsKinds {
		_, dep := p.Dependencies[k.dep]
		_, dev := p.DevDependencies[k.dep]
		_, peer := p.Peer[k.dep]
		if (!dep && !dev) || peer {
			continue
		}
		a := App{Name: p.Name, Kind: k.kind, Path: dir, Platforms: []string{"web"}}
		switch k.kind {
		case "next":
			// A monorepo's root may hold next for its workspaces; an app has routes.
			if !hasAny(dir, "app", "pages", "src/app", "src/pages") {
				return App{}, false
			}
		case "vite":
			if !hasAny(dir, "index.html") {
				return App{}, false
			}
			for _, ui := range []string{"vue", "svelte", "solid-js", "react"} {
				if p.Dependencies[ui] != "" || p.DevDependencies[ui] != "" {
					a.Kind = "vite-" + strings.TrimSuffix(ui, "-js")
					break
				}
			}
		case "electron", "tauri":
			a.Platforms = []string{"desktop"}
		case "expo", "react-native":
			a.Platforms = []string{"ios", "android"}
			expoConfig(&a)
			if name := expoName(dir); name != "" {
				a.Name = name
			}
		}
		if a.Name == "" {
			a.Name = filepath.Base(dir)
		}
		return a, true
	}
	return App{}, false
}

func hasAny(dir string, names ...string) bool {
	return slices.ContainsFunc(names, func(n string) bool { _, err := os.Stat(filepath.Join(dir, n)); return err == nil })
}

var (
	jsBundleID = regexp.MustCompile(`(?:bundleIdentifier|package)["']?\s*:\s*["']([A-Za-z][\w.\-]+\.[\w.\-]+)["']`)
	jsIcon     = regexp.MustCompile(`\bicon["']?\s*:\s*["']([^"']+)["']`)
)

// expoConfig reads IDs and the icon from app.json, or by pattern from an app.config script.
func expoConfig(a *App) {
	for _, name := range []string{"app.json", "app.config.ts", "app.config.js", "app.config.mjs"} {
		data, _ := remembered(filepath.Join(a.Path, name), func(data []byte) []byte { return data })
		for _, m := range jsBundleID.FindAllSubmatch(data, -1) {
			a.IDs = append(a.IDs, string(m[1]))
		}
		for _, m := range jsIcon.FindAllSubmatch(data, -1) {
			p := filepath.Join(a.Path, string(m[1]))
			if info, err := os.Stat(p); err == nil && !info.IsDir() && (a.Icon == "" || strings.HasSuffix(p, ".png") && !strings.HasSuffix(a.Icon, ".png")) {
				a.Icon = p
			}
		}
	}
}
