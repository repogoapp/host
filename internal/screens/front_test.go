package screens

import "testing"

func TestFrontAppLines(t *testing.T) {
	const ios = "2026-12-23 10:00:00.000 Df SpringBoard[1:2] [com.apple.SpringBoard:Common] Front display did change: "
	for line, want := range map[string]string{
		ios + "<SBApplication: 0x10; app.repogo>": "app.repogo",
		ios + "(null)": "",
	} {
		if m := iosFrontApp.FindStringSubmatch(line); m == nil || m[1] != want {
			t.Errorf("%s: %q", line, m)
		}
	}
	if iosFrontApp.MatchString(`Filtering the log data using "eventMessage BEGINSWITH "Front display did change""`) {
		t.Error("log's own heading was taken for a change")
	}
	if got := group(androidFrontApp, "1766484000.123  613  643 I wm_set_resumed_activity: [0,app.shop.debug/app.shop.MainActivity,resumeTopActivity]"); got != "app.shop.debug" {
		t.Errorf("event: %q", got)
	}
	if got := group(androidNowApp, "    topResumedActivity=ActivityRecord{5e9f1 u0 app.shop/.MainActivity t12}"); got != "app.shop" {
		t.Errorf("now: %q", got)
	}
}
