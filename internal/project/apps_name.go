package project

import (
	"cmp"
	"encoding/json"
	"html"
	"path/filepath"
	"regexp"
	"strings"
)

// The name an app shows under its icon, "" when its files don't say.

var plistName = regexp.MustCompile(`<key>(CFBundleDisplayName|CFBundleName)</key>\s*<string>([^<]*)</string>`)

// appleName is a target's name from its settings and its Info.plist.
func appleName(dir string, set map[string]string) string {
	plist := map[string]string{}
	if file := expand(set["INFOPLIST_FILE"], set); file != "" {
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		plist, _ = remembered(file, func(data []byte) map[string]string {
			names := map[string]string{}
			for _, m := range plistName.FindAllSubmatch(data, -1) {
				names[string(m[1])] = html.UnescapeString(string(m[2]))
			}
			return names
		})
	}
	for _, name := range []string{set["INFOPLIST_KEY_CFBundleDisplayName"], plist["CFBundleDisplayName"], plist["CFBundleName"], set["PRODUCT_NAME"]} {
		if name = strings.TrimSpace(expand(name, set)); name != "" && !strings.Contains(name, "$") {
			return name
		}
	}
	return ""
}

// expand fills in the settings a value names, themselves naming others.
func expand(value string, set map[string]string) string {
	for range 4 {
		value = pbxVar.ReplaceAllStringFunc(value, func(v string) string {
			if to := set[pbxVar.FindStringSubmatch(v)[1]]; to != "" {
				return to
			}
			return v
		})
	}
	return value
}

var (
	androidLabel  = regexp.MustCompile(`(?s)<application\b[^>]*?\bandroid:label\s*=\s*"([^"]*)"`)
	androidString = regexp.MustCompile(`(?s)<string\s[^>]*?\bname\s*=\s*"([^"]+)"[^>]*>(.*?)</string>`)
	gradleRoot    = regexp.MustCompile(`(?m)^\s*rootProject\.name\s*=\s*["']([^"']+)["']`)
)

// androidName is the label in a module's manifest, else its Gradle project's
// name: the label can be a string some other module keeps.
func androidName(dir string) string {
	for _, main := range []string{filepath.Join(dir, "src", "main"), dir} {
		label, ok := remembered(filepath.Join(main, "AndroidManifest.xml"), func(data []byte) string { return submatch(androidLabel, data) })
		if !ok {
			continue
		}
		key, isString := strings.CutPrefix(label, "@string/")
		if !isString {
			if label = html.UnescapeString(label); label != "" && !strings.ContainsAny(label, "@$") {
				return label
			}
			break
		}
		values := filepath.Join(main, "res", "values")
		for _, e := range seen.list(values) {
			if e.dir || !strings.HasSuffix(e.name, ".xml") {
				continue
			}
			strs, _ := remembered(filepath.Join(values, e.name), parseStrings)
			if name := strs[key]; name != "" && !strings.HasPrefix(name, "@") {
				return name
			}
		}
		break
	}
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		for _, e := range seen.list(dir) {
			if e.name == "settings.gradle" || e.name == "settings.gradle.kts" {
				name, _ := remembered(filepath.Join(dir, e.name), func(data []byte) string { return submatch(gradleRoot, data) })
				return name
			}
		}
	}
	return ""
}

func parseStrings(data []byte) map[string]string {
	out := map[string]string{}
	for _, m := range androidString.FindAllSubmatch(data, -1) {
		text := strings.NewReplacer(`\'`, `'`, `\"`, `"`).Replace(html.UnescapeString(string(m[2])))
		out[string(m[1])] = strings.TrimSpace(text)
	}
	return out
}

var jsName = regexp.MustCompile(`(?m)^\s*name\s*:\s*["']([^"']+)["']`)

// expoName is the name in app.json, or by pattern in an app.config script.
func expoName(dir string) string {
	raw := func(data []byte) []byte { return data } // as expoConfig reads them: a file is remembered one way
	data, _ := remembered(filepath.Join(dir, "app.json"), raw)
	var c struct {
		DisplayName string // React Native's own
		Expo        struct{ Name string }
	}
	_ = json.Unmarshal(data, &c)
	name := cmp.Or(c.Expo.Name, c.DisplayName)
	for _, script := range []string{"app.config.ts", "app.config.js", "app.config.mjs"} {
		if name == "" {
			data, _ := remembered(filepath.Join(dir, script), raw)
			name = submatch(jsName, data)
		}
	}
	return name
}

func submatch(re *regexp.Regexp, data []byte) string {
	if m := re.FindSubmatch(data); m != nil {
		return string(m[1])
	}
	return ""
}
