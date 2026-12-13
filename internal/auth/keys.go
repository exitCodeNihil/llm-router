// Package auth resolves inbound credentials (gateway API keys, and later
// Entra/GCP identity tokens) to an Identity.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"time"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

const KeyPrefix = "llmr_"

// Identity is the resolved caller placed on the request context.
type Identity struct {
	Key  *snapshot.Key // nil for cloud-token callers
	User *snapshot.User
	Team *snapshot.Team
}

// ModelAllowed applies the model policy: a model must pass every restriction
// the caller carries — the team's, the user's and the key's. A nil list at
// any level means that level does not restrict. So an admin can pin a team
// or a person to a set of models once, and no key they mint can widen it.
// names are the requested model and, when it resolved through a pattern, that
// pattern ("claude-*"): a level passes when it lists either.
func (id *Identity) ModelAllowed(names ...string) bool {
	if id == nil {
		return false
	}
	if id.Team != nil && !allows(id.Team.AllowedModels, names) {
		return false
	}
	if id.User != nil {
		// A person's own policy wins; otherwise their teams decide, as the
		// union of what those teams allow.
		policy := id.User.AllowedModels
		if policy == nil {
			policy = id.User.TeamModels
		}
		if !allows(policy, names) {
			return false
		}
	}
	if id.Key != nil && !allows(id.Key.AllowedModels, names) {
		return false
	}
	return true
}

// allows reports whether a policy list admits any of names. A nil list does
// not restrict; an empty one admits nothing.
func allows(list map[string]bool, names []string) bool {
	if list == nil {
		return true
	}
	for _, n := range names {
		if list[n] {
			return true
		}
	}
	return false
}

// GenerateKey returns (secret, sha256 hash, display prefix).
func GenerateKey() (secret string, hash [32]byte, display string) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, 43) // 43 base62 chars ≈ 256 bits
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b[i] = alphabet[n.Int64()]
	}
	secret = KeyPrefix + string(b)
	return secret, sha256.Sum256([]byte(secret)), secret[:13]
}

// Custom key values are stored as an unsalted hash like generated ones, so a
// short one could be guessed; the upper bound keeps it a sane header value.
const (
	CustomKeyMinLen = 20
	CustomKeyMaxLen = 256
)

// CustomKey checks a key value an admin supplies in place of a generated one
// and returns its hash and display prefix. The prefix shows at most a quarter
// of the value, since nothing says how much of it is random.
func CustomKey(secret string) (hash [32]byte, display string, err error) {
	if len(secret) < CustomKeyMinLen || len(secret) > CustomKeyMaxLen {
		return hash, "", errors.New("key must be 20 to 256 characters")
	}
	for i := 0; i < len(secret); i++ {
		if c := secret[i]; c <= ' ' || c > '~' {
			return hash, "", errors.New("key must be printable ASCII without spaces")
		}
	}
	return sha256.Sum256([]byte(secret)), secret[:min(8, len(secret)/4)], nil
}

// ResolveKey looks up a bearer secret in the snapshot. Returns nil if unknown,
// disabled (not in snapshot), or expired. The secret need not carry KeyPrefix:
// a key created with a custom value has whatever form its old platform gave it.
func ResolveKey(s *snapshot.Snapshot, secret string) *Identity {
	h := sha256.Sum256([]byte(secret))
	k := s.KeysByHash[h]
	if k == nil {
		return nil
	}
	if k.ExpiresAt != nil && time.Now().After(*k.ExpiresAt) {
		return nil
	}
	id := &Identity{Key: k}
	if k.UserID != "" {
		// Disabled users are not in the snapshot. Their keys must die with
		// them rather than keep working with no user-level limits.
		id.User = s.UsersByID[k.UserID]
		if id.User == nil {
			return nil
		}
	}
	if k.TeamID != "" {
		id.Team = s.TeamsByID[k.TeamID]
	}
	return id
}
