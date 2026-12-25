package project

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/files"
)

var swiftPackagePath = regexp.MustCompile(`\.package\(\s*(?:name:\s*"[^"]*",\s*)?path:\s*"([^"]+)"`)

// CodeFolders is where an app's code is: its own folder, or the one its
// Gradle wrapper builds from, then the local Swift packages it uses from
// elsewhere, theirs included.
func (b Builds) CodeFolders(app App) []string {
	out := []string{app.Path}
	for _, id := range app.IDs {
		if how, ok := b.Gradle(id); ok && files.Within(filepath.Dir(how.Wrapper), app.Path) {
			out[0] = filepath.Dir(how.Wrapper)
			break
		}
	}
	seen := map[string]bool{}
	var add func(from string, packages []string)
	add = func(from string, packages []string) {
		for _, p := range packages {
			dir := filepath.Join(from, filepath.FromSlash(p))
			if filepath.IsAbs(p) {
				dir = p
			}
			if seen[dir] {
				continue
			}
			seen[dir] = true
			if !files.Within(out[0], dir) {
				out = append(out, dir)
			}
			theirs, _ := remembered(filepath.Join(dir, "Package.swift"), packagesIn)
			add(dir, theirs)
		}
	}
	for _, a := range b.apps {
		// By platform too: an Android app may share its iOS app's ID, not its packages.
		if a.proj != "" && overlap(a.Platforms, app.Platforms) && overlap(a.IDs, app.IDs) {
			add(filepath.Dir(a.proj), a.packages)
		}
	}
	slices.Sort(out[1:])
	return out
}

func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(v string) bool { return slices.Contains(b, v) })
}

// packagesIn is the local packages a Package.swift depends on.
func packagesIn(manifest []byte) []string {
	var out []string
	for _, m := range swiftPackagePath.FindAllStringSubmatch(string(manifest), -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}
