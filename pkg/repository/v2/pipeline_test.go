//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func queueOn(db sqlcv2.DBTX, sql string, n int) *pipelineResults {
	b := &pgx.Batch{}

	for range n {
		b.Queue(sql)
	}

	return db.SendBatch(context.Background(), b).(*pipelineResults)
}

func TestGenericStatementsAreSwitchedAroundAndKeepTheirResultPositions(t *testing.T) {
	p := NewPipeline()

	p.queue("BEGIN")
	custom := queueOn(p.DB(), "SELECT 1", 1)
	generic := queueOn(p.GenericDB(), "SELECT 2", 2)
	chunk := queueOn(p.GenericChunk(7), "SELECT 3", 1)
	after := queueOn(p.Chunk(7), "SELECT 4", 1)
	p.planCache(false)

	var sqls []string

	for _, qq := range p.batch.QueuedQueries {
		sqls = append(sqls, qq.SQL)
	}

	require.Equal(t, []string{
		"BEGIN",
		"SELECT 1",
		"SET LOCAL plan_cache_mode = auto",
		"SELECT 2",
		"SELECT 2",
		"SELECT 3",
		"SET LOCAL plan_cache_mode = force_custom_plan",
		"SELECT 4",
	}, sqls)

	require.Equal(t, 1, custom.next)
	require.Equal(t, 3, generic.next)
	require.Equal(t, 5, chunk.next)
	require.Equal(t, 7, after.next)
}

func TestPipelineWithoutGenericStatementsQueuesNoSwitch(t *testing.T) {
	p := NewPipeline()

	queueOn(p.DB(), "SELECT 1", 2)
	p.planCache(false)

	require.Equal(t, 2, p.Len())
}
