package approvals_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	core "github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// A plugin's question opens under the plugin's name with its options and
// card, and its call answers what a phone picked. Nobody else may ask, and a
// plugin's read may not.
func TestAPluginAsks(t *testing.T) {
	h := testhost.New(t)
	params := json.RawMessage(`{"title":"Name it","asker":"forged","from":"other","path":"/p","card":"<Input name=\"name\"/>","options":[{"id":"create","label":"Create"}]}`)
	plugin := rpc.Caller{Scope: rpc.ScopeLocal, Plugin: "lab"}

	got := make(chan core.Answer, 1)
	go func() {
		out, err := h.Router.Call(t.Context(), plugin, "approvals.ask", params)
		if err != nil {
			t.Error(err)
		}
		var answer core.Answer
		_ = json.Unmarshal(out, &answer)
		got <- answer
	}()
	phone := rpc.Caller{Scope: rpc.ScopeRemote, Device: "phone"}
	var list core.ListResult
	testwait.For(t, "the question to open", func() bool {
		raw, err := h.Router.Call(t.Context(), phone, "approvals.list", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		return len(list.Approvals) > 0
	})
	open := list.Approvals[0]
	if open.Asker != "lab" || open.Path != "/p" || open.Card == "" || len(open.Options) != 2 || open.Options[1].Role != core.RoleCancel {
		t.Fatalf("the phones got %+v", open)
	}
	if open.ExpiresAt-open.OpenedAt != (10 * time.Minute).Milliseconds() {
		t.Errorf("unexpected default expiry: %+v", open)
	}
	// The second phone gets the first decision without seeing the first phone's form.
	for _, caller := range []rpc.Caller{phone, {Scope: rpc.ScopeRemote, Device: "other"}} {
		params := json.RawMessage(`{"id":"` + open.ID + `","option":"create","state":{"name":"Studio"},"by":"forged"}`)
		out, err := h.Router.Call(t.Context(), caller, "approvals.answer", params)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != `{"decision":"allowed","option":"create","by":"phone"}` {
			t.Errorf("phone got %s", out)
		}
	}
	if a := <-got; a.Decision != core.Allowed || a.Option != "create" || a.State["name"] != "Studio" || a.By != "phone" {
		t.Fatalf("the plugin got %+v", a)
	}

	if _, err := h.Router.Call(t.Context(), rpc.Caller{Scope: rpc.ScopeLocal}, "approvals.ask", params); errkind.Of(err) != errkind.Invalid {
		t.Errorf("a caller that is no plugin: %v", err)
	}
	reading := plugin
	reading.PluginRead = true
	if _, err := h.Router.Call(t.Context(), reading, "approvals.ask", params); !errors.Is(err, rpc.ErrReadOnly) {
		t.Errorf("a plugin's read: %v", err)
	}
}
