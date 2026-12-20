package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/turygo/cd211/internal/rpckey"
	"github.com/turygo/cd211/internal/token"
)

func TestRPCSecretGenerateDisplayRevokeLifecycle(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

	if _, err := store.GetRPCSecret(ctx); !errors.Is(err, rpckey.ErrNotFound) {
		t.Fatalf("GetRPCSecret(empty) error = %v, want rpckey.ErrNotFound", err)
	}
	first, err := store.GenerateRPCSecret(ctx, now)
	if err != nil {
		t.Fatalf("GenerateRPCSecret() error = %v", err)
	}
	if !rpckey.Valid(first) || !strings.HasPrefix(string(first), rpckey.Prefix) {
		t.Fatalf("generated aria2 RPC secret = %q, want valid %s key", first, rpckey.Prefix)
	}
	info, err := store.GetRPCSecret(ctx)
	if err != nil {
		t.Fatalf("GetRPCSecret() error = %v", err)
	}
	if info.RowVersion != 0 || !info.CreatedAt.Equal(now) || !info.UpdatedAt.Equal(now) {
		t.Errorf("initial key = %+v, want metadata and version 0", info)
	}
	if info.Hint != rpckey.Hint(first) || !rpckey.Verify(first, info.Digest) {
		t.Errorf("initial aria2 RPC secret does not match generated key: %+v", info)
	}
	if info.Secret != first {
		t.Error("stored aria2 RPC secret does not retain the generated secret")
	}
	if _, err := store.GenerateRPCSecret(ctx, now.Add(time.Minute)); !errors.Is(err, rpckey.ErrConflict) {
		t.Errorf("second generate error = %v, want rpckey.ErrConflict", err)
	}
	if err := store.RevokeRPCSecret(ctx, 0); err != nil {
		t.Fatalf("RevokeRPCSecret() error = %v", err)
	}
	if _, err := store.GetRPCSecret(ctx); !errors.Is(err, rpckey.ErrNotFound) {
		t.Fatalf("GetRPCSecret() after revoke error = %v, want rpckey.ErrNotFound", err)
	}
	var revokedSecret string
	var revokedVersion int64
	if err := store.db.QueryRowContext(ctx, "SELECT key_secret, row_version FROM qbt_api_key WHERE id = 1").Scan(&revokedSecret, &revokedVersion); err != nil {
		t.Fatalf("read revoked key tombstone: %v", err)
	}
	if revokedSecret != "" || revokedVersion <= info.RowVersion {
		t.Error("revocation must clear the saved secret and advance the tombstone version")
	}
	if err := store.RevokeRPCSecret(ctx, 0); err != nil {
		t.Errorf("revoke absent error = %v, want idempotent success", err)
	}
	second, err := store.GenerateRPCSecret(ctx, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("generate after revoke error = %v", err)
	}
	current, err := store.GetRPCSecret(ctx)
	if err != nil {
		t.Fatalf("GetRPCSecret() after regenerate: %v", err)
	}
	if current.RowVersion <= revokedVersion {
		t.Errorf("regenerated key = %+v, want new metadata and monotonic version", current)
	}
	if current.Secret != second || current.Secret == first || !rpckey.Verify(second, current.Digest) || rpckey.Verify(first, current.Digest) {
		t.Error("regenerated aria2 RPC secret must expose and authenticate only the new secret")
	}
	if err := store.RevokeRPCSecret(ctx, info.RowVersion); !errors.Is(err, rpckey.ErrConflict) {
		t.Errorf("stale revoke error = %v, want rpckey.ErrConflict", err)
	}
}

func TestRPCSecretIsIndependent(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

	rpcSecret, err := store.GenerateRPCSecret(ctx, now)
	if err != nil {
		t.Fatalf("GenerateRPCSecret() error = %v", err)
	}
	nativeSecret, err := store.GenerateAPIToken(ctx, now)
	if err != nil {
		t.Fatalf("GenerateAPIToken() error = %v", err)
	}
	if token.Valid(token.Secret(rpcSecret)) {
		t.Error("aria2 RPC secret was accepted by native token shape validation")
	}
	if token.Valid(nativeSecret) && rpckey.Valid(rpckey.Secret(nativeSecret)) {
		t.Error("native token was accepted by aria2 RPC secret shape validation")
	}

	if err := store.RevokeRPCSecret(ctx, 0); err != nil {
		t.Fatalf("RevokeRPCSecret() error = %v", err)
	}
	if _, err := store.GetAPIToken(ctx); err != nil {
		t.Fatalf("native token unavailable after aria2 RPC secret revoke: %v", err)
	}
}
