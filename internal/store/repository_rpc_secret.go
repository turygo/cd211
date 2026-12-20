package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/turygo/cd211/internal/rpckey"
	storedb "github.com/turygo/cd211/internal/store/sqlc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Compile-time check that the store satisfies the aria2 RPC secret
// persistence contract.
var _ rpckey.Repository = (*Store)(nil)

// GetRPCSecret 返回密钥摘要、元数据和已保存的明文；旧密钥的明文为空。
func (s *Store) GetRPCSecret(ctx context.Context) (rpckey.Key, error) {
	row, err := s.queries.GetRPCSecret(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return rpckey.Key{}, rpckey.ErrNotFound
	}
	if err != nil {
		return rpckey.Key{}, fmt.Errorf("get aria2 RPC secret: %w", err)
	}
	return rpcKeyFromDB(row)
}

// GenerateRPCSecret 创建或重新启用唯一的 aria2 RPC 密钥，保存并返回生成的明文。
func (s *Store) GenerateRPCSecret(ctx context.Context, now time.Time) (rpckey.Secret, error) {
	if now.IsZero() {
		return "", errors.New("aria2 RPC secret generation time is required")
	}
	secret, err := rpckey.Generate()
	if err != nil {
		return "", err
	}
	keyHash := rpckey.Hash(secret)
	keyHint := rpckey.Hint(secret)
	now = now.UTC()
	err = s.queries.InsertRPCSecret(ctx, storedb.InsertRPCSecretParams{
		KeyHash:   keyHash,
		KeyHint:   keyHint,
		KeySecret: string(secret),
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err == nil {
		return secret, nil
	}
	if !rpcKeyRowConflict(err) {
		return "", fmt.Errorf("insert aria2 RPC secret: %w", err)
	}
	updated, err := s.queries.ActivateRPCSecret(ctx, storedb.ActivateRPCSecretParams{
		KeyHash:   keyHash,
		KeyHint:   keyHint,
		KeySecret: string(secret),
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		return "", fmt.Errorf("reactivate aria2 RPC secret: %w", err)
	}
	if updated == 0 {
		return "", rpckey.ErrConflict
	}
	return secret, nil
}

// RevokeRPCSecret marks the single aria2 RPC secret row inactive under a
// CAS on row_version. Retaining the tombstone keeps row versions monotonic
// across revoke and regenerate cycles. Revoking an inactive key is idempotent;
// a stale version on an active key is ErrConflict.
func (s *Store) RevokeRPCSecret(ctx context.Context, expectedVersion int64) error {
	if expectedVersion < 0 {
		return errors.New("aria2 RPC secret version is invalid")
	}
	updated, err := s.queries.RevokeRPCSecret(ctx, expectedVersion)
	if err != nil {
		return fmt.Errorf("revoke aria2 RPC secret: %w", err)
	}
	if updated == 0 {
		if _, err := s.queries.GetRPCSecret(ctx); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("read aria2 RPC secret after revoke miss: %w", err)
		}
		return rpckey.ErrConflict
	}
	return nil
}

func rpcKeyFromDB(row storedb.QbtApiKey) (rpckey.Key, error) {
	if row.Active != 1 || len(row.KeyHash) != 32 || row.KeyHint == "" || row.CreatedAt.IsZero() ||
		row.UpdatedAt.IsZero() || row.UpdatedAt.Before(row.CreatedAt) || row.RowVersion < 0 {
		return rpckey.Key{}, errors.New("stored aria2 RPC secret is invalid")
	}
	return rpckey.Key{
		Digest: row.KeyHash, Hint: row.KeyHint, CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt, RowVersion: row.RowVersion,
		Secret: rpckey.Secret(row.KeySecret),
	}, nil
}

func rpcKeyRowConflict(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY
}
