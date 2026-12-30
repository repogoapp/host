package ids

import (
	"regexp"
	"testing"
)

func TestNew(t *testing.T) {
	format := regexp.MustCompile(`^[0-9a-f]{32}$`)
	a, b := New(), New()
	if !format.MatchString(a) || !format.MatchString(b) || a == b {
		t.Fatalf("expected distinct 32-character hex IDs, got %q and %q", a, b)
	}
}
