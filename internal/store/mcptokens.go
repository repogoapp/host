package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// MCPToken is an app outside RepoGo signed in to the MCP server, without its
// tokens: only their hashes are kept.
type MCPToken struct {
	ID             string
	Name           string
	PermissionMode string
	// Scope is the server the app signed in to: "" RepoGo's, "plugin:<name>"
	// that plugin's own.
	Scope string
	// Tools is what it may call on that server: method names, "plugin:<name>",
	// "hosts", or "*" for everything (repogomcp/grants.go).
	Tools []string
	// Milliseconds; LastUsedAt is zero until the app calls, ExpiresAt is
	// when its access token stops working.
	CreatedAt, LastUsedAt, ExpiresAt int64
}

// MCPSecrets are the hashes of one access and refresh token pair, and when
// each stops working (ms).
type MCPSecrets struct {
	AccessHash       []byte
	AccessExpiresAt  int64
	RefreshHash      []byte
	RefreshExpiresAt int64
}

// MCPRefresh is the token a refresh token belongs to: Current when it's the
// one to trade, else one a trade retired at RetiredAt (ms), Latest when no
// trade since. ExpiresAt is when the current one stops working.
type MCPRefresh struct {
	Token     MCPToken
	Current   bool
	Latest    bool
	RetiredAt int64
	ExpiresAt int64
}

const mcpTokenColumns = `id, name, permission_mode, scope, tools, created_at, COALESCE(last_used_at, 0), expires_at`

func scanMCPToken(row interface{ Scan(...any) error }, t *MCPToken, extra ...any) error {
	var tools string
	if err := row.Scan(append([]any{&t.ID, &t.Name, &t.PermissionMode, &t.Scope, &tools, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt}, extra...)...); err != nil {
		return err
	}
	return json.Unmarshal([]byte(tools), &t.Tools)
}

// MCPTokens is every token, newest first.
func (s *Store) MCPTokens() ([]MCPToken, error) {
	rows, err := s.db.Query(`SELECT ` + mcpTokenColumns + ` FROM state.mcp_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list mcp tokens: %w", err)
	}
	defer rows.Close()
	out := []MCPToken{}
	for rows.Next() {
		var t MCPToken
		if err := scanMCPToken(rows, &t); err != nil {
			return nil, fmt.Errorf("store: read mcp token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MCPTokenByHash is the token whose access token hashes to hash; false when
// there is none.
func (s *Store) MCPTokenByHash(hash []byte) (MCPToken, bool, error) {
	var t MCPToken
	err := scanMCPToken(s.db.QueryRow(`SELECT `+mcpTokenColumns+` FROM state.mcp_tokens WHERE hash = ?`, hash), &t)
	if errors.Is(err, sql.ErrNoRows) {
		return MCPToken{}, false, nil
	}
	if err != nil {
		return MCPToken{}, false, fmt.Errorf("store: read mcp token: %w", err)
	}
	return t, true, nil
}

// MCPTokenByRefresh is the token a refresh token hashing to hash belongs to,
// current or retired; false when it's neither.
func (s *Store) MCPTokenByRefresh(hash []byte) (MCPRefresh, bool, error) {
	var r MCPRefresh
	err := scanMCPToken(s.db.QueryRow(`SELECT `+mcpTokenColumns+`, refresh_expires_at
		FROM state.mcp_tokens WHERE refresh_hash = ?`, hash), &r.Token, &r.ExpiresAt)
	if err == nil {
		r.Current = true
		return r, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return MCPRefresh{}, false, fmt.Errorf("store: read mcp refresh token: %w", err)
	}
	err = scanMCPToken(s.db.QueryRow(`SELECT `+mcpTokenColumns+`, refresh_expires_at, r.retired_at,
		r.retired_at = (SELECT MAX(retired_at) FROM state.mcp_retired_refresh WHERE token_id = r.token_id)
		FROM state.mcp_retired_refresh r JOIN state.mcp_tokens ON mcp_tokens.id = r.token_id
		WHERE r.hash = ?`, hash), &r.Token, &r.ExpiresAt, &r.RetiredAt, &r.Latest)
	if errors.Is(err, sql.ErrNoRows) {
		return MCPRefresh{}, false, nil
	}
	if err != nil {
		return MCPRefresh{}, false, fmt.Errorf("store: read mcp refresh token: %w", err)
	}
	return r, true, nil
}

// AddMCPToken saves t with its first pair of tokens.
func (s *Store) AddMCPToken(t MCPToken, secrets MCPSecrets) error {
	tools, err := json.Marshal(t.Tools)
	if err != nil {
		return fmt.Errorf("store: save mcp token: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO state.mcp_tokens
		(id, name, hash, permission_mode, scope, tools, created_at, expires_at, refresh_hash, refresh_expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, secrets.AccessHash, t.PermissionMode, t.Scope, string(tools), t.CreatedAt,
		secrets.AccessExpiresAt, secrets.RefreshHash, secrets.RefreshExpiresAt)
	if err != nil {
		return fmt.Errorf("store: save mcp token: %w", err)
	}
	return nil
}

// RotateMCPToken gives id a new pair of tokens; retired is the refresh token
// just traded, kept to catch a copy of it, traded at at (ms). Both or neither.
func (s *Store) RotateMCPToken(id string, secrets MCPSecrets, retired []byte, at int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: rotate mcp token: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE state.mcp_tokens SET hash = ?, expires_at = ?, refresh_hash = ?, refresh_expires_at = ? WHERE id = ?`,
		secrets.AccessHash, secrets.AccessExpiresAt, secrets.RefreshHash, secrets.RefreshExpiresAt, id); err != nil {
		return fmt.Errorf("store: rotate mcp token: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO state.mcp_retired_refresh (hash, token_id, retired_at) VALUES (?, ?, ?)`, retired, id, at); err != nil {
		return fmt.Errorf("store: rotate mcp token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: rotate mcp token: %w", err)
	}
	return nil
}

// SetMCPTokenTools replaces what id may call.
func (s *Store) SetMCPTokenTools(id string, tools []string) error {
	encoded, err := json.Marshal(tools)
	if err != nil {
		return fmt.Errorf("store: set mcp token tools: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE state.mcp_tokens SET tools = ? WHERE id = ?`, string(encoded), id); err != nil {
		return fmt.Errorf("store: set mcp token tools: %w", err)
	}
	return nil
}

// SetMCPTokenMode sets the most a chat app id starts or messages may get.
func (s *Store) SetMCPTokenMode(id, mode string) error {
	if _, err := s.db.Exec(`UPDATE state.mcp_tokens SET permission_mode = ? WHERE id = ?`, mode, id); err != nil {
		return fmt.Errorf("store: set mcp token mode: %w", err)
	}
	return nil
}

// TouchMCPToken records that id was used at (ms).
func (s *Store) TouchMCPToken(id string, at int64) error {
	if _, err := s.db.Exec(`UPDATE state.mcp_tokens SET last_used_at = ? WHERE id = ?`, at, id); err != nil {
		return fmt.Errorf("store: touch mcp token: %w", err)
	}
	return nil
}

// DeleteMCPToken removes id and the refresh tokens it retired; a token
// already gone is done.
func (s *Store) DeleteMCPToken(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete mcp token: %w", err)
	}
	defer tx.Rollback()
	for _, query := range []string{
		`DELETE FROM state.mcp_retired_refresh WHERE token_id = ?`,
		`DELETE FROM state.mcp_tokens WHERE id = ?`,
	} {
		if _, err := tx.Exec(query, id); err != nil {
			return fmt.Errorf("store: delete mcp token: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete mcp token: %w", err)
	}
	return nil
}
