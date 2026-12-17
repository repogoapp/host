package stepactivity

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/pushgate"
	"github.com/repogoapp/host/internal/pushseal"
)

// android pairs an Android phone opted into plugins' activities with its one FCM token.
func (f *fixture) android(token string) *device.Identity {
	f.t.Helper()
	phone, _ := device.Generate()
	if err := f.devices.Add(device.Peer{ID: phone.ID, Public: phone.Public}); err != nil {
		f.t.Fatal(err)
	}
	f.keyed(phone.ID)
	target := phone.GrantPush(f.devices.Identity().ID, device.PushTarget{Service: device.PushFCM, Token: token})
	if err := f.devices.RegisterPush(phone.ID, device.PushStepsStart, target); err != nil {
		f.t.Fatal(err)
	}
	return phone
}

// androidPushes are the data messages sent to FCM, in order, each with its priority.
func (f *fixture) androidPushes() []map[string]string {
	var out []map[string]string
	for _, req := range f.sender.Calls {
		if req.Service != pushgate.ServiceFCM {
			continue
		}
		var outer map[string]string
		if err := json.Unmarshal(req.Payload, &outer); err != nil || len(outer) != 4 {
			f.t.Fatalf("not a sealed data message: %s", req.Payload)
		}
		plain, err := pushseal.Open(testKey, outer["host_id"], pushseal.FCM, "", pushseal.Envelope{V: 1, KID: outer["kid"], Box: outer["box"]})
		if err != nil {
			f.t.Fatalf("data message does not open: %v", err)
		}
		var data map[string]string
		_ = json.Unmarshal(plain, &data)
		data["priority"] = map[int]string{5: "normal", 10: "high"}[req.Priority]
		out = append(out, data)
	}
	return out
}

func TestExpiredGrantWaitsForRenewal(t *testing.T) {
	f := setup(t)
	phone := f.android("fcm:1")
	f.register(device.PushSteps, "vercel/deploy:web", "ac71")
	f.now = f.now.Add(8 * 24 * time.Hour)
	if err := f.d.Set("vercel", deploy); err != nil {
		t.Fatal(err)
	}
	if next := f.d.flush(t.Context()); len(f.sender.Calls) != 0 || !next.IsZero() {
		t.Fatalf("expired grants caused %d pushes, next wake %v", len(f.sender.Calls), next)
	}

	target := phone.GrantPush(f.devices.Identity().ID, device.PushTarget{
		Service: device.PushFCM, Token: "fcm:1", GrantedAt: f.now.UnixMilli(),
	})
	if err := f.devices.RegisterPush(phone.ID, device.PushStepsStart, target); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(updateInterval)
	f.d.TokensChanged()
	f.d.flush(t.Context())
	if pushes := f.androidPushes(); len(pushes) != 1 || pushes[0]["event"] != "start" {
		t.Fatalf("after renewal: %v", pushes)
	}
}

func TestAndroidGetsTheActivityAsDataMessages(t *testing.T) {
	f := setup(t)
	f.android("fcm:1")
	f.set("vercel", deploy)

	pushes := f.androidPushes()
	if len(pushes) != 1 {
		t.Fatalf("%d android pushes", len(pushes))
	}
	start := pushes[0]
	var state State
	_ = json.Unmarshal([]byte(start["state"]), &state)
	if start["kind"] != "steps" || start["event"] != "start" || start["priority"] != "high" ||
		start["key"] != "vercel/deploy:web" || start["project"] != "/Users/me/web" ||
		state.Title != "Deploying web" || state.Progress.Current != 0 {
		t.Fatalf("start %v, state %+v", start, state)
	}

	f.now = f.now.Add(updateInterval)
	f.set("vercel", deployAt(2, "Deploying", ""))
	update := f.androidPushes()[1]
	_ = json.Unmarshal([]byte(update["state"]), &state)
	if update["event"] != "update" || update["priority"] != "normal" || update["generation"] != start["generation"] ||
		update["revision"] <= start["revision"] || state.Progress.Current != 2 {
		t.Fatalf("update %v, state %+v", update, state)
	}

	f.now = f.now.Add(minGap)
	f.set("vercel", deployAt(4, "Live", Done))
	end := f.androidPushes()[2]
	_ = json.Unmarshal([]byte(end["state"]), &state)
	if end["event"] != "end" || end["priority"] != "high" || state.Status != Done || state.EndedAt == 0 {
		t.Fatalf("end %v, state %+v", end, state)
	}
	if len(f.d.live) != 0 {
		t.Error("activity still live")
	}
}
