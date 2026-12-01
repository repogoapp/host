package store

import (
	"reflect"
	"testing"
)

func TestMCPTokensFindRotateAndDelete(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tok := MCPToken{ID: "a1", Name: "Claude", PermissionMode: "approval-required", Scope: "plugin:deploys", Tools: []string{"*"}, CreatedAt: 5, ExpiresAt: 50}
	first := MCPSecrets{AccessHash: []byte("access-1"), AccessExpiresAt: 50, RefreshHash: []byte("refresh-1"), RefreshExpiresAt: 500}
	if err := db.AddMCPToken(tok, first); err != nil {
		t.Fatal(err)
	}
	if err := db.AddMCPToken(MCPToken{ID: "b2", Name: "Other", PermissionMode: "full-access", Tools: []string{"*"}, CreatedAt: 9}, first); err == nil {
		t.Fatal("two tokens shared an access hash")
	}
	if got, ok, err := db.MCPTokenByHash([]byte("access-1")); err != nil || !ok || !reflect.DeepEqual(got, tok) {
		t.Fatalf("by hash: %+v %v %v", got, ok, err)
	}
	if r, ok, err := db.MCPTokenByRefresh([]byte("refresh-1")); err != nil || !ok || !r.Current || r.ExpiresAt != 500 {
		t.Fatalf("by refresh: %+v %v %v", r, ok, err)
	}

	second := MCPSecrets{AccessHash: []byte("access-2"), AccessExpiresAt: 80, RefreshHash: []byte("refresh-2"), RefreshExpiresAt: 800}
	if err := db.RotateMCPToken("a1", second, []byte("refresh-1"), 60); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.MCPTokenByHash([]byte("access-1")); ok {
		t.Fatal("the old access token is still found")
	}
	if r, ok, err := db.MCPTokenByRefresh([]byte("refresh-1")); err != nil || !ok || r.Current || !r.Latest || r.RetiredAt != 60 {
		t.Fatalf("the retired refresh token: %+v %v %v", r, ok, err)
	}
	// Every retired one is kept, however many trades later, and the newest
	// is the latest.
	third := MCPSecrets{AccessHash: []byte("access-3"), AccessExpiresAt: 90, RefreshHash: []byte("refresh-3"), RefreshExpiresAt: 900}
	if err := db.RotateMCPToken("a1", third, []byte("refresh-2"), 85); err != nil {
		t.Fatal(err)
	}
	if r, ok, _ := db.MCPTokenByRefresh([]byte("refresh-1")); !ok || r.Current || r.Latest || r.RetiredAt != 60 {
		t.Fatalf("the first refresh token, two trades on: %+v %v", r, ok)
	}
	if r, ok, _ := db.MCPTokenByRefresh([]byte("refresh-2")); !ok || !r.Latest || r.RetiredAt != 85 {
		t.Fatalf("the second refresh token: %+v %v", r, ok)
	}
	if r, ok, _ := db.MCPTokenByRefresh([]byte("refresh-3")); !ok || !r.Current || r.Token.ExpiresAt != 90 {
		t.Fatalf("the new refresh token: %+v", r)
	}

	if err := db.TouchMCPToken("a1", 70); err != nil {
		t.Fatal(err)
	}
	list, err := db.MCPTokens()
	if err != nil || len(list) != 1 || list[0].LastUsedAt != 70 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := db.SetMCPTokenTools("a1", []string{"lab.ring"}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := db.MCPTokenByHash([]byte("access-3")); !reflect.DeepEqual(got.Tools, []string{"lab.ring"}) {
		t.Fatalf("tools after set: %v", got.Tools)
	}
	if err := db.DeleteMCPToken("a1"); err != nil {
		t.Fatal(err)
	}
	if list, err := db.MCPTokens(); err != nil || len(list) != 0 {
		t.Fatalf("after delete: %+v %v", list, err)
	}
	if _, ok, _ := db.MCPTokenByRefresh([]byte("refresh-1")); ok {
		t.Fatal("a retired refresh token outlived its app")
	}
}
