package repository

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestShardStreamCredentialIsEncryptedAtRest(t *testing.T) {
	enc := newTestEncryption(t)
	repo := NewSyncRepository(nil, nil).(*syncRepository)
	ConfigureSyncEncryption(repo, enc)
	db := &credentialMemory{}

	const token = "hss_plaintext-credential"
	const streamURL = "https://shards.example.com/api/v1/control-plane/shard-stream"
	require.NoError(t, repo.SetShardStreamCredential(context.Background(), db, token, streamURL))
	require.NotEqual(t, token, db.tokenEnc)
	require.NotContains(t, db.tokenEnc, "plaintext-credential")

	gotToken, gotURL, ok, err := repo.GetShardStreamCredential(context.Background(), db)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, token, gotToken)
	require.Equal(t, streamURL, gotURL)

	other := newTestEncryption(t)
	db.tokenEnc, err = other.EncryptString(token, shardStreamCredentialDataID)
	require.NoError(t, err)
	_, _, _, err = repo.GetShardStreamCredential(context.Background(), db)
	require.Error(t, err)
}

func TestShardStreamCredentialRefusesPlaintextWithoutEncryption(t *testing.T) {
	repo := NewSyncRepository(nil, nil)
	db := &credentialMemory{}
	err := repo.SetShardStreamCredential(context.Background(), db, "hss_secret", "https://shards.example.com/stream")
	require.ErrorContains(t, err, "encryption is not configured")
	require.Empty(t, db.tokenEnc)

	_, _, ok, err := repo.GetShardStreamCredential(context.Background(), db)
	require.ErrorContains(t, err, "encryption is not configured")
	require.False(t, ok)
}

func newTestEncryption(t *testing.T) encryption.EncryptionService {
	t.Helper()
	master, privateKey, publicKey, _, err := encryption.GenerateLocalKeys()
	require.NoError(t, err)
	enc, err := encryption.NewLocalEncryption(master, privateKey, publicKey)
	require.NoError(t, err)
	return enc
}

type credentialMemory struct {
	tokenEnc string
	url      string
	set      bool
}

func (m *credentialMemory) Exec(_ context.Context, _ string, args ...interface{}) (pgconn.CommandTag, error) {
	m.tokenEnc = args[0].(string)
	m.url = args[1].(string)
	m.set = true
	return pgconn.NewCommandTag("INSERT 1"), nil
}

func (m *credentialMemory) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, nil
}

func (m *credentialMemory) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	if !m.set {
		return credentialRow{err: pgx.ErrNoRows}
	}
	return credentialRow{vals: []any{m.tokenEnc, m.url}}
}

func (m *credentialMemory) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}

func (m *credentialMemory) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	return nil
}

type credentialRow struct {
	vals []any
	err  error
}

func (r credentialRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		*(dest[i].(*string)) = r.vals[i].(string)
	}
	return nil
}

var _ sqlcv1.DBTX = (*credentialMemory)(nil)
