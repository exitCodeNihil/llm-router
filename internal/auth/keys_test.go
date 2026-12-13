package auth

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

func TestResolveKeyRequiresLiveOwner(t *testing.T) {
	secret, hash, _ := GenerateKey()
	s := &snapshot.Snapshot{
		KeysByHash: map[[32]byte]*snapshot.Key{hash: {ID: "k1", UserID: "u1"}},
		UsersByID:  map[string]*snapshot.User{},
	}
	if ResolveKey(s, secret) != nil {
		t.Fatal("a key whose owner is disabled (absent from the snapshot) must not resolve")
	}
	s.UsersByID["u1"] = &snapshot.User{ID: "u1"}
	id := ResolveKey(s, secret)
	if id == nil || id.User == nil || id.User.ID != "u1" {
		t.Fatalf("live owner should resolve with the user attached, got %+v", id)
	}
	if sha256.Sum256([]byte(secret)) != hash {
		t.Fatal("hash mismatch")
	}
}

func TestCustomKey(t *testing.T) {
	for _, bad := range []string{"", "short-key-0123456", "has a space in it 0123456789", "tab\tinside-0123456789abc",
		"non-ascii-é-0123456789abc", strings.Repeat("k", 257)} {
		if _, _, err := CustomKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	secret := "sk-old.platform.key-0123456789"
	hash, display, err := CustomKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	if display != secret[:7] {
		t.Errorf("display %q, want a quarter of the value", display)
	}
	if _, d, _ := CustomKey(strings.Repeat("k", 256)); len(d) != 8 {
		t.Errorf("display of a long key is %d characters, want 8", len(d))
	}
	// Found without the llmr_ prefix.
	s := &snapshot.Snapshot{KeysByHash: map[[32]byte]*snapshot.Key{hash: {ID: "k1"}}}
	if id := ResolveKey(s, secret); id == nil || id.Key.ID != "k1" {
		t.Fatal("custom key not resolved")
	}
	if ResolveKey(s, secret+"x") != nil {
		t.Fatal("another value resolved")
	}
}
