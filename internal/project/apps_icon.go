package project

import (
	"os"
	"path/filepath"
	"strings"
)

// appIcon is an app's icon as a PNG, WebP or ICO file, "" for none.
func appIcon(a App) string {
	switch a.Kind {
	case "swift":
		return appleIcon(a.Path)
	case "android":
		for _, density := range []string{"xxxhdpi", "xxhdpi", "xhdpi", "hdpi", "mdpi"} {
			dir := filepath.Join(a.Path, "src", "main", "res", "mipmap-"+density)
			for _, e := range seen.list(dir) {
				if strings.HasPrefix(e.name, "ic_launcher.") && !strings.HasSuffix(e.name, ".xml") {
					return filepath.Join(dir, e.name)
				}
			}
		}
		return ""
	}
	return seen.icon(a.Path)
}

// iconDepth is how far below its project an app keeps its icon:
// App/Resources/Assets.xcassets/AppIcon.appiconset is four down.
const iconDepth = 4

// appleIcon is an Xcode app's own icon image. An Icon Composer .icon is layers
// only Xcode can draw, so an app with just that has none.
func appleIcon(dir string) string {
	var png string
	var pngSize int64
	// The app's own folder beats its Clip's and widget's, then the largest wins.
	var pngOwn bool
	var walk func(path string, depth int)
	walk = func(path string, depth int) {
		for _, e := range seen.list(path) {
			if !e.dir {
				continue
			}
			sub := path + string(filepath.Separator) + e.name
			rel := sub[len(dir)+1:]
			switch {
			case strings.HasSuffix(e.name, ".appiconset"):
				own := !strings.Contains(rel, "Clip") && !strings.Contains(rel, "Widget")
				for _, f := range seen.list(sub) {
					base := strings.ToLower(f.name)
					if !strings.HasSuffix(base, ".png") || strings.Contains(base, "tinted") || strings.Contains(base, "dark") {
						continue
					}
					p := filepath.Join(sub, f.name)
					info, err := os.Stat(p)
					if err == nil && (own && !pngOwn || own == pngOwn && info.Size() > pngSize) {
						png, pngSize, pngOwn = p, info.Size(), own
					}
				}
			case strings.HasPrefix(e.name, ".") || notApps[e.name] || strings.HasSuffix(e.name, ".xcodeproj") || strings.HasSuffix(e.name, ".icon") || depth >= iconDepth:
			case strings.HasSuffix(path, ".xcassets"): // other image sets
			default:
				walk(sub, depth+1)
			}
		}
	}
	walk(dir, 1)
	return png
}
