package hostsetup

import (
	"context"
	"testing"

	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/testwait"
)

// slowTools answers each List with what the test sends it.
type slowTools struct{ answers chan []clitool.Install }

func (s slowTools) List(context.Context) []clitool.Install { return <-s.answers }
func (s slowTools) AccountKey(string) string               { return "" }

func signedIn(authed bool) []clitool.Install {
	return []clitool.Install{{Kind: "github", Category: clitool.CategorySourceControl, Installed: true, Authed: authed}}
}

func keeper(t *testing.T) (*Keeper, slowTools, chan Setup) {
	src, _ := sources(nil)
	tools := slowTools{make(chan []clitool.Install)}
	src.Tools = tools
	pushed := make(chan Setup, 4)
	return NewKeeper(t.Context(), src, func(s Setup) { pushed <- s }), tools, pushed
}

// idle waits for the check behind the last answer to end.
func idle(t *testing.T, k *Keeper) {
	t.Helper()
	testwait.For(t, "the check to end", func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.reading == nil
	})
}

func TestKeeperAnswersAtOnceAndPushesOnlyAChange(t *testing.T) {
	k, tools, pushed := keeper(t)
	first := make(chan Setup)
	go func() { first <- k.Get(t.Context(), false) }()
	tools.answers <- signedIn(false)
	if got := <-first; got.Tools[0].Authed {
		t.Fatalf("first = %+v", got)
	}
	idle(t, k)

	// The read behind this one is still waiting, and finds nothing new.
	k.Get(t.Context(), false)
	tools.answers <- signedIn(false)
	idle(t, k)

	if got := k.Get(t.Context(), false); got.Tools[0].Authed {
		t.Fatal("want the last answer while the check runs")
	}
	tools.answers <- signedIn(true)
	if got := <-pushed; !got.Tools[0].Authed {
		t.Fatalf("pushed %+v", got)
	}
	if len(pushed) != 0 {
		t.Fatal("an unchanged setup was pushed")
	}
}

func TestKeeperDropsAnOlderRead(t *testing.T) {
	k, tools, pushed := keeper(t)
	go k.Get(t.Context(), false)
	testwait.For(t, "the first read", func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.begun == 1
	})
	// The refresh starts later and lands first.
	k.mu.Lock()
	k.begun++
	k.last, k.kept = &Setup{Tools: signedIn(true)}, k.begun
	k.mu.Unlock()
	tools.answers <- signedIn(false)
	idle(t, k)
	if !k.last.Tools[0].Authed || len(pushed) != 0 {
		t.Fatal("a read begun earlier replaced a later one")
	}
}
