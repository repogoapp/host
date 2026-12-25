package store

import (
	"fmt"
	"testing"
)

// Only the newest builds are kept, and the one whose code is on the device,
// however many failed after it.
func TestAppBuildsKeepWhatsInstalled(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	add := func(b AppBuild) {
		t.Helper()
		b.Platform, b.AppID, b.Project, b.Step = "ios", "app.shop", "/p", "failed"
		if err := db.InsertAppBuild(b); err != nil {
			t.Fatal(err)
		}
	}
	add(AppBuild{ID: "other", DeviceID: "B", StartedAt: 1, EndedAt: 2})
	add(AppBuild{ID: "installed", DeviceID: "A", StartedAt: 1, InstalledAt: 2, EndedAt: 2})
	for i := range keepAppBuilds + 5 {
		add(AppBuild{ID: fmt.Sprintf("%03d", i), DeviceID: "A", StartedAt: int64(10 + i), EndedAt: 99})
	}
	var kept int
	if err := db.db.QueryRow(`SELECT count(*) FROM state.app_builds WHERE device_id = 'A'`).Scan(&kept); err != nil || kept != keepAppBuilds+1 {
		t.Fatalf("kept %d, %v", kept, err)
	}
	current, err := db.CurrentAppBuilds()
	if err != nil || len(current) != 3 || current[0].ID != "installed" || current[1].ID != "other" || current[2].ID != "034" {
		t.Fatalf("current = %+v, %v", current, err)
	}
}
