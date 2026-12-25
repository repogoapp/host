//go:build darwin && cgo

package capture

import "testing"

func TestPanelUndoesTheTurn(t *testing.T) {
	for _, c := range []struct {
		shape  frameShape
		fx, fy float64
		x, y   int
	}{
		{frameShape{1080, 2400, 0}, 0, 0, 0, 0},
		{frameShape{1080, 2400, 2}, 0, 0, 1079, 2399},
		// Turned a quarter: the frame's left-middle (the q key) is the panel's lower middle.
		{frameShape{2400, 1080, 3}, 0, 0.5, 540, 2399},
		{frameShape{2400, 1080, 1}, 0, 0.5, 540, 0},
	} {
		if x, y := c.shape.panel(c.fx, c.fy, 0, 0); x != c.x || y != c.y {
			t.Errorf("%+v (%v, %v) = (%d, %d), want (%d, %d)", c.shape, c.fx, c.fy, x, y, c.x, c.y)
		}
	}
}

// Folded, the frame is the cover but touches go by the inner screen's size.
func TestPanelOfAFoldedPhone(t *testing.T) {
	cover := frameShape{1080, 2342, 0}
	if x, y := cover.panel(0.5, 1, 2076, 2152); x != 1038 || y != 2151 {
		t.Errorf("cover's bottom middle = (%d, %d), want (1038, 2151)", x, y)
	}
	turned := frameShape{2342, 1080, 1}
	if x, y := turned.panel(0, 0.5, 2076, 2152); x != 1038 || y != 0 {
		t.Errorf("turned cover's left middle = (%d, %d), want (1038, 0)", x, y)
	}
}
