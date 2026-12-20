// Package rpckey implements the aria2 RPC secret.
package rpckey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Prefix is the fixed human-readable prefix of every aria2 RPC secret.
const Prefix = "rpc_"

// SecretBytes is the number of crypto-random bytes in the key payload.
const SecretBytes = 32

// SecretLength is the exact plaintext length of a well-formed key: Prefix plus
// 43 unpadded base64url characters encoding SecretBytes.
const SecretLength = len(Prefix) + 43

// HintSuffix is the number of final characters of the complete key shown in
// the display hint.
const HintSuffix = 6

// Sentinel errors owned by the aria2 RPC secret contract so consumers never
// need to import the store package.
var (
	// ErrNotFound is returned when no aria2 RPC secret row is configured.
	ErrNotFound = errors.New("rpckey: aria2 RPC secret is not configured")
	// ErrConflict is returned when a aria2 RPC secret lifecycle transition
	// fails its invariant.
	ErrConflict = errors.New("rpckey: aria2 RPC secret state changed")
)

// Secret 是可持久化并由已认证设置页读取的明文密钥。
type Secret string

// Key 保存唯一的 aria2 RPC 密钥；Digest 用于常量时间比较，Secret 供设置页读取。
type Key struct {
	Digest     []byte
	Secret     Secret `json:"-"`
	Hint       string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	RowVersion int64
}

// Repository is the durable single-row aria2 RPC secret boundary consumed
// by WebUI lifecycle operations and API authentication. *store.Store
// implements it.
type Repository interface {
	GetRPCSecret(context.Context) (Key, error)
	GenerateRPCSecret(context.Context, time.Time) (Secret, error)
	RevokeRPCSecret(context.Context, int64) error
}

// Generate returns a fresh aria2 RPC secret: Prefix plus base64.RawURLEncoding
// of SecretBytes crypto-random bytes.
func Generate() (Secret, error) {
	raw := make([]byte, SecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("aria2 RPC secret: crypto/rand unavailable: %w", err)
	}
	return Secret(Prefix + base64.RawURLEncoding.EncodeToString(raw)), nil
}

// Hash returns the SHA-256 digest of the secret.
func Hash(secret Secret) []byte {
	digest := sha256.Sum256([]byte(secret))
	return digest[:]
}

// Hint renders the display hint: the fixed prefix, a literal Unicode ellipsis,
// and the final HintSuffix characters of the complete key.
func Hint(secret Secret) string {
	if !Valid(secret) {
		return ""
	}
	return Prefix + "…" + string(secret[len(secret)-HintSuffix:])
}

// Valid reports whether the secret has the exact aria2 RPC secret shape:
// the fixed prefix, exact length, and a base64url payload decoding to exactly
// SecretBytes. It never depends on the secret's randomness.
func Valid(secret Secret) bool {
	if len(secret) != SecretLength || !strings.HasPrefix(string(secret), Prefix) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(string(secret[len(Prefix):]))
	if err != nil || len(raw) != SecretBytes {
		return false
	}
	return true
}

// Verify reports whether the secret matches the stored digest. Malformed
// secrets and wrong-length digests are rejected before any comparison; a
// well-formed secret is compared against the digest in constant time.
func Verify(secret Secret, digest []byte) bool {
	if !Valid(secret) || len(digest) != sha256.Size {
		return false
	}
	return subtle.ConstantTimeCompare(Hash(secret), digest) == 1
}
