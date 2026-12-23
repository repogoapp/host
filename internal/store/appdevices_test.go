package store

import "testing"

func TestObserveAppCountsBuildsAndOpens(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	see := func(a AppDevice) AppDevice {
		t.Helper()
		a.DeviceID, a.AppID, a.Kind, a.Platform = "phone", "com.shop", OnPhone, "ios"
		if a.OpensFrom == "" {
			a.OpensFrom = OpensSeen
		}
		if err := s.ObserveApp(a); err != nil {
			t.Fatal(err)
		}
		rows, err := s.AppDevices(OnPhone, []string{"com.shop", "other"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return AppDevice{}
		}
		return rows[0]
	}
	want := func(step string, got AppDevice, builds, opens int, built, used int64) {
		t.Helper()
		if got.Builds != builds || got.Opens != opens || got.LastBuildAt != built || got.LastUsedAt != used {
			t.Fatalf("%s: %+v, want builds %d opens %d built %d used %d", step, got, builds, opens, built, used)
		}
	}
	want("first seen, not running", see(AppDevice{Install: "a", CheckedAt: 10}), 1, 0, 0, 0)
	want("launched", see(AppDevice{Install: "a", Launch: "1", CheckedAt: 20}), 1, 1, 0, 20)
	want("nothing new", see(AppDevice{Install: "a", Launch: "1", CheckedAt: 30}), 1, 1, 0, 20)
	want("closed", see(AppDevice{Install: "a", CheckedAt: 40}), 1, 1, 0, 20)
	want("a new build, launched", see(AppDevice{Install: "b", Launch: "2", CheckedAt: 50}), 2, 2, 50, 50)
	want("timed by the device", see(AppDevice{Install: "c", LastBuildAt: 55, LastUsedAt: 57, CheckedAt: 60}), 3, 2, 55, 57)
	want("the device's own count", see(AppDevice{Install: "c", Opens: 259, OpensFrom: OpensDevice, CheckedAt: 70}), 3, 259, 55, 57)
	if got := see(AppDevice{CheckedAt: 80}); got.Builds != 0 {
		t.Fatalf("removed from the phone, still listed: %+v", got)
	}
	want("put back", see(AppDevice{Install: "d", Opens: 1, OpensFrom: OpensDevice, CheckedAt: 90}), 4, 1, 90, 57)
}
