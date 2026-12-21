package project

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// bundleIDDepth is how far below the project BundleIDs looks: apps/ios/X.xcodeproj
// is three folders down.
const bundleIDDepth = 4

// skippedForBundleIDs are folders that hold builds and dependencies, never the
// project's own app.
var skippedForBundleIDs = map[string]bool{
	"node_modules": true, "Pods": true, "build": true, "DerivedData": true, "vendor": true, "dist": true, "target": true,
}

var pbxBundleID = regexp.MustCompile(`PRODUCT_BUNDLE_IDENTIFIER = "?([^";]+)"?;`)

// BundleIDs is the iOS bundle IDs root's apps declare, in its Xcode projects
// and Expo app.json files, sorted. An ID built from a build setting
// ($(PARENT).Clip) is left out: only a build knows its value.
func BundleIDs(root string) []string {
	var ids []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			name := d.Name()
			switch {
			case path == root:
				return nil
			case strings.HasSuffix(name, ".xcodeproj"):
				data, _ := os.ReadFile(filepath.Join(path, "project.pbxproj"))
				for _, m := range pbxBundleID.FindAllStringSubmatch(string(data), -1) {
					ids = append(ids, m[1])
				}
				return filepath.SkipDir
			case strings.HasPrefix(name, ".") || skippedForBundleIDs[name] || strings.Count(rel, string(filepath.Separator)) >= bundleIDDepth-1:
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "app.json" {
			ids = append(ids, expoBundleID(path))
		}
		return nil
	})
	ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" || strings.Contains(id, "$") })
	slices.Sort(ids)
	return slices.Compact(ids)
}

// expoBundleID is app.json's expo.ios.bundleIdentifier, "" without one.
func expoBundleID(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var app struct {
		Expo struct {
			IOS struct {
				BundleIdentifier string `json:"bundleIdentifier"`
			} `json:"ios"`
		} `json:"expo"`
	}
	_ = json.Unmarshal(data, &app)
	return app.Expo.IOS.BundleIdentifier
}
