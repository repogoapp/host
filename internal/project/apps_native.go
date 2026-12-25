package project

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	gradleAppID  = regexp.MustCompile(`(?m)^\s*applicationId\s*=?\s*["']([^"']+)["']`)
	gradlePlugin = regexp.MustCompile(`(?m)^.*(?:com\.android\.application|plugins\.android\.application).*$`)
)

func androidApp(path string) (App, bool) {
	data, ok := remembered(path, func(data []byte) []byte { return data })
	if !ok {
		return App{}, false
	}
	id := gradleAppID.FindSubmatch(data)
	applied := slices.ContainsFunc(gradlePlugin.FindAll(data, -1), func(l []byte) bool { return !strings.Contains(string(l), "apply false") })
	if id == nil && !applied {
		return App{}, false
	}
	a := App{Kind: "android", Platforms: []string{"android"}, Path: filepath.Dir(path)}
	a.Name = filepath.Base(a.Path)
	// Folders named for what they hold don't name the app; the one over them does.
	for dir := a.Path; slices.Contains([]string{"app", "android", "apps"}, a.Name) && dir != filepath.Dir(dir); {
		dir = filepath.Dir(dir)
		a.Name = filepath.Base(dir)
	}
	if name := androidName(a.Path); name != "" {
		a.Name = name
	}
	if id != nil {
		a.IDs = []string{string(id[1])}
	}
	return a, true
}

var (
	pbxObject  = regexp.MustCompile(`(?ms)^\t\t([0-9A-Za-z_]+)(?: /\*[^\n]*\*/)? = \{\n\t\t\tisa = (PBXNativeTarget|XCConfigurationList|XCBuildConfiguration|PBXProject|XCLocalSwiftPackageReference);\n(.*?)^\t\t\};`)
	pbxSetting = regexp.MustCompile(`(?m)^\s*"?([A-Za-z_]+)"? = "?(.*?)"?;$`)
	pbxConfigs = regexp.MustCompile(`(?s)buildConfigurations = \((.*?)\)`)
	pbxID      = regexp.MustCompile(`(?m)^\s*([0-9A-Za-z_]+)`)
	pbxVar     = regexp.MustCompile(`\$[({](\w+)(?::[\w]+)?[)}]`)
)

// xcodeApps is a project's application targets: extensions and tests are left
// out, and an App Clip is its app's.
func xcodeApps(proj string) []App {
	kept, _ := remembered(filepath.Join(proj, "project.pbxproj"), func(data []byte) []App { return parseXcode(proj, data) })
	apps := slices.Clone(kept)
	for i := range apps {
		apps[i].IDs = slices.Clone(apps[i].IDs)
		if name := appleName(apps[i].Path, apps[i].settings); name != "" {
			apps[i].Name = name
		}
	}
	return apps
}

func parseXcode(proj string, data []byte) []App {
	type obj struct {
		isa, body string
		set       map[string]string
	}
	objs := map[string]obj{}
	var targets []obj
	var project obj
	var packages []string
	for _, m := range pbxObject.FindAllStringSubmatch(string(data), -1) {
		o := obj{isa: m[2], body: m[3], set: map[string]string{}}
		for _, s := range pbxSetting.FindAllStringSubmatch(m[3], -1) {
			o.set[s[1]] = s[2]
		}
		objs[m[1]] = o
		switch o.isa {
		case "PBXNativeTarget":
			targets = append(targets, o)
		case "PBXProject":
			project = o
		case "XCLocalSwiftPackageReference":
			packages = append(packages, o.set["relativePath"])
		}
	}
	configs := func(o obj) []obj {
		id, _, _ := strings.Cut(o.set["buildConfigurationList"], " ")
		m := pbxConfigs.FindStringSubmatch(objs[id].body)
		if m == nil {
			return nil
		}
		var out []obj
		for _, c := range pbxID.FindAllStringSubmatch(m[1], -1) {
			out = append(out, objs[c[1]])
		}
		return out
	}
	shared := map[string]string{}
	var names []string
	for _, c := range configs(project) {
		names = append(names, c.set["name"])
		for k, v := range c.set {
			shared[k] = v
		}
	}
	var apps []App
	var clips []string
	for _, t := range targets {
		product := t.set["productType"]
		clip := strings.HasSuffix(product, "application.on-demand-install-capable")
		if !clip && product != "com.apple.product-type.application" {
			continue
		}
		var ids []string
		set := map[string]string{"TARGET_NAME": t.set["name"], "SRCROOT": filepath.Dir(proj), "PROJECT_DIR": filepath.Dir(proj)}
		for k, v := range shared {
			set[k] = v
		}
		for _, c := range configs(t) {
			for k, v := range c.set {
				set[k] = v
			}
			id := expand(c.set["PRODUCT_BUNDLE_IDENTIFIER"], set)
			if id != "" && !strings.Contains(id, "$") {
				ids = append(ids, id)
			}
		}
		if clip {
			clips = append(clips, ids...)
			continue
		}
		a := App{Name: t.set["name"], Kind: "swift", Platforms: xcodePlatforms(set), Path: filepath.Dir(proj), IDs: ids, proj: proj, target: t.set["name"], settings: set, configs: names, product: pbxProduct(t.set["productReference"], t.set["name"]), packages: packages}
		apps = append(apps, a)
	}
	for i := range apps {
		for _, c := range clips {
			if slices.ContainsFunc(apps[i].IDs, func(id string) bool { return strings.HasPrefix(c, id+".") }) {
				apps[i].IDs = append(apps[i].IDs, c)
			}
		}
	}
	return apps
}

// pbxProduct is a target's bundle: its productReference is an id with the name beside it.
func pbxProduct(reference, target string) string {
	if _, name, ok := strings.Cut(reference, "/* "); ok {
		return strings.Trim(strings.TrimSuffix(name, " */"), `"`)
	}
	return target + ".app"
}

func xcodePlatforms(set map[string]string) []string {
	s := set["SUPPORTED_PLATFORMS"]
	if s == "" {
		s = set["SDKROOT"]
	}
	var out []string
	for _, p := range []struct{ has, is string }{{"iphone", "ios"}, {"macosx", "macos"}, {"watch", "watchos"}, {"appletv", "tvos"}, {"xr", "visionos"}} {
		if strings.Contains(s, p.has) {
			out = append(out, p.is)
		}
	}
	if len(out) == 0 {
		switch {
		case set["IPHONEOS_DEPLOYMENT_TARGET"] != "":
			out = []string{"ios"}
		case set["MACOSX_DEPLOYMENT_TARGET"] != "":
			out = []string{"macos"}
		}
	}
	return out
}
