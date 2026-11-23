// Package auth generates per-sandbox tokens and maps presented tokens back
// to sandboxes. Only SHA-256 digests of the tokens are kept.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"

	"github.com/issei-m/sbx-hostcall/internal/config"
)

// NewToken returns 32 random bytes encoded as unpadded base64url.
func NewToken() string {
	b := make([]byte, 32)
	rand.Read(b) // never returns an error; it aborts the process on failure
	return base64.RawURLEncoding.EncodeToString(b)
}

type entry struct {
	digest  [sha256.Size]byte
	sandbox *config.Sandbox
}

// Registry maps token digests to sandboxes. It is filled before serving
// starts and read-only afterwards.
type Registry struct {
	entries []entry
}

// Add records the digest of token for sandbox.
func (r *Registry) Add(token string, sandbox *config.Sandbox) {
	r.entries = append(r.entries, entry{digest: sha256.Sum256([]byte(token)), sandbox: sandbox})
}

// Len returns the number of registered sandboxes.
func (r *Registry) Len() int { return len(r.entries) }

// Lookup returns the sandbox owning token, or nil. Every entry is compared
// in constant time regardless of where a match is found.
func (r *Registry) Lookup(token string) *config.Sandbox {
	d := sha256.Sum256([]byte(token))
	var found *config.Sandbox
	for i := range r.entries {
		if subtle.ConstantTimeCompare(d[:], r.entries[i].digest[:]) == 1 {
			found = r.entries[i].sandbox
		}
	}
	return found
}
