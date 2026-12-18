package capture

import (
	"slices"
	"testing"
)

func TestSubmitLoginChecksEveryKey(t *testing.T) {
	for _, limit := range []int{0, 1, 2, 3} {
		var keys []Key
		sent, err := submitLogin("a界", func() bool { return len(keys)/2 < limit }, func(k uint32, down bool) error {
			keys = append(keys, Key{Keysym: k, Down: down})
			return nil
		})
		want := []Key{{'a', true}, {'a', false}, {Keysym('界'), true}, {Keysym('界'), false}, {0xff0d, true}, {0xff0d, false}}
		if err != nil || sent != (limit == 3) || !slices.Equal(keys, want[:2*limit]) {
			t.Fatalf("limit %d: submitted %v, %v, keys %v", limit, sent, err, keys)
		}
	}
}
