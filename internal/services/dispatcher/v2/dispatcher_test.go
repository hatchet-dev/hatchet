package v2

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func TestShutdown_DatabaseUnreachable_ReturnsNoError(t *testing.T) {
	t.Parallel()

	db, err := pgxpool.New(context.Background(), "postgres://test@127.0.0.1:1/test")
	require.NoError(t, err)
	t.Cleanup(db.Close)

	l := zerolog.Nop()

	stop, err := New(repov2.NewRepository(db, db, 24*time.Hour, nil, &l), nil, &l).Start()
	require.NoError(t, err)

	require.NoError(t, stop(), "invariant: a failed delete does not stop the rest of the engine's shutdown")
}
