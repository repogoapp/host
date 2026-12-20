package push

import (
	"context"
	"log/slog"

	"github.com/repogoapp/host/internal/device"
)

// Outcome is what one Live Activity or Live Update push came to.
type Outcome int

const (
	Delivered Outcome = iota
	Failed            // worth trying again
	Dead              // the push service will never take this token
)

// Activity sends one Live Activity push (APNs) or Live Update data message
// (FCM) to the peer's token, sealed by seal, and says what came of it. It
// forgets nothing: each driver keeps its tokens its own way, so a Dead token
// is the caller's to drop. A payload that can't be sealed is Failed, a retry,
// never a dead token. pushType is empty for FCM. name prefixes the logs.
func Activity(ctx context.Context, s Sender, log *slog.Logger, name string, peer device.Peer, to device.PushTarget, pushType string, priority int, seal func() ([]byte, error)) Outcome {
	payload, err := seal()
	if err != nil {
		log.Error(name+": could not seal", "device", peer.ID, "err", err)
		return Failed
	}
	req := Request(peer, to)
	req.Payload, req.PushType, req.Priority = payload, pushType, priority
	dead, err := Try(ctx, s, req)
	service := "apns"
	if IsFCM(&to) {
		service = "fcm"
	}
	switch {
	case dead:
		log.Warn(name+": token is dead", "device", peer.ID, "service", service, "environment", to.Environment, "err", err)
		return Dead
	case err != nil:
		log.Debug(name+": not delivered", "device", peer.ID, "service", service, "err", err)
		return Failed
	}
	return Delivered
}
