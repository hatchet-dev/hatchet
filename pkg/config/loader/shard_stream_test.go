package loader

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShardStreamRequiresOptIn(t *testing.T) {
	t.Setenv("SERVER_SHARD_STREAM_ENABLED", "")
	t.Setenv("SERVER_SHARD_STREAM_URL", "https://shards.example.test")
	t.Setenv("SERVER_SHARD_STREAM_TOKEN", "hss_test")
	cfg, err := LoadServerConfigFile()
	require.NoError(t, err)
	require.False(t, cfg.ShardStream.Enabled)

	t.Setenv("SERVER_SHARD_STREAM_ENABLED", "true")
	cfg, err = LoadServerConfigFile()
	require.NoError(t, err)
	require.True(t, cfg.ShardStream.Enabled)
	require.Equal(t, "https://shards.example.test", cfg.ShardStream.URL)
	require.Equal(t, "hss_test", cfg.ShardStream.Token)
}
