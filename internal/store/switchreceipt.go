package store

import (
	"bytes"
	"database/sql"
	"encoding/json"

	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/idempotency"
)

const switchMethod = "chats.switch_agent"

// SwitchKey shares the device scope and retention of a regular send. Only
// the hash and routing outcome are durable, never the prompt or attachments.
type SwitchKey struct {
	Scope string
	Key   string
	Hash  []byte
}

type Delivery string

const (
	SwitchUnsent    Delivery = "unsent"
	SwitchUncertain Delivery = "uncertain"
	SwitchAccepted  Delivery = "accepted"
)

// Accepted means the manager took the turn. Its eventual result belongs
// to the turn, including a CLI failure before it wrote a transcript.
type SwitchReceipt struct {
	ChatID   ChatID   `json:"chat_id"`
	Position int      `json:"position"`
	TurnID   string   `json:"turn_id"`
	Delivery Delivery `json:"delivery"`
}

type SwitchAttempt struct {
	Key     SwitchKey
	TurnID  string
	Resume  bool
	ToModel string
	// Fork is the first message of a fork: a session it resumes is a copy
	// made for it, which no range of the chat names.
	Fork bool
	// Reserved means the manager granted this turn the chat's running slot.
	// The queue can contain the turn itself and messages waiting behind it.
	Reserved bool
}

func (s *Store) SwitchReceipt(k SwitchKey) (SwitchReceipt, bool, error) {
	hash, raw, ok, err := s.IdempotencyKey(k.Scope, switchMethod, k.Key)
	if err != nil || !ok {
		return SwitchReceipt{}, false, err
	}
	if !bytes.Equal(hash, k.Hash) {
		return SwitchReceipt{}, false, idempotency.ErrReused
	}
	var r SwitchReceipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return SwitchReceipt{}, false, err
	}
	return r, true, nil
}

// Inserting in the range transaction leaves no crash window between the
// switch and its retry record. A conflicting key rolls the whole cut back.
func (a SwitchAttempt) record(tx *sql.Tx, id ChatID, position int, at int64) error {
	k := a.Key
	if k.Scope == "" || k.Key == "" || len(k.Hash) == 0 || a.TurnID == "" {
		return ErrInvalid
	}
	data, err := json.Marshal(SwitchReceipt{ChatID: id, Position: position, TurnID: a.TurnID, Delivery: SwitchUnsent})
	if err != nil {
		return err
	}
	return insertSwitchKey(tx, k, data, at)
}

// Persist uncertainty before handing control to the agent. A restart at
// that point must never infer that dispatch is safe to repeat.
func (s *Store) AdvanceSwitch(k SwitchKey, r SwitchReceipt, next Delivery) (SwitchReceipt, error) {
	if !(r.Delivery == SwitchUnsent && next == SwitchUncertain || r.Delivery == SwitchUncertain && (next == SwitchAccepted || next == SwitchUnsent)) {
		return r, ErrInvalid
	}
	old, err := json.Marshal(r)
	if err != nil {
		return r, err
	}
	updated := r
	updated.Delivery = next
	data, err := json.Marshal(updated)
	if err != nil {
		return r, err
	}
	res, err := s.replaceSwitchResult(k, old, data)
	if err != nil {
		return r, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return r, err
	}
	if n != 1 {
		return r, chatswitch.ErrStale
	}
	return updated, nil
}
