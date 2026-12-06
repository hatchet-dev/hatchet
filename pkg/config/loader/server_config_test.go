package loader

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadServerConfigFile_GRPCMaxConnectionAge(t *testing.T) {
	cf, err := LoadServerConfigFile()
	require.NoError(t, err)

	assert.Zero(t, cf.Runtime.GRPCMaxConnectionAge, "disabled unless configured")

	t.Setenv("SERVER_GRPC_MAX_CONNECTION_AGE", "5m")

	cf, err = LoadServerConfigFile()
	require.NoError(t, err)

	assert.Equal(t, 5*time.Minute, cf.Runtime.GRPCMaxConnectionAge)
}
