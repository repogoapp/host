package push

import (
	"context"
	"errors"
	"testing"

	"github.com/repogoapp/host/internal/pushgate"
)

type counting struct{ sent int }

func (c *counting) Push(context.Context, pushgate.PushRequest) error { c.sent++; return nil }

func TestWhileSendsNothingOnceOff(t *testing.T) {
	on, service := false, &counting{}
	s := While(func() bool { return on }, service)
	if dead, err := Try(t.Context(), s, pushgate.PushRequest{}); dead || !errors.Is(err, ErrOff) || service.sent != 0 {
		t.Fatalf("off: dead %t, err %v, sent %d", dead, err, service.sent)
	}
	on = true
	if _, err := Try(t.Context(), s, pushgate.PushRequest{}); err != nil || service.sent != 1 {
		t.Fatalf("on: err %v, sent %d", err, service.sent)
	}
}
