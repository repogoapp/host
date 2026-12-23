package hints

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// A slow phone never holds up the caller; its news is there on the next read.
func TestPhonesAreReadBesideTheCall(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var reads atomic.Int32
	release := make(chan struct{})
	s := &Service{checks: map[string]*phoneCheck{}, d: Deps{Store: db, Log: slog.New(slog.DiscardHandler),
		Phones: func(context.Context, []string) []screens.Handset {
			n := reads.Add(1)
			<-release
			return []screens.Handset{{ID: "p", Name: "Phone", Platform: screens.PlatformIOS, Status: screens.PhoneReady,
				Apps: []screens.PhoneApp{{ID: "app.shop", Install: string(rune('a' + n)), Opens: -1}}}}
		}}}
	apps := []project.App{
		{Name: "ios", Platforms: []string{"ios"}, IDs: []string{"app.shop"}},
		{Name: "droid", Platforms: []string{"android"}, IDs: []string{"app.shop"}},
	}
	if !s.checkPhones("/p", apps, false) || !s.checkPhones("/p", apps, false) {
		t.Fatal("a check should be running")
	}
	s.checkPhones("/p", apps, true) // a build finished meanwhile: one more check follows
	close(release)
	idle := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.checks["/p"].running
	}
	testwait.For(t, "the check to end", idle)
	if s.checkPhones("/p", apps, false) || reads.Load() != 2 {
		t.Fatalf("%d reads, want 2 and none so soon after", reads.Load())
	}
	got, err := s.withPhones(apps)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0].Devices) != 1 || got[0].Devices[0].Builds != 2 || len(got[1].Devices) != 0 {
		t.Fatalf("got %+v", got)
	}
	if s.checkPhones("/web", []project.App{{Platforms: []string{"web"}}}, true) {
		t.Fatal("a web project has no phones to ask")
	}
}

// A phone that goes away is listed as unreachable, and keeps its app's counts.
func TestAPhoneOutOfReachKeepsItsHistory(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var found []screens.Handset
	s := &Service{checks: map[string]*phoneCheck{}, d: Deps{Store: db, Log: slog.New(slog.DiscardHandler),
		Phones: func(context.Context, []string) []screens.Handset { return found }}}
	iphone := screens.Handset{ID: "i", Name: "iPhone", Platform: screens.PlatformIOS, Status: screens.PhoneReady,
		Apps: []screens.PhoneApp{{ID: "app.shop", Install: "a", Opens: -1}}}
	pixel := screens.Handset{ID: "p", Name: "Pixel", Platform: screens.PlatformAndroid, Status: screens.PhoneReady}
	found = []screens.Handset{iphone, pixel, {ID: "Pixel_11", Emulator: true, Status: screens.PhoneReady}}
	s.readPhones([]string{"app.shop"})

	iphone.Status, iphone.Apps = screens.PhoneUnreachable, nil
	waiting := screens.Handset{ID: "R5CT", Name: "Android phone", Status: screens.PhoneUnauthorized}
	found = []screens.Handset{iphone, waiting}
	s.readPhones([]string{"app.shop"})
	found = []screens.Handset{iphone}
	s.readPhones([]string{"app.shop"})
	got := s.phonesNow()
	if len(got) != 2 || got[0].ID != "p" && got[1].ID != "p" || got[0].Status != screens.PhoneUnreachable || got[1].Status != screens.PhoneUnreachable {
		t.Fatalf("phones = %+v", got)
	}
	rows, err := db.AppDevices(store.OnPhone, []string{"app.shop"})
	if err != nil || len(rows) != 1 || rows[0].Builds != 1 {
		t.Fatalf("history = %+v, %v", rows, err)
	}
}
