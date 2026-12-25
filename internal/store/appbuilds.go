package store

import "fmt"

// keepAppBuilds is how many builds of an app each device keeps.
const keepAppBuilds = 30

// AppBuild is one build of a project's app the host started, for one
// simulator or phone. Its id is its action run's.
type AppBuild struct {
	ID, Platform, AppID, DeviceID, Project string
	// Code is the fingerprint of the app's code as the build started, "" when it couldn't be read.
	Code, Commit, Branch string
	Configuration        string
	Step                 string
	// In ms. The app was put on the device between InstallingAt and
	// InstalledAt, each 0 until the build gets there; EndedAt is 0 while it runs.
	StartedAt, InstallingAt, InstalledAt, EndedAt int64
}

const appBuildColumns = `id, platform, app_id, device_id, project, code, commit_id, branch, configuration, step,
	started_at, installing_at, installed_at, ended_at`

// InsertAppBuild keeps a build that has just started, and drops the oldest of
// that app there, never the last to be installed: its code is what's on the device.
func (s *Store) InsertAppBuild(b AppBuild) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: insert app build: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO state.app_builds (`+appBuildColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.Platform, b.AppID, b.DeviceID, b.Project, b.Code, b.Commit, b.Branch, b.Configuration, b.Step,
		b.StartedAt, b.InstallingAt, b.InstalledAt, b.EndedAt); err != nil {
		return fmt.Errorf("store: insert app build: %w", err)
	}
	const same = `platform = ? AND app_id = ? AND device_id = ?`
	if _, err := tx.Exec(`DELETE FROM state.app_builds WHERE `+same+`
		AND id NOT IN (SELECT id FROM state.app_builds WHERE `+same+` ORDER BY started_at DESC, id DESC LIMIT ?)
		AND id NOT IN (SELECT id FROM state.app_builds WHERE `+same+` AND installed_at > 0 ORDER BY started_at DESC, id DESC LIMIT 1)`,
		b.Platform, b.AppID, b.DeviceID, b.Platform, b.AppID, b.DeviceID, keepAppBuilds, b.Platform, b.AppID, b.DeviceID); err != nil {
		return fmt.Errorf("store: trim app builds: %w", err)
	}
	return tx.Commit()
}

// UpdateAppBuild keeps how far a build has got.
func (s *Store) UpdateAppBuild(b AppBuild) error {
	if _, err := s.db.Exec(`UPDATE state.app_builds SET step = ?, installing_at = ?, installed_at = ?, ended_at = ? WHERE id = ?`,
		b.Step, b.InstallingAt, b.InstalledAt, b.EndedAt, b.ID); err != nil {
		return fmt.Errorf("store: update app build: %w", err)
	}
	return nil
}

// CurrentAppBuilds is, for each app on each device, its newest build and the
// last to be installed, with every build still running; oldest first.
func (s *Store) CurrentAppBuilds() ([]AppBuild, error) {
	const newest = `(SELECT id FROM state.app_builds n WHERE n.platform = b.platform AND n.app_id = b.app_id AND n.device_id = b.device_id`
	rows, err := s.db.Query(`SELECT ` + appBuildColumns + ` FROM state.app_builds b WHERE ended_at = 0
		OR id = ` + newest + ` ORDER BY started_at DESC, id DESC LIMIT 1)
		OR id = ` + newest + ` AND installed_at > 0 ORDER BY started_at DESC, id DESC LIMIT 1)
		ORDER BY started_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: read app builds: %w", err)
	}
	defer rows.Close()
	var out []AppBuild
	for rows.Next() {
		var b AppBuild
		if err := rows.Scan(&b.ID, &b.Platform, &b.AppID, &b.DeviceID, &b.Project, &b.Code, &b.Commit, &b.Branch, &b.Configuration,
			&b.Step, &b.StartedAt, &b.InstallingAt, &b.InstalledAt, &b.EndedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
