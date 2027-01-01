package v2

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type noopPubSub struct{ msgqueue.PubSub }

func (noopPubSub) Pub(context.Context, msgqueue.Topic, *msgqueue.Message) error { return nil }

func (noopPubSub) Sub(msgqueue.Topic, msgqueue.MsgHandler) (func() error, error) {
	return func() error { return nil }, nil
}

func TestShutdown_DatabaseUnreachable_ReturnsNoError(t *testing.T) {
	t.Parallel()

	db, err := pgxpool.New(context.Background(), "postgres://test@127.0.0.1:1/test")
	require.NoError(t, err)
	t.Cleanup(db.Close)

	l := zerolog.Nop()

	s, err := New(WithRepository(repov2.NewRepository(db, db, 24*time.Hour, nil, &l)), WithPubSub(noopPubSub{}), WithLogger(&l))
	require.NoError(t, err)

	stop, err := s.Start()
	require.NoError(t, err)

	require.NoError(t, stop(), "invariant: a failed release does not stop the rest of the engine's shutdown")
}
