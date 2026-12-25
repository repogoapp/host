package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// Where an app's opens are counted: by the device itself, or by the host
// each time it sees a new launch.
const (
	OpensDevice = "device"
	OpensSeen   = "seen"
)

// What an AppDevice is on.
const (
	OnSimulator = "simulator"
	OnPhone     = "phone"
)

// AppDevice is one app on one simulator or phone. To observe it, Builds is
// left out, and Opens is set only for OpensDevice.
type AppDevice struct {
	DeviceID, AppID, Kind, Platform, DeviceName, Version string
	// Install and Launch are marks that differ for each build and each
	// launch. Install is "" when the app isn't there, Launch when it isn't running.
	Install, Launch         string
	Builds, Opens           int
	OpensFrom               string
	LastBuildAt, LastUsedAt int64 // ms; 0 when unknown
	CheckedAt               int64
	Configuration           string // how the build was made; "" when unknown
}

const appDeviceColumns = `device_id, app_id, kind, platform, device_name, version, install, builds, last_build_at,
	launch, opens, opens_from, last_used_at, checked_at, configuration`

// ObserveApp keeps what a check saw: a changed install mark is one more
// build, a changed launch mark one more open. A change the device gives no
// time for is timed by the check.
func (s *Store) ObserveApp(a AppDevice) error {
	if a.Install == "" {
		_, err := s.db.Exec(`UPDATE state.app_devices SET install = '', checked_at = ? WHERE device_id = ? AND app_id = ?`,
			a.CheckedAt, a.DeviceID, a.AppID)
		if err != nil {
			return fmt.Errorf("store: app gone: %w", err)
		}
		return nil
	}
	if a.OpensFrom == OpensSeen && a.Launch != "" {
		a.Opens = 1
	}
	_, err := s.db.Exec(`INSERT INTO state.app_devices (`+appDeviceColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (device_id, app_id) DO UPDATE SET
			platform = excluded.platform, device_name = excluded.device_name, version = excluded.version,
			builds = builds + (install != excluded.install),
			last_build_at = CASE WHEN excluded.last_build_at > 0 THEN excluded.last_build_at
				WHEN install != excluded.install THEN excluded.checked_at ELSE last_build_at END,
			install = excluded.install,
			opens = CASE WHEN excluded.opens_from = '`+OpensDevice+`' THEN excluded.opens
				ELSE opens + (excluded.launch NOT IN ('', launch)) END,
			last_used_at = CASE WHEN excluded.last_used_at > 0 THEN excluded.last_used_at
				WHEN excluded.launch NOT IN ('', launch) THEN excluded.checked_at ELSE last_used_at END,
			launch = CASE excluded.launch WHEN '' THEN launch ELSE excluded.launch END,
			opens_from = excluded.opens_from, checked_at = excluded.checked_at,
			configuration = excluded.configuration`,
		a.DeviceID, a.AppID, a.Kind, a.Platform, a.DeviceName, a.Version, a.Install, a.LastBuildAt,
		a.Launch, a.Opens, a.OpensFrom, a.LastUsedAt, a.CheckedAt,
		sql.NullString{String: a.Configuration, Valid: a.Configuration != ""})
	if err != nil {
		return fmt.Errorf("store: observe app: %w", err)
	}
	return nil
}

// AppDevices is every device of kind seen holding one of ids, most recently built first.
func (s *Store) AppDevices(kind string, ids []string) ([]AppDevice, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := []any{kind}
	for _, id := range ids {
		args = append(args, id)
	}
	return s.queryAppDevices(`kind = ? AND app_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
}

// AllAppDevices is every app seen on every simulator and phone, most recently built first.
func (s *Store) AllAppDevices() ([]AppDevice, error) { return s.queryAppDevices(`TRUE`) }

func (s *Store) queryAppDevices(where string, args ...any) ([]AppDevice, error) {
	rows, err := s.db.Query(`SELECT `+appDeviceColumns+` FROM state.app_devices
		WHERE `+where+` AND install != '' ORDER BY last_build_at DESC, device_id, app_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read app devices: %w", err)
	}
	defer rows.Close()
	var out []AppDevice
	for rows.Next() {
		var a AppDevice
		var configuration sql.NullString
		if err := rows.Scan(&a.DeviceID, &a.AppID, &a.Kind, &a.Platform, &a.DeviceName, &a.Version, &a.Install, &a.Builds,
			&a.LastBuildAt, &a.Launch, &a.Opens, &a.OpensFrom, &a.LastUsedAt, &a.CheckedAt, &configuration); err != nil {
			return nil, err
		}
		a.Configuration = configuration.String
		out = append(out, a)
	}
	return out, rows.Err()
}
