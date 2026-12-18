package shardmanaged

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type snapshotRepo struct {
	repository.SyncRepository
	fairpool.Handle
	t  *testing.T
	tx *snapshotTx
}

type snapshotTx struct {
	pgx.Tx
	committed bool
}

func (r *snapshotRepo) Pool() fairpool.Handle { return r }

func (r *snapshotRepo) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	require.Equal(r.t, pgx.RepeatableRead, opts.IsoLevel)
	require.Equal(r.t, pgx.ReadOnly, opts.AccessMode)
	r.tx = &snapshotTx{}
	return r.tx, nil
}

func (tx *snapshotTx) Commit(context.Context) error {
	tx.committed = true
	return nil
}

func (tx *snapshotTx) Rollback(context.Context) error { return pgx.ErrTxClosed }

func (r *snapshotRepo) ListShardIdentityUsers(_ context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error) {
	require.Same(r.t, r.tx, db)
	return nil, nil
}

func (r *snapshotRepo) ListShardIdentityTenants(_ context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityTenantsRow, error) {
	require.Same(r.t, r.tx, db)
	return nil, nil
}

func (r *snapshotRepo) ListShardIdentityMembers(_ context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityMembersRow, error) {
	require.Same(r.t, r.tx, db)
	return nil, nil
}

func TestEmptySnapshotUsesOneRepeatableRead(t *testing.T) {
	repo := &snapshotRepo{t: t}
	const empty = `{"users":[],"tenants":[],"members":[]}`
	data, err := Snapshot(t.Context(), repo)
	require.NoError(t, err)
	require.True(t, repo.tx.committed)
	require.JSONEq(t, empty, string(data))

	read := NewIdentity(repo, nil).Handlers()["read-shard-identity"]
	out, err := read(t.Context(), "read-shard-identity", nil)
	require.NoError(t, err)
	require.True(t, repo.tx.committed)
	require.JSONEq(t, `{"snapshot":`+empty+`}`, string(out))
}

func TestInvalidChangeRejectedBeforeWriting(t *testing.T) {
	apply := NewIdentity(nil, nil).Handlers()["apply-shard-identity"]
	for _, input := range []string{
		`{"changes":[{"kind":"unknown"}]}`,
		`{"changes":[{"kind":"user","tenant":{}}]}`,
		`{"changes":[{"kind":"member"}]}`,
		`{"changes":[{"kind":"tenant"}]}`,
	} {
		_, err := apply(t.Context(), "apply-shard-identity", []byte(input))
		require.ErrorContains(t, err, "invalid change")
	}
}
