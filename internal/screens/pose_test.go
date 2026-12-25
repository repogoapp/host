package screens

import (
	"slices"
	"testing"
)

// A fold made outside the app reaches whoever has the screen open, once, in
// whichever order simcap says the hinge stopped and the other panel lit.
func TestOutsideFoldShows(t *testing.T) {
	const cover, inner = `{"display":{"screen":1,"foldable":true,"cover":true}}`, `{"display":{"screen":3,"foldable":true}}`
	for _, c := range []struct {
		name string
		from Pose
		says []string
		want []Pose
	}{
		{"opened flat", PoseClosed, []string{cover, `{"hinge":0}`, inner, `{"hinge":180}`}, []Pose{PoseOpen}},
		{"shut", PoseOpen, []string{inner, `{"hinge":180}`, `{"hinge":0}`, cover}, []Pose{PoseClosed}},
		{"half open", PoseClosed, []string{cover, `{"hinge":0}`, `{"hinge":90}`, inner}, []Pose{PoseBook}},
		{"barely open: still on its cover", PoseClosed, []string{cover, `{"hinge":0}`, `{"hinge":81}`}, nil},
		{"nearly shut, on its cover", PoseBook, []string{inner, `{"hinge":90}`, `{"hinge":55}`, cover}, []Pose{PoseClosed}},
		{"nearly shut, still inside", PoseBook, []string{inner, `{"hinge":90}`, `{"hinge":50}`}, nil},
		// The app's own folds, their pose already shown when simcap catches up.
		{"the app opened it", PoseOpen, []string{inner, `{"hinge":180}`}, nil},
		{"the app shut it", PoseClosed, []string{cover, `{"hinge":0}`}, nil},
		{"the app half opened it", PoseBook, []string{`{"hinge":90}`, inner}, nil},
	} {
		duo, events := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator, Form: FormFoldable})
		duo.state.Pose, duo.cover = ptr(c.from), true
		for _, message := range c.says {
			duo.fromSimcap([]byte(message))
		}
		var got []Pose
		last := c.from
		for _, sent := range events.sent {
			if pose := *sent.(ViewChanged).State.Pose; pose != last {
				got, last = append(got, pose), pose
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: sent %v, want %v", c.name, got, c.want)
		}
	}
}

// Half open is a book or a laptop by how it's held, and keeps the name the host gave it.
func TestHalfOpenByHowItsHeld(t *testing.T) {
	for _, c := range []struct {
		was  Pose
		held int
		want Pose
		sent int
	}{
		{PoseClosed, 0, PoseBook, 1},
		{PoseOpen, 1, PoseLaptop, 1},
		{PoseLaptop, 0, PoseLaptop, 0},
		{PoseBook, 1, PoseBook, 0},
	} {
		fold, events := testController(Screen{ID: "fold", Platform: PlatformAndroid, Kind: KindEmulator, Form: FormFoldable})
		fold.state.Pose, fold.heldAt = ptr(c.was), ptr(c.held)
		fold.folded(PoseBook)
		if *fold.state.Pose != c.want || len(events.sent) != c.sent {
			t.Errorf("%s held %d: %s, sent %d, want %s, %d", c.was, c.held, *fold.state.Pose, len(events.sent), c.want, c.sent)
		}
	}
}
