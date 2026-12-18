package v2

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Pipeline collects the batches of several generated :batchexec / :batchone / :batchmany queries
// and sends them as ONE pgx batch: one network round trip and, outside an explicit transaction, one
// implicit transaction. Usage:
//
//	p := NewPipeline()
//	r1 := q.InsertEvent(ctx, p.Chunk(chunkID), events)
//	r2 := q.InsertActiveTask(ctx, p.DB(), tasks)
//	if err := p.Send(ctx, db); err != nil { ... }
//	r1.Exec(...); r2.Exec(...)   // results MUST be read in the order the queries were queued
//	err := p.Close()
//
// Reading results is optional: results of statements nobody reads (the plain writes queued
// between two reads) are skipped for the caller, and Close drains whatever is left and returns the
// first error of the whole batch, which is all a write-only caller needs.
type Pipeline struct {
	batch   *pgx.Batch
	results pgx.BatchResults
	sent    bool
	// cursor is how many statements' results have been consumed
	cursor int
	// skipErr is the first error met while skipping results nobody asked for
	skipErr error
	// hasTransactionID is set once takeTransactionID is queued
	hasTransactionID bool
	// genericOn is set while the statements queued last run under plan_cache_mode = auto
	genericOn bool
}

// planCache switches plan_cache_mode for the statements queued next, if it is not set so already.
func (p *Pipeline) planCache(auto bool) {
	if auto == p.genericOn {
		return
	}

	p.genericOn = auto

	if auto {
		p.batch.Queue("SET LOCAL plan_cache_mode = auto")
	} else {
		p.batch.Queue("SET LOCAL plan_cache_mode = force_custom_plan")
	}
}

// advanceTo consumes the results of statements before index.
func (p *Pipeline) advanceTo(index int) {
	for p.cursor < index {
		if _, err := p.results.Exec(); err != nil && p.skipErr == nil {
			p.skipErr = err
		}

		p.cursor++
	}
}

func NewPipeline() *Pipeline {
	return &Pipeline{batch: &pgx.Batch{}}
}

// Len is the number of statements queued so far.
func (p *Pipeline) Len() int {
	return p.batch.Len()
}

// takeTransactionID queues SELECT pg_current_xact_id() ahead of the pipeline's first event insert,
// once. A transaction gets its transaction id at its first write, and an insert takes the event's
// id from the sequence before it writes; the tail reader decides that no older event is still
// uncommitted by transaction id, so a writer's transaction id has to exist before its first event
// id does. A row lock ahead of the insert gives the same, but only when it finds a row.
func (p *Pipeline) takeTransactionID() {
	if p.hasTransactionID {
		return
	}

	p.hasTransactionID = true
	p.batch.Queue("SELECT pg_current_xact_id()")
}

// queue queues a statement whose result nobody reads (BEGIN, COMMIT): its error, if any, is Close's.
func (p *Pipeline) queue(sql string) {
	p.batch.Queue(sql)
}

// DB returns a DBTX that queues onto this pipeline.
func (p *Pipeline) DB() sqlcv2.DBTX {
	return &pipelineDB{p: p}
}

// Chunk returns a DBTX that queues onto this pipeline with log queries bound to the chunk's table.
func (p *Pipeline) Chunk(chunkID int64) sqlcv2.DBTX {
	return &pipelineDB{p: p, chunkID: chunkID, bound: true}
}

// GenericDB is DB for a statement that runs under plan_cache_mode = auto instead of the pool's
// force_custom_plan, which only a pipeline inside a transaction can do (SET LOCAL). It is for the
// write path's hottest statements: each runs thousands of times a second inside a write
// transaction, where planning it on every execution cost more server time than running it and held
// the transaction's row locks for that long; at 5000 tasks/s, custom plans for them halved the
// throughput. Under auto, Postgres still plans afresh whenever the cached generic plan costs more
// than the custom ones, so a small batch on a small table gets its own plan.
func (p *Pipeline) GenericDB() sqlcv2.DBTX {
	return &pipelineDB{p: p, generic: true}
}

// GenericChunk is Chunk under plan_cache_mode = auto (see GenericDB).
func (p *Pipeline) GenericChunk(chunkID int64) sqlcv2.DBTX {
	return &pipelineDB{p: p, chunkID: chunkID, bound: true, generic: true}
}

// Send executes everything queued in one round trip.
func (p *Pipeline) Send(ctx context.Context, db sqlcv2.DBTX) error {
	if p.sent {
		return errors.New("pipeline already sent")
	}

	p.sent = true

	if p.batch.Len() == 0 {
		return nil
	}

	p.results = db.SendBatch(ctx, p.batch)

	return nil
}

// Close drains unread results and reports the first error in the batch.
func (p *Pipeline) Close() error {
	if p.results == nil {
		return nil
	}

	err := p.results.Close()
	p.results = nil

	if p.skipErr != nil {
		return p.skipErr
	}

	return err
}

var errPipelineOnly = errors.New("a pipeline only accepts batch queries")

type pipelineDB struct {
	p       *Pipeline
	chunkID int64
	bound   bool
	generic bool
}

func (d *pipelineDB) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	// the switch goes ahead of the whole batch, so its results stay contiguous from start
	d.p.planCache(d.generic)

	start := len(d.p.batch.QueuedQueries)

	for _, qq := range b.QueuedQueries {
		if d.bound {
			qq.SQL = sqlcv2.RewriteForChunk(qq.SQL, d.chunkID)
		}

		d.p.batch.QueuedQueries = append(d.p.batch.QueuedQueries, qq)
	}

	return &pipelineResults{p: d.p, next: start}
}

func (d *pipelineDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errPipelineOnly
}

func (d *pipelineDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, errPipelineOnly
}

func (d *pipelineDB) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return errRow{}
}

type errRow struct{}

func (errRow) Scan(...any) error { return errPipelineOnly }

// pipelineResults is what a generated batch function holds in place of its own BatchResults. Reads
// are forwarded to the pipeline's single result stream at this query's own position, so result
// sets must be read in the order their queries were queued. Close is a no-op: the pipeline owns
// the stream.
type pipelineResults struct {
	p *Pipeline
	// next is the pipeline index of this query's next unread statement
	next int
}

var errNotSent = errors.New("pipeline results read before Send")

func (r *pipelineResults) seek() error {
	if r.p.results == nil {
		return errNotSent
	}

	if r.next < r.p.cursor {
		return errors.New("pipeline results read out of order")
	}

	r.p.advanceTo(r.next)
	r.next++
	r.p.cursor++

	return nil
}

func (r *pipelineResults) Exec() (pgconn.CommandTag, error) {
	if err := r.seek(); err != nil {
		return pgconn.CommandTag{}, err
	}

	return r.p.results.Exec()
}

func (r *pipelineResults) Query() (pgx.Rows, error) {
	if err := r.seek(); err != nil {
		return nil, err
	}

	return r.p.results.Query()
}

func (r *pipelineResults) QueryRow() pgx.Row {
	if err := r.seek(); err != nil {
		return seekErrRow{err: err}
	}

	return r.p.results.QueryRow()
}

type seekErrRow struct{ err error }

func (r seekErrRow) Scan(...any) error { return r.err }

func (r *pipelineResults) Close() error { return nil }

func (r *pipelineResults) Tx() pgx.Tx { return nil }
