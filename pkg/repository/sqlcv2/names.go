package sqlcv2

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// EventSequenceName mirrors the SQL function v2_event_sequence_name.
func EventSequenceName(partitionID int16) string {
	return fmt.Sprintf("v2_event_id_s%d", partitionID)
}

// EventTableName mirrors the SQL function v2_event_table_name.
func EventTableName(chunkID int64) string {
	return fmt.Sprintf("v2_stream_event_c%d", chunkID)
}

// eventTemplateTable is the table every log query is written against. A chunk-bound DBTX rewrites
// it to the chunk's own table before the statement is sent.
const eventTemplateTable = "v2_stream_event"

var rewriteCache sync.Map // "chunkID\x00sql" -> rewritten sql

// RewriteForChunk binds a log query to the chunk's table.
func RewriteForChunk(sql string, chunkID int64) string {
	if !strings.Contains(sql, eventTemplateTable) {
		return sql
	}

	key := fmt.Sprintf("%d\x00%s", chunkID, sql)

	if v, ok := rewriteCache.Load(key); ok {
		return v.(string)
	}

	// the template name is always followed by a space or newline in our queries; replacing the bare
	// name is safe because no other identifier in a log query contains it
	out := strings.ReplaceAll(sql, eventTemplateTable, EventTableName(chunkID))
	rewriteCache.Store(key, out)

	return out
}

// ChunkDB binds a real connection, pool or transaction to one chunk table, for log reads and for
// writes that are not pipelined.
func ChunkDB(db DBTX, chunkID int64) DBTX {
	return &chunkDB{db: db, chunkID: chunkID}
}

type chunkDB struct {
	db      DBTX
	chunkID int64
}

func (c *chunkDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	return c.db.Exec(ctx, RewriteForChunk(sql, c.chunkID), args...)
}

func (c *chunkDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	return c.db.Query(ctx, RewriteForChunk(sql, c.chunkID), args...)
}

func (c *chunkDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	return c.db.QueryRow(ctx, RewriteForChunk(sql, c.chunkID), args...)
}

func (c *chunkDB) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	for _, qq := range b.QueuedQueries {
		qq.SQL = RewriteForChunk(qq.SQL, c.chunkID)
	}

	return c.db.SendBatch(ctx, b)
}
