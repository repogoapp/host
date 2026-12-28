//go:build !windows

package apps

import (
	"maps"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

// A watch simulator is an iOS screen, but only a watch app runs on it, and
// one doesn't run on an iPhone.
func TestAWatchAppRunsOnlyOnAWatch(t *testing.T) {
	apps := []project.App{{Platforms: []string{"ios"}, IDs: []string{"app.shop"}}, {Platforms: []string{"watchos"}, IDs: []string{"app.shop.watch"}}}
	watch := platformOf(screens.Screen{Platform: screens.PlatformIOS, Form: screens.FormWatch})
	phone := platformOf(screens.Screen{Platform: screens.PlatformIOS, Form: screens.FormPhone})
	if indexOn(apps, watch, "app.shop.watch") != 1 || indexOn(apps, watch, "app.shop") >= 0 {
		t.Fatal("a watch takes its own app alone")
	}
	if indexOn(apps, phone, "app.shop") != 0 || indexOn(apps, phone, "app.shop.watch") >= 0 {
		t.Fatal("an iPhone takes its own app alone")
	}
	if !runsOn(apps[1], screens.PlatformIOS) || runsOn(apps[1], screens.PlatformAndroid) {
		t.Fatal("a watch app is listed as an iOS one")
	}
}

// The app list says what each runs on, so a menu offers it the right screens.
func TestAnAppSaysWhatItRunsOn(t *testing.T) {
	s := testService(t, openStore(t), func(*Deps) {})
	s.projects = map[string]source{"/p": {apps: []project.App{
		{Name: "Shop", Platforms: []string{"ios", "macos", "android"}, IDs: []string{"app.shop"}},
		{Name: "Wrist", Platforms: []string{"watchos"}, IDs: []string{"app.shop.watch"}},
		{Name: "Both", Platforms: []string{"ios", "watchos"}, IDs: []string{"app.both"}},
	}}}
	installs := []Install{{Platform: screens.PlatformIOS, AppID: "app.shop"}, {Platform: screens.PlatformAndroid, AppID: "app.shop"},
		{Platform: screens.PlatformIOS, AppID: "app.shop.watch"}, {Platform: screens.PlatformIOS, AppID: "app.both"}}
	got := map[string]string{}
	for _, a := range s.appsNow(nil, installs) {
		got[string(a.Platform)+" "+a.ID] = strings.Join(a.Projects[0].RunsOn, ",")
	}
	want := map[string]string{"ios app.shop": "ios", "android app.shop": "android", "ios app.shop.watch": "watchos", "ios app.both": "ios,watchos"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
