package store

import (
	"encoding/json"
	"fmt"
)

// Option is one saved host option: its JSON value, when and by whom it was set.
type Option struct {
	Key       string
	Value     json.RawMessage
	ChangedAt int64
	ChangedBy string
}

// Options is every saved option; a key with no row is at its default.
func (s *Store) Options() ([]Option, error) {
	rows, err := s.db.Query(`SELECT key, value, changed_at, changed_by FROM state.options`)
	if err != nil {
		return nil, fmt.Errorf("store: read options: %w", err)
	}
	defer rows.Close()
	var out []Option
	for rows.Next() {
		var o Option
		var value string
		if err := rows.Scan(&o.Key, &value, &o.ChangedAt, &o.ChangedBy); err != nil {
			return nil, fmt.Errorf("store: read options: %w", err)
		}
		o.Value = json.RawMessage(value)
		out = append(out, o)
	}
	return out, rows.Err()
}

// SetOption saves one option, the last to arrive winning.
func (s *Store) SetOption(o Option) error {
	_, err := s.db.Exec(`INSERT INTO state.options (key, value, changed_at, changed_by) VALUES (?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, changed_at = excluded.changed_at, changed_by = excluded.changed_by`,
		o.Key, string(o.Value), o.ChangedAt, o.ChangedBy)
	if err != nil {
		return fmt.Errorf("store: save option %s: %w", o.Key, err)
	}
	return nil
}
