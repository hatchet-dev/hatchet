package dialer

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

type testService struct {
	shardstream.UnimplementedShardStreamServer
	connect func(shardstream.ShardStream_ConnectServer) error
}

func (s *testService) Connect(stream shardstream.ShardStream_ConnectServer) error {
	return s.connect(stream)
}

func serveTestStream(t *testing.T, connect func(shardstream.ShardStream_ConnectServer) error) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := shardstream.NewGRPCServer(&testService{connect: connect})
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	return "http://" + l.Addr().String() + shardstream.Path
}

type lockRepo struct {
	repository.SyncRepository
	pool fairpool.Handle
}

func (r *lockRepo) Pool() fairpool.Handle { return r.pool }

type testRepository struct {
	repository.Repository
	syncRepo repository.SyncRepository
}

func (r testRepository) Sync() repository.SyncRepository { return r.syncRepo }

func testConfig(repo repository.SyncRepository, endpoint string) *server.ServerConfig {
	sc := &server.ServerConfig{Layer: &database.Layer{V1: testRepository{syncRepo: repo}}}
	sc.ShardStream.Enabled = true
	sc.ShardStream.Token = "hss_test"
	sc.ShardStream.URL = endpoint
	return sc
}

func TestOneReplicaDials(t *testing.T) {
	repo := newLockRepo(t)
	var accepts atomic.Int32
	endpoint := serveTestStream(t, func(stream shardstream.ShardStream_ConnectServer) error {
		accepts.Add(1)
		caller, err := shardstream.AcceptGRPC(stream)
		if err != nil {
			return err
		}
		<-caller.Done()
		return nil
	})

	config := testConfig(repo, endpoint)
	stopFirst := Start(config)
	stopSecond := Start(config)
	t.Cleanup(stopFirst)
	t.Cleanup(stopSecond)

	require.Eventually(t, func() bool { return accepts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(2500 * time.Millisecond)
	require.Equal(t, int32(1), accepts.Load(), "a second replica dialed while the first held the lock")

	stopFirst()
	stopSecond()
	_, release, leader, err := lockStreamDialer(t.Context(), repo)
	require.NoError(t, err)
	require.True(t, leader)
	release()
}

func TestDialLockHandsOff(t *testing.T) {
	repo := newLockRepo(t)
	ctx := context.Background()
	_, release, leader, err := lockStreamDialer(ctx, repo)
	require.NoError(t, err)
	require.True(t, leader)

	// The leader must leave the sole shared slot available to shard queries.
	var value int
	require.NoError(t, repo.Pool().QueryRow(ctx, "SELECT 1").Scan(&value))
	require.Equal(t, 1, value)

	_, _, second, err := lockStreamDialer(ctx, repo)
	require.NoError(t, err)
	require.False(t, second)

	release()
	_, nextRelease, next, err := lockStreamDialer(ctx, repo)
	require.NoError(t, err)
	require.True(t, next)
	nextRelease()
}

func TestDialFailureBackoffDoesNotReset(t *testing.T) {
	repo := newLockRepo(t)
	var dials atomic.Int32
	endpoint := serveTestStream(t, func(stream shardstream.ShardStream_ConnectServer) error {
		dials.Add(1)
		return errors.New("unavailable")
	})

	stop := Start(testConfig(repo, endpoint))

	time.Sleep(3300 * time.Millisecond)
	stop()
	got := dials.Load()
	require.GreaterOrEqual(t, got, int32(2))
	require.LessOrEqual(t, got, int32(3), "dial failures retried about once a second: %d", got)
}

func TestAcceptedStreamResetsBackoff(t *testing.T) {
	repo := newLockRepo(t)
	var dials atomic.Int32
	endpoint := serveTestStream(t, func(stream shardstream.ShardStream_ConnectServer) error {
		if dials.Add(1) == 3 {
			return stream.Send(&shardstream.Invocation{})
		}
		return errors.New("unavailable")
	})

	stop := Start(testConfig(repo, endpoint))
	defer stop()

	require.Eventually(t, func() bool { return dials.Load() >= 4 }, 6*time.Second, 20*time.Millisecond)
}

func newLockRepo(t *testing.T) *lockRepo {
	t.Helper()
	ctx := context.Background()
	container, err := postgres.Run(ctx, "postgres:17-alpine",
		postgres.WithDatabase("hatchet"),
		postgres.WithUsername("hatchet"),
		postgres.WithPassword("hatchet"),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(ctx) })

	connStr := container.MustConnectionString(ctx, "sslmode=disable")
	cfg, err := pgxpool.ParseConfig(connStr)
	require.NoError(t, err)
	cfg.MaxConns = 4
	pool, err := fairpool.NewWithConfig(ctx, cfg, fairpool.Options{
		SharedMaxPercent: 25,
		MaxWait:          time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.Eventually(t, func() bool {
		return pool.Unwrap().Ping(ctx) == nil
	}, 30*time.Second, 500*time.Millisecond)

	return &lockRepo{pool: pool.ForShared()}
}
