package screens

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestParseAndroidPhone(t *testing.T) {
	out := `ABC123
Jo's Pixel
-0500
Pixel 11 Pro
17
nosdcard
@app.shop
    versionCode=24 minSdk=31 targetSdk=37
    versionName=1.0.5
    pkgFlags=[ DEBUGGABLE HAS_CODE ]
    lastUpdateTime=2026-12-22 03:10:13
      package=app.shop totalTimeUsed="1:20:49" lastTimeUsed="2026-12-22 03:11:31" appLaunchCount=9
      package=app.shop totalTimeUsed="29:15:37" lastTimeUsed="2026-12-22 03:11:31" appLaunchCount=259
@app.absent
`
	at := func(s string) int64 { v, _ := time.Parse(time.RFC3339, s); return v.UnixMilli() }
	want := Handset{ID: "ABC123", Name: "Jo's Pixel", Model: "Pixel 11 Pro", Platform: PlatformAndroid,
		OS: OS{Name: "Android", Version: "17"}, Form: FormPhone, Status: PhoneReady, Apps: []PhoneApp{{
			ID: "app.shop", Version: "1.0.5 (24)", Configuration: "debug", Install: "2026-12-22 03:10:13", Opens: 259,
			InstalledAt: at("2026-12-22T03:10:13-05:00"), UsedAt: at("2026-12-22T03:11:31-05:00"),
		}}}
	if got := parseAndroidPhone(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestParseApplePhoneIgnoresExtensionProcesses(t *testing.T) {
	var apps appleApps
	var processes appleProcesses
	for _, r := range []struct {
		body string
		into any
	}{
		{`{"apps":[{"bundleIdentifier":"app.shop","version":"1.1","bundleVersion":"7","url":"file:///private/A1/My%20Shop.app/"},{"bundleIdentifier":"other","url":"file:///private/B/O.app/"}]}`, &apps},
		{`{"runningProcesses":[{"executable":"file:///private/A1/My%20Shop.app/PlugIns/W.appex/W","processIdentifier":3},{"executable":"file:///private/A1/My%20Shop.app/My%20Shop","processIdentifier":2}]}`, &processes},
	} {
		if err := json.Unmarshal([]byte(r.body), r.into); err != nil {
			t.Fatal(err)
		}
	}
	got := parseApplePhone(apps, processes, []string{"app.shop"})
	folder := "file:///private/A1/My%20Shop.app"
	if want := []PhoneApp{{ID: "app.shop", Version: "1.1 (7)", Install: folder, Launch: folder + "#2", Opens: -1, Running: true}}; !slices.Equal(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestAndroidSerialsLeavesOutOffline(t *testing.T) {
	got, waiting := androidSerials("List of devices attached\nemulator-5554\tdevice\nR5CT\tdevice\nX\tunauthorized\n127.0.0.1:17450\tdevice\n")
	if want := []string{"emulator-5554", "R5CT", "127.0.0.1:17450"}; !slices.Equal(got, want) || !slices.Equal(waiting, []string{"X"}) {
		t.Fatalf("got %v and waiting %v, want %v and X", got, waiting, want)
	}
}
