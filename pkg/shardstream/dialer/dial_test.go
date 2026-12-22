package dialer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestDisabledStreamNeverTouchesDatabase(t *testing.T) {
	sc := &server.ServerConfig{}
	sc.ShardStream.Token = "hss_test"
	sc.ShardStream.URL = "https://shards.example.test"
	stop := Start(sc)
	stop()
}

type storedCredentialRepo struct {
	lockRepo
}

func (storedCredentialRepo) GetShardStreamCredential(context.Context, sqlcv1.DBTX) (string, string, bool, error) {
	return "hss_stored", "https://stored.example.test", true, nil
}

func TestCredentialUsesCompletePairs(t *testing.T) {
	var cfg server.ShardStreamConfig
	cfg.URL = "https://configured.example.test"
	token, endpoint, ok, err := Credential(t.Context(), &storedCredentialRepo{}, cfg)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "hss_stored", token)
	require.Equal(t, "https://stored.example.test", endpoint)

	cfg.Token = "hss_configured"
	token, endpoint, ok, err = Credential(t.Context(), nil, cfg)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, cfg.Token, token)
	require.Equal(t, cfg.URL, endpoint)
}
