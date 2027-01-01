package push

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/push/pushtest"
	"github.com/repogoapp/host/internal/pushgate"
	"github.com/repogoapp/host/internal/pushseal"
)

func storeWithPhones(t *testing.T) (*device.Store, device.ID) {
	t.Helper()
	store, err := device.Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	withToken, _ := device.Generate()
	silent, _ := device.Generate()
	for _, id := range []*device.Identity{withToken, silent} {
		if err := store.Add(device.Peer{ID: id.ID, Public: id.Public}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RegisterPush(withToken.ID, "", withToken.GrantPush(store.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "abcd", Environment: "sandbox"})); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, withToken.ID)
	return store, withToken.ID
}

// testKey is every test phone's push key: nothing goes out unsealed.
var testKey = bytes.Repeat([]byte{7}, pushseal.SecretSize)

// keyed has a paired phone open sealed alerts, as the app does on connect.
func keyed(t *testing.T, store *device.Store, id device.ID) {
	t.Helper()
	if err := store.SetClient(id, device.Client{Platform: "ios", Features: map[string]int{device.FeaturePushSeal: pushseal.FeatureAlerts}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPushKey(id, testKey); err != nil {
		t.Fatal(err)
	}
}

// opened is a sealed alert's content: an iOS body's box, or an FCM data
// message's, as the phone opens it.
func opened(t *testing.T, store *device.Store, payload []byte) sealedAlert {
	t.Helper()
	host := string(store.Identity().ID)
	var ios struct {
		Sealed pushseal.Envelope `json:"sealed"`
	}
	if json.Unmarshal(payload, &ios) == nil && ios.Sealed.Box != "" {
		plain, err := pushseal.Open(testKey, host, pushseal.Alert, "", ios.Sealed)
		if err != nil {
			t.Fatalf("alert does not open: %v", err)
		}
		var a sealedAlert
		_ = json.Unmarshal(plain, &a)
		return a
	}
	t.Fatalf("not a sealed alert: %s", payload)
	return sealedAlert{}
}

// openedData is a sealed FCM data message's map.
func openedData(t *testing.T, store *device.Store, payload []byte) map[string]string {
	t.Helper()
	var outer map[string]string
	if err := json.Unmarshal(payload, &outer); err != nil || len(outer) != 4 {
		t.Fatalf("not a sealed data message: %s", payload)
	}
	plain, err := pushseal.Open(testKey, string(store.Identity().ID), pushseal.FCM, "", pushseal.Envelope{V: 1, KID: outer["kid"], Box: outer["box"]})
	if err != nil {
		t.Fatalf("data message does not open: %v", err)
	}
	var data map[string]string
	_ = json.Unmarshal(plain, &data)
	return data
}

func TestOnlyPeersWithTokensAreNotified(t *testing.T) {
	store, _ := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.NeedsYouAlert(context.Background(), NeedsYou{ChatID: "claude:s1", Agent: "claude", Title: "Task finished", Ask: "Bash: npm test"})

	if len(sender.Calls) != 1 {
		t.Fatalf("sent %d pushes, want 1", len(sender.Calls))
	}
	call := sender.Calls[0]
	if call.Token != "abcd" || call.Environment != "sandbox" || call.CollapseID != pushseal.CollapseID(testKey, "claude:s1") {
		t.Fatalf("push = %+v", call)
	}
	a := opened(t, store, call.Payload)
	if a.Title != "Task finished" || a.Thread != "claude:s1" || a.Fields["chat_id"] != "claude:s1" || a.Fields["host_id"] != string(store.Identity().ID) {
		t.Errorf("alert %+v", a)
	}
	// The relay and Apple read the rest; the chat isn't in it.
	if strings.Contains(string(call.Payload), "claude:s1") || strings.Contains(string(call.Payload), "Task finished") {
		t.Errorf("payload leaks the chat: %s", call.Payload)
	}
}

func TestDeadTokenIsForgotten(t *testing.T) {
	store, id := storeWithPhones(t)
	sender := &pushtest.Sender{Reply: &jsonrpc.Error{Code: jsonrpc.CodeNotFound, Message: "apns: unregistered"}}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.NeedsYouAlert(context.Background(), NeedsYou{ChatID: "claude:s1", Title: "x", Ask: "y"})

	if peer, _ := store.Peer(id); peer.Push != nil {
		t.Fatal("dead token still stored")
	}
}

// What an approval asks reads as the in-app alert: a question's text, or the
// call and what it acts on.
func TestAskOf(t *testing.T) {
	cases := []struct {
		a        *agent.Approval
		ask      string
		question bool
	}{
		{&agent.Approval{Title: "Bash", Kind: "permission", Input: json.RawMessage(`{"command":"npm test"}`)}, "Bash: npm test", false},
		{&agent.Approval{Title: "npm test", Kind: "execute", Input: json.RawMessage(`{"command":"npm test"}`)}, "npm test", false},
		{&agent.Approval{Title: "Edit", Kind: "permission", Input: json.RawMessage(`{"file_path":"/w/a.go","old":"x"}`)}, "Edit: /w/a.go", false},
		{&agent.Approval{Title: "Editing a.go", Kind: "edit", Input: json.RawMessage(`{"file_path":"/w/a.go","old":"x"}`)}, "Editing /w/a.go", false},
		{&agent.Approval{Title: "Permission required", Kind: "permission"}, "Permission required", false},
		{&agent.Approval{Title: "Question", Kind: agent.ApprovalQuestion, Questions: []agent.Question{{Text: "Which database?"}, {Text: "Region?"}}}, "Which database? (+1 more)", true},
		{nil, "", false},
	}
	for _, c := range cases {
		if ask, q := AskOf(c.a); ask != c.ask || q != c.question {
			t.Errorf("AskOf(%+v) = %q, %v; want %q, %v", c.a, ask, q, c.ask, c.question)
		}
	}
}

// A chat's alert goes to the phone that sent its turn alone, and to every
// phone when none sent it, or the sender can't take it.
func TestChatAlertsGoToTheSender(t *testing.T) {
	store, first := storeWithPhones(t)
	second, _ := device.Generate()
	if err := store.Add(device.Peer{ID: second.ID, Public: second.Public}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterPush(second.ID, "", second.GrantPush(store.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "ef01", Environment: "sandbox"})); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, second.ID)
	// A paired phone with no push token, and one that was removed.
	var silent device.ID
	for _, p := range store.Peers() {
		if p.Push == nil {
			silent = p.ID
		}
	}
	gone, _ := device.Generate()

	cases := []struct {
		name   string
		sender device.ID
		tokens []string
	}{
		{"sender", second.ID, []string{"ef01"}},
		{"other sender", first, []string{"abcd"}},
		{"no sender", "", []string{"abcd", "ef01"}},
		{"sender without a token", silent, []string{"abcd", "ef01"}},
		{"removed sender", gone.ID, []string{"abcd", "ef01"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sender := &pushtest.Sender{}
			n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
			n.TurnEnded(context.Background(), TurnEnd{ChatID: "claude:s1", Sender: c.sender, Kind: "finished"})
			n.NeedsYouAlert(context.Background(), NeedsYou{ChatID: "claude:s1", Sender: c.sender, Ask: "Bash: ls"})
			var got []string
			for _, call := range sender.Calls {
				got = append(got, call.Token)
			}
			slices.Sort(got)
			want := append(append([]string{}, c.tokens...), c.tokens...)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("pushed to %v, want %v", got, want)
			}
		})
	}
}

// A chat waiting on the user alerts with its title, who asks where, and what.
func TestNeedsYouReadsAsTheInAppAlert(t *testing.T) {
	store, _ := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
	n.NeedsYouAlert(context.Background(), NeedsYou{ChatID: "codex:c1", Agent: "codex", Project: "web",
		Title: "Deploy web", Prompt: "ship it", Question: true, Ask: "Which region? (+1 more)"})
	a := opened(t, store, sender.Calls[0].Payload)
	if a.Title != "Deploy web" || a.Subtitle != "Codex has a question in web" || a.Body != "Which region? (+1 more)" ||
		a.Fields["chat_id"] != "codex:c1" || a.Fields["kind"] != "needs_you" {
		t.Fatalf("alert %+v", a)
	}
	if sent := time.UnixMilli(a.At); time.Since(sent) > time.Minute || time.Since(sent) < 0 {
		t.Fatalf("sent at %v", sent)
	}
}

// A message sent mid-turn says who wrote and what, breaks through no Focus,
// and has its own place beside the chat's approval alert.
func TestMessagedCarriesTheMessage(t *testing.T) {
	store, _ := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
	n.Messaged(context.Background(), NeedsYou{ChatID: "codex:c1", Agent: "codex", Project: "web", Title: "Time chat opens"})
	if len(sender.Calls) != 0 {
		t.Fatalf("an empty message sent %d pushes", len(sender.Calls))
	}
	n.Messaged(context.Background(), NeedsYou{ChatID: "codex:c1", Agent: "codex", Project: "web",
		Title: "Time chat opens", Ask: "Approve the prompt."})
	call := sender.Calls[0]
	a := opened(t, store, call.Payload)
	if a.Title != "Time chat opens" || a.Subtitle != "Codex messaged you in web" || a.Body != "Approve the prompt." ||
		a.Fields["chat_id"] != "codex:c1" || a.Fields["kind"] != "message" {
		t.Fatalf("alert %+v", a)
	}
	if call.CollapseID != pushseal.CollapseID(testKey, "message:codex:c1") || strings.Contains(string(call.Payload), "time-sensitive") {
		t.Fatalf("push %+v", call)
	}
}

func TestLowBatteryAlertsOnceUntilRecovered(t *testing.T) {
	store, _ := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	on := func(percent int) power.Battery { return power.Battery{Present: true, Percent: percent} }

	for _, b := range []power.Battery{on(20), on(10), on(9), on(8), on(12)} {
		n.Battery(ctx, b)
	}
	if len(sender.Calls) != 1 {
		t.Fatalf("sent %d pushes draining to 8%%, want 1", len(sender.Calls))
	}
	call := sender.Calls[0]
	if a := opened(t, store, call.Payload); call.CollapseID != pushseal.CollapseID(testKey, "battery") || a.Title != "Low battery" ||
		!strings.Contains(a.Body, "9%") {
		t.Fatalf("push = %+v, alert %+v", call, a)
	}

	// Back above the re-arm line, then down again: a second alert.
	n.Battery(ctx, on(16))
	n.Battery(ctx, on(5))
	// Plugged in re-arms too; charging at a low level never alerts.
	n.Battery(ctx, power.Battery{Present: true, Percent: 5, Charging: true, PluggedIn: true})
	n.Battery(ctx, power.Battery{Present: true, Percent: 3, PluggedIn: true})
	n.Battery(ctx, on(3))
	// A desktop Mac has no battery to run low.
	n.Battery(ctx, power.Battery{PluggedIn: true})
	if len(sender.Calls) != 3 {
		t.Fatalf("sent %d pushes, want 3", len(sender.Calls))
	}
}

func TestBatteryAlertsAgainBeforeAClosedMacSleeps(t *testing.T) {
	store, _ := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, percent := range []int{9, power.LowBattery, power.LowBattery - 1, power.LowBattery - 2} {
		n.Battery(t.Context(), power.Battery{Present: true, Percent: percent})
	}
	if len(sender.Calls) != 2 {
		t.Fatalf("sent %d pushes, want the low one and the one before sleep", len(sender.Calls))
	}
	if a := opened(t, store, sender.Calls[1].Payload); a.Title != "Battery almost empty" || !strings.Contains(a.Body, "4%") {
		t.Fatalf("alert = %+v", a)
	}
}

func TestGrantedFiltersTargetsAtTheRelayExpiryBoundary(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	cutoff := now.Add(-7 * 24 * time.Hour).UnixMilli()
	for _, tc := range []struct {
		name   string
		target *device.PushTarget
		skip   bool
	}{
		{"exactly seven days", &device.PushTarget{GrantedAt: cutoff}, false},
		{"seven days plus one millisecond", &device.PushTarget{GrantedAt: cutoff - 1}, true},
		{"missing", nil, true},
		{"zero timestamp", &device.PushTarget{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target
			if target != nil {
				if expired := pushgate.GrantExpired(time.UnixMilli(target.GrantedAt), now); expired != tc.skip {
					t.Fatalf("GrantExpired = %t, want %t", expired, tc.skip)
				}
			}
			peer := device.Peer{Push: target, PushToStart: target, Activity: target, StepsStart: target}
			got := Granted(peer, now)
			for _, field := range []*device.PushTarget{got.Push, got.PushToStart, got.Activity, got.StepsStart} {
				if (field == nil) != tc.skip {
					t.Fatalf("unexpected target %v", field)
				}
			}
		})
	}
}

func TestGrantedFiltersOnlyTheStepSnapshot(t *testing.T) {
	now := time.Now()
	fresh := device.PushTarget{GrantedAt: now.UnixMilli()}
	stale := device.PushTarget{GrantedAt: now.Add(-8 * 24 * time.Hour).UnixMilli()}
	peer := device.Peer{Steps: map[string]device.PushTarget{"one": stale, "two": stale, "three": fresh}}
	got := Granted(peer, now)
	if len(got.Steps) != 1 || got.Steps["three"].GrantedAt != fresh.GrantedAt || len(peer.Steps) != 3 {
		t.Fatalf("filtered steps %v, stored steps %v", got.Steps, peer.Steps)
	}
}

func TestExpiredSenderGrantFallsBackOnlyForChatAlerts(t *testing.T) {
	store, other := storeWithPhones(t)
	phone, _ := device.Generate()
	if err := store.Add(device.Peer{ID: phone.ID, Public: phone.Public}); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, phone.ID)
	host := store.Identity().ID
	sender := &pushtest.Sender{}
	var logs bytes.Buffer
	n := New(store, sender, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	registerAndSend := func(at time.Time) {
		t.Helper()
		target := phone.GrantPush(host, device.PushTarget{
			Service: device.PushFCM, Token: "fcm:1", GrantedAt: at.UnixMilli(),
		})
		if err := store.RegisterPush(phone.ID, "", target); err != nil {
			t.Fatal(err)
		}
		n.AssistantStopped(t.Context(), phone.ID, "Voice", "session")
		n.TurnEnded(t.Context(), TurnEnd{ChatID: "claude:s1", Sender: phone.ID, Kind: "finished"})
	}
	registerAndSend(time.Now().Add(-8 * 24 * time.Hour))
	if len(sender.Calls) != 1 || sender.Calls[0].Grant.Device != other || sender.Calls[0].Token != "abcd" {
		t.Fatalf("expected only a fallback to the other phone, got %d pushes", len(sender.Calls))
	}
	if alert := opened(t, store, sender.Calls[0].Payload); alert.Fields["kind"] != "turn_end" {
		t.Fatalf("unexpected fallback alert: %v", alert.Fields["kind"])
	}
	sender.Calls = nil
	registerAndSend(time.Now())
	if strings.Count(logs.String(), "grant expired") != 2 || strings.Count(logs.String(), "kind=alert") != 2 {
		t.Fatalf("expected a log for each skipped alert, got %q", logs.String())
	}
	var kinds []string
	deliver := func(_ context.Context, req pushgate.PushRequest) error {
		kinds = append(kinds, openedData(t, store, req.Payload)["alert_kind"])
		return nil
	}
	gate := pushgate.New(nil, nil).WithFCM(deliver, nil, []device.ID{phone.ID})
	for _, req := range sender.Calls {
		if err := gate.Send(t.Context(), host, "", req); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(kinds, []string{"assistant_stopped", "turn_end"}) {
		t.Fatalf("alerts after renewal: %v", kinds)
	}
}

func TestAndroidGetsTheAlertAsADataMessage(t *testing.T) {
	store, _ := storeWithPhones(t)
	android, _ := device.Generate()
	if err := store.Add(device.Peer{ID: android.ID, Public: android.Public}); err != nil {
		t.Fatal(err)
	}
	fcm := android.GrantPush(store.Identity().ID, device.PushTarget{Service: device.PushFCM, Token: "fJ3x:APA91b"})
	if err := store.RegisterPush(android.ID, "", fcm); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, android.ID)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.NeedsYouAlert(context.Background(), NeedsYou{ChatID: "claude:s1", Agent: "claude", Title: "Approval needed", Ask: "Bash: npm test"})
	n.BrowserRequest(context.Background(), android.ID, "r1")

	var toAndroid []map[string]string
	for _, call := range sender.Calls {
		if call.Service != device.PushFCM {
			if !strings.Contains(string(call.Payload), `"aps"`) {
				t.Errorf("iOS got %s", call.Payload)
			}
			continue
		}
		data := openedData(t, store, call.Payload)
		if call.Priority != 10 || call.CollapseID != "" {
			t.Errorf("android push %+v", call)
		}
		toAndroid = append(toAndroid, data)
	}
	if len(toAndroid) != 2 {
		t.Fatalf("android got %d", len(toAndroid))
	}
	if a := toAndroid[0]; a["kind"] != "alert" || a["title"] != "Approval needed" || a["chat_id"] != "claude:s1" ||
		a["collapse"] != "claude:s1" || a["host_id"] != string(store.Identity().ID) {
		t.Errorf("alert %v", a)
	}
	if b := toAndroid[1]; b["kind"] != "alert" || b["alert_kind"] != "browser_request" || b["request_id"] != "r1" {
		t.Errorf("browser request %v", b)
	}
}

// A turn's end reads as the chat's title, the user's message, then the recap;
// a chat named by its message shows it once, and a failure says so.
func TestTurnEndText(t *testing.T) {
	cases := []struct {
		name                  string
		end                   TurnEnd
		title, subtitle, body string
	}{
		{"titled", TurnEnd{Title: "Login bug", Prompt: "Fix it\nplease", Summary: "Fixed."},
			"Login bug", "Fix it please", "Fixed."},
		{"named by its message", TurnEnd{Title: "Fix the login…", Prompt: "Fix the login bug", Summary: "Fixed."},
			"Fix the login bug", "", "Fixed."},
		{"untitled", TurnEnd{Prompt: "Fix it", Summary: "Fixed."}, "Fix it", "", "Fixed."},
		{"failed", TurnEnd{Title: "Login bug", Prompt: "Fix it", Kind: "failed", Error: "rate limited"},
			"Login bug", "Fix it", "Failed: rate limited"},
		{"nothing", TurnEnd{Agent: "claude", Project: "web", Kind: "stopped"},
			"Task stopped", "", "Claude stopped in web"},
	}
	for _, c := range cases {
		m := c.end.note("h1")
		if m.title != c.title || m.subtitle != c.subtitle || m.body != c.body {
			t.Errorf("%s: got %q / %q / %q", c.name, m.title, m.subtitle, m.body)
		}
	}
}

// A connected app and a new device tell every phone but the one that did it,
// with a tap that opens the right screen.
func TestAccessAlertsSkipWhoDidIt(t *testing.T) {
	store, _ := storeWithPhones(t)
	second, _ := device.Generate()
	if err := store.Add(device.Peer{ID: second.ID, Public: second.Public, Label: "Pixel"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterPush(second.ID, "", second.GrantPush(store.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "ef01", Environment: "sandbox"})); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, second.ID)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.AppConnected(context.Background(), AppConnected{App: "Claude", Tools: "all tools", By: second.ID})
	joined, _ := store.Peer(second.ID)
	n.DevicePaired(context.Background(), joined)

	if len(sender.Calls) != 2 || sender.Calls[0].Token != "abcd" || sender.Calls[1].Token != "abcd" {
		t.Fatalf("pushed %+v", sender.Calls)
	}
	connected := opened(t, store, sender.Calls[0].Payload)
	if connected.Title != "Claude connected" || !strings.Contains(connected.Body, "Allowed from Pixel") ||
		connected.Fields["kind"] != "app_connected" {
		t.Errorf("connected %+v", connected)
	}
	paired := opened(t, store, sender.Calls[1].Payload)
	if paired.Title != "New device paired" || !strings.HasPrefix(paired.Body, "Pixel can now reach") ||
		paired.Fields["kind"] != "device_paired" {
		t.Errorf("paired %+v", paired)
	}
}

// A removed device tells every phone but the one that removed it, and the
// removed device itself, on the push target it had.
func TestDeviceRemovedTellsTheOthersAndItself(t *testing.T) {
	store, remover := storeWithPhones(t)
	lost, _ := device.Generate()
	if err := store.Add(device.Peer{ID: lost.ID, Public: lost.Public, Label: "Old iPad"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterPush(lost.ID, "", lost.GrantPush(store.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "9999", Environment: "sandbox"})); err != nil {
		t.Fatal(err)
	}
	keyed(t, store, lost.ID)
	removed, _ := store.Peer(lost.ID)
	if err := store.Revoke(remover, lost.ID); err != nil {
		t.Fatal(err)
	}
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.DeviceRemoved(context.Background(), removed, "")
	if len(sender.Calls) != 2 || sender.Calls[0].Token != "abcd" || sender.Calls[1].Token != "9999" {
		t.Fatalf("pushed %+v", sender.Calls)
	}
	if told := opened(t, store, sender.Calls[0].Payload); told.Title != "Device removed" || told.Fields["kind"] != "device_removed" ||
		!strings.HasPrefix(told.Body, "Old iPad can no longer") {
		t.Errorf("the others got %+v", told)
	}

	sender.Calls = nil
	n.DeviceRemoved(context.Background(), removed, remover)
	if len(sender.Calls) != 1 || sender.Calls[0].Token != "9999" {
		t.Fatalf("with the remover skipped, pushed %+v", sender.Calls)
	}
}

// A plugin key made from the machine tells every phone; revoked from a phone,
// every other one.
func TestPluginKeyTellsTheOthers(t *testing.T) {
	store, first := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n.PluginKey(context.Background(), "lab", true, "")
	if len(sender.Calls) != 1 {
		t.Fatalf("made from the machine pushed %+v", sender.Calls)
	}
	if made := opened(t, store, sender.Calls[0].Payload); made.Title != "New key for the lab plugin" ||
		made.Fields["kind"] != "plugin_key" || made.Fields["plugin"] != "lab" {
		t.Errorf("made %+v", made)
	}
	sender.Calls = nil
	n.PluginKey(context.Background(), "lab", false, first)
	if len(sender.Calls) != 0 {
		t.Fatalf("the phone that revoked it was told: %+v", sender.Calls)
	}
}

func TestChatAlertsStackByProject(t *testing.T) {
	store, _ := storeWithPhones(t)
	host := string(store.Identity().ID)
	cases := []struct {
		name string
		end  TurnEnd
		want string
	}{
		{"repository", TurnEnd{ChatID: "claude:s1", CWD: "/w/web", RootCommit: "abc123"}, "project:abc123"},
		{"folder", TurnEnd{ChatID: "claude:s1", CWD: "/w/notes"}, "folder:" + host + ":/w/notes"},
		{"no folder", TurnEnd{ChatID: "claude:s1"}, "claude:s1"},
	}
	for _, c := range cases {
		sender := &pushtest.Sender{}
		n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
		n.TurnEnded(context.Background(), c.end)
		if len(sender.Calls) != 1 {
			t.Fatalf("%s: sent %d pushes", c.name, len(sender.Calls))
		}
		// Each chat still replaces only its own alert.
		if got := opened(t, store, sender.Calls[0].Payload).Thread; got != c.want {
			t.Errorf("%s: thread = %q, want %q", c.name, got, c.want)
		}
		if sender.Calls[0].CollapseID != pushseal.CollapseID(testKey, "end:claude:s1") {
			t.Errorf("%s: collapse = %q", c.name, sender.Calls[0].CollapseID)
		}
	}

	sender := &pushtest.Sender{}
	New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil))).
		NeedsYouAlert(context.Background(), NeedsYou{ChatID: "claude:s2", CWD: "/w/web", RootCommit: "abc123", Ask: "Bash: ls"})
	if got := opened(t, store, sender.Calls[0].Payload).Thread; got != "project:abc123" {
		t.Errorf("needs you: thread = %q", got)
	}
}

// A test alert goes to the phone it names, or to every phone that can take
// one, as it was written; a tap's fields ride along with this host's id.
// A phone with notifications off is woken for its turn's end, on either
// service, and the alert still goes to the phones that show it.
func TestQuietPhoneIsOnlyWokenForTurnEnds(t *testing.T) {
	for _, c := range []struct {
		target   device.PushTarget
		priority int
	}{
		{device.PushTarget{Service: device.PushAPNs, Token: "ef01", Environment: "sandbox", Quiet: true}, 0},
		{device.PushTarget{Service: device.PushFCM, Token: "fcm:1", Quiet: true}, 5},
	} {
		store, loud := storeWithPhones(t)
		phone, _ := device.Generate()
		if err := store.Add(device.Peer{ID: phone.ID, Public: phone.Public}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterPush(phone.ID, "", phone.GrantPush(store.Identity().ID, c.target)); err != nil {
			t.Fatal(err)
		}
		keyed(t, store, phone.ID)
		sender := &pushtest.Sender{}
		n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))

		n.TurnEnded(t.Context(), TurnEnd{ChatID: "claude:s1", Sender: phone.ID, Kind: "finished"})
		if len(sender.Calls) != 2 || sender.Calls[0].Grant.Device != phone.ID || sender.Calls[1].Grant.Device != loud {
			t.Fatalf("%s: turn end made %d pushes, want the quiet sender's then the other phone's", c.target.Service, len(sender.Calls))
		}
		if got := sender.Calls[0].Priority; got != c.priority {
			t.Errorf("%s: priority %d, want %d", c.target.Service, got, c.priority)
		}

		// A turn it didn't send doesn't wake it.
		sender.Calls = nil
		n.TurnEnded(t.Context(), TurnEnd{ChatID: "claude:s1", Kind: "finished"})
		if len(sender.Calls) != 1 || sender.Calls[0].Grant.Device != loud {
			t.Fatalf("%s: a turn no phone sent made %d pushes, want only the other phone's", c.target.Service, len(sender.Calls))
		}

		sender.Calls = nil
		n.NeedsYouAlert(t.Context(), NeedsYou{ChatID: "claude:s1", Sender: phone.ID, Ask: "Bash: ls"})
		n.AssistantStopped(t.Context(), phone.ID, "Voice", "session")
		if len(sender.Calls) != 1 || sender.Calls[0].Grant.Device != loud {
			t.Fatalf("%s: %d other alerts, want only the other phone's", c.target.Service, len(sender.Calls))
		}
		if sent := n.Test(t.Context(), phone.ID, TestAlert{Title: "Hello"}); sent != 0 {
			t.Errorf("%s: a test alert counted a quiet phone", c.target.Service)
		}
	}
}

func TestTestAlertGoesWhereItIsSent(t *testing.T) {
	store, id := storeWithPhones(t)
	sender := &pushtest.Sender{}
	n := New(store, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
	alert := TestAlert{Title: "Hello", Subtitle: "From a test", Body: "Body", Fields: map[string]string{"chat_id": "c1"}}

	if sent := n.Test(context.Background(), "", alert); sent != 1 || len(sender.Calls) != 1 {
		t.Fatalf("to everyone: sent %d, %d pushes, want 1", sent, len(sender.Calls))
	}
	a := opened(t, store, sender.Calls[0].Payload)
	if a.Title != "Hello" || a.Subtitle != "From a test" || a.Body != "Body" || a.Fields["chat_id"] != "c1" || a.Fields["host_id"] != string(store.Identity().ID) {
		t.Errorf("alert %+v", a)
	}
	if sent := n.Test(context.Background(), id, alert); sent != 1 || len(sender.Calls) != 2 {
		t.Fatalf("to the phone: sent %d, %d pushes, want 2", sent, len(sender.Calls))
	}
	if sent := n.Test(context.Background(), "nobody", alert); sent != 0 || len(sender.Calls) != 2 {
		t.Fatalf("to no one: sent %d, %d pushes", sent, len(sender.Calls))
	}
}
