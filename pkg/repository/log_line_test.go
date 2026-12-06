//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

// One COPY stores each line's own timestamp, and lines that share a timestamp list in write order.
func TestPutLogsKeepsTimestampsAndWriteOrder(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()

	tasks := createTaskRepository(pool)
	require.NoError(t, tasks.UpdateTablePartitions(ctx))

	shared := tasks.sharedRepository
	shared.v = validator.NewDefaultValidator()
	logs := &logLineRepositoryImpl{sharedRepository: shared}

	tenantId := uuid.New()
	explicit := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)

	line := func(message string, createdAt *time.Time) *CreateLogLineOpts {
		return &CreateLogLineOpts{
			TaskExternalId: uuid.New(),
			TaskId:         1,
			TaskInsertedAt: sqlchelpers.TimestamptzFromTime(time.Now()),
			CreatedAt:      createdAt,
			Message:        message,
		}
	}

	require.NoError(t, logs.PutLogs(ctx, tenantId, []*CreateLogLineOpts{
		line("first", nil),
		line("second", nil),
		line("earlier", &explicit),
		line("third", nil),
	}))

	list := func(direction string) []*sqlcv1.V1LogLine {
		rows, err := shared.queries.ListLogLines(ctx, pool, sqlcv1.ListLogLinesParams{
			Tenantid:         tenantId,
			Orderbydirection: direction,
		})
		require.NoError(t, err)

		return rows
	}

	messages := func(rows []*sqlcv1.V1LogLine) []string {
		res := make([]string, len(rows))
		for i, row := range rows {
			res[i] = row.Message
		}
		return res
	}

	asc := list("ASC")
	assert.Equal(t, []string{"earlier", "first", "second", "third"}, messages(asc))
	assert.True(t, explicit.Equal(asc[0].CreatedAt.Time), "stored %s, sent %s", asc[0].CreatedAt.Time, explicit)

	assert.Equal(t, []string{"third", "second", "first", "earlier"}, messages(list("DESC")))
}
