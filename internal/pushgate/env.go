package pushgate

import (
	"log/slog"
	"os"
	"strings"

	"github.com/repogoapp/host/internal/appattest"
	"github.com/repogoapp/host/internal/device"
)

// FromEnv is a gate with the keys from the environment: APNs for iOS, FCM for
// Android, whose grants pass Play Integrity or come from a device in
// FCM_TRUSTED_DEVICES (test phones on builds Play didn't install, by their
// device ids, comma-separated). With no key at all it is nil, as on a local run.
func FromEnv(log *slog.Logger) (*Gate, error) {
	apns, fcm := apnsFromEnv(log), fcmFromEnv(log)
	if apns == nil && fcm == nil {
		log.Warn("pushgate: no APNs or FCM key; pushes are refused")
		return nil, nil
	}
	var verify VerifyApp
	if apns != nil {
		verifier, err := appattest.New(appID())
		if err != nil {
			return nil, err
		}
		verify = verifier.Verify
	}
	var trusted []device.ID
	for _, id := range strings.Split(os.Getenv("FCM_TRUSTED_DEVICES"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			trusted = append(trusted, device.ID(id))
		}
	}
	integrity := playIntegrityFromEnv(log)
	log.Info("pushgate: pushes on", "bundle", bundleID(), "apns", apns != nil, "fcm", fcm != nil,
		"play_integrity", integrity != nil, "trusted_devices", len(trusted))
	return New(apns, verify).WithFCM(fcm, integrity, trusted), nil
}
