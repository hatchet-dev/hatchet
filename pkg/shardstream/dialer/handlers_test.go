package dialer

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
	"github.com/hatchet-dev/hatchet/pkg/shardstream/handlers"
)

func acceptShardStream(t *testing.T) (string, <-chan *shardstream.Caller) {
	t.Helper()
	accepted := make(chan *shardstream.Caller, 1)
	endpoint := serveTestStream(t, func(stream shardstream.ShardStream_ConnectServer) error {
		caller, err := shardstream.AcceptGRPC(stream)
		if err != nil {
			return err
		}
		accepted <- caller
		<-caller.Done()
		return nil
	})

	return endpoint, accepted
}

func TestShardStreamCalls(t *testing.T) {
	endpoint, accepted := acceptShardStream(t)
	config := server.ShardStreamConfig{
		ConfigFileShardStream: server.ConfigFileShardStream{Token: "hss_test", URL: endpoint},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	logger := zerolog.Nop()
	backoff := time.Second
	go dialLeader(ctx, &logger, nil, config, handlers.New(nil, nil, ""), &backoff)

	var caller *shardstream.Caller
	select {
	case caller = <-accepted:
		defer caller.Close()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Exercise input validation without requiring a database.
	_, err := caller.Call(ctx, "get-shard-tenant-feature-usage", nil)
	require.ErrorContains(t, err, "tenantIds is required")
	_, err = caller.Call(ctx, "get-shard-tenant-feature-usage", []byte(`{"tenantIds":["00000000-0000-0000-0000-000000000001"],"day":"invalid"}`))
	require.ErrorContains(t, err, "invalid day")
	_, err = caller.Call(ctx, "get-shard-tenants-usage", nil)
	require.ErrorContains(t, err, "start is required")
	_, err = caller.Call(ctx, "ensure-shard-stream-credential", nil)
	require.ErrorContains(t, err, "unknown function")
	out, err := caller.Call(ctx, "shard-uptime-webhook", nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"configured":false}`, string(out))
}
