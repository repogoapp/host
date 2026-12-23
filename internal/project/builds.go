package project

import (
	"encoding/xml"
	"path/filepath"
	"slices"
	"strings"
)

// XcodeRun is what xcodebuild needs to build one of a project's apps, read
// from the project's own files.
type XcodeRun struct {
	// Container is the workspace when there is one, else the project.
	Container     string
	Scheme        string
	Configuration string
	// Product is the bundle the build makes, X.app.
	Product string
}

// Builds is a project's apps as Xcode and Gradle build them, those Expo or
// React Native generated included.
type Builds struct {
	root string
	apps []App
}

func BuildsOf(root string) Builds { return Builds{root, found(root)} }

// Xcode is how to build the app with bundleID, installed as product (its
// bundle's name without .app); empty is the app itself, not its Clip. configuration is matched in any case; empty is
// the scheme's own. False when no scheme runs that app.
func (b Builds) Xcode(bundleID, product, configuration string) (XcodeRun, bool) {
	for _, a := range b.apps {
		if a.proj == "" || !slices.Contains(a.IDs, bundleID) {
			continue
		}
		r := XcodeRun{Container: a.proj, Product: a.product}
		if product != "" {
			r.Product = product + ".app"
		}
		for _, e := range seen.list(a.Path) {
			if strings.HasSuffix(e.name, ".xcworkspace") {
				r.Container = filepath.Join(a.Path, e.name)
				break
			}
		}
		schemes := append(schemesIn(a.proj), schemesIn(r.Container)...)
		// Several can open one app, a UI test's among them: the one named for the app is its own.
		names := []string{strings.TrimSuffix(r.Product, ".app"), a.target, strings.TrimSuffix(filepath.Base(a.proj), ".xcodeproj")}
		i := slices.IndexFunc(schemes, func(s scheme) bool {
			return s.product == r.Product && slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, s.name) })
		})
		if i < 0 {
			i = slices.IndexFunc(schemes, func(s scheme) bool { return s.product == r.Product })
		}
		switch {
		case i >= 0:
			r.Scheme, r.Configuration = schemes[i].name, schemes[i].configuration
		case len(schemes) == 0 && len(a.IDs) > 0 && a.IDs[0] == bundleID:
			// Xcode makes a scheme for each target of a project that keeps none.
			r.Scheme, r.Configuration = a.target, "Debug"
		default:
			continue
		}
		if configuration != "" {
			i := slices.IndexFunc(a.configs, func(c string) bool { return strings.EqualFold(c, configuration) })
			if i < 0 {
				continue
			}
			r.Configuration = a.configs[i]
		}
		return r, true
	}
	return XcodeRun{}, false
}

// Configurations is the ways its Xcode project builds the app with bundleID, as it names them.
func (b Builds) Configurations(bundleID string) []string {
	for _, a := range b.apps {
		if a.proj != "" && slices.Contains(a.IDs, bundleID) {
			return slices.Clone(a.configs)
		}
	}
	return nil
}

// GradleRun is what Gradle needs to build one of a project's Android apps.
type GradleRun struct {
	// Wrapper is the project's gradlew, and Module the app's folder.
	Wrapper, Module string
	Name            string
}

// Gradle is how to build the Android app with this package name. False when
// the project keeps no Gradle wrapper over it.
func (b Builds) Gradle(id string) (GradleRun, bool) {
	for _, a := range b.apps {
		if a.Kind != "android" || !slices.Contains(a.IDs, id) {
			continue
		}
		for dir := a.Path; ; dir = filepath.Dir(dir) {
			if slices.Contains(seen.list(dir), entry{name: "gradlew"}) {
				return GradleRun{filepath.Join(dir, "gradlew"), a.Path, a.Name}, true
			}
			if dir == b.root || dir == filepath.Dir(dir) {
				break
			}
		}
	}
	return GradleRun{}, false
}

// scheme is one .xcscheme: the bundle its Run opens, and how it builds it.
type scheme struct{ name, product, configuration string }

// schemesIn is the schemes a project or workspace keeps: the shared ones, then its users' own.
func schemesIn(container string) []scheme {
	dirs := []string{filepath.Join(container, "xcshareddata", "xcschemes")}
	users := filepath.Join(container, "xcuserdata")
	for _, e := range seen.list(users) {
		dirs = append(dirs, filepath.Join(users, e.name, "xcschemes"))
	}
	var out []scheme
	for _, dir := range dirs {
		for _, e := range seen.list(dir) {
			name, ok := strings.CutSuffix(e.name, ".xcscheme")
			if !ok {
				continue
			}
			if s, ok := remembered(filepath.Join(dir, e.name), parseScheme); ok {
				s.name = name
				out = append(out, s)
			}
		}
	}
	return out
}

func parseScheme(data []byte) scheme {
	var x struct {
		Launch struct {
			Configuration string `xml:"buildConfiguration,attr"`
			Product       struct {
				Name string `xml:"BuildableName,attr"`
			} `xml:"BuildableProductRunnable>BuildableReference"`
		} `xml:"LaunchAction"`
	}
	_ = xml.Unmarshal(data, &x)
	return scheme{product: x.Launch.Product.Name, configuration: x.Launch.Configuration}
}
