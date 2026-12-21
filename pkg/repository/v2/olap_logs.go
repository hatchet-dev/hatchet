package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Task log lines (section 8 of sql/schema/v2.sql, docs/plans/v2-phase1/05b-olap-core.md "Log lines"). The
// lines a task logs through the SDK (PutLog) are not events: they go straight into v2_log_line,
// best effort, through the writer below. PutLog resolves where the task's lines go (its namespace
// and version, once a minute per task) and queues the line; the writer inserts what has queued
// every logFlushInterval, or sooner when logFlushRows have, as one InsertLogLines statement per
// chunk of logInsertChunk lines, which writes the minute deltas of section 8 in the same statement. A
// batch whose insert fails is logged and dropped: nothing retries it, nothing records it in the
// event log, and a line queued when the queue is full is dropped as well. The readers (the task's
// and the tenant's log pages, the logs point metrics) read the table alone: there is no tail to
// merge, a line is visible once its batch committed, normally within a flush interval of its RPC
// (longer under a backlog: the flushes are sequential).

// ErrNoLogTask: the task putting a line does not exist for the tenant.
var ErrNoLogTask = errors.New("task run not found")

const (
	// logFlushInterval is how long a queued line nominally waits before its batch is inserted.
	logFlushInterval = 100 * time.Millisecond
	// logFlushRows is the queue depth that triggers a flush ahead of the interval.
	logFlushRows = 500
	// logInsertChunk is the most lines one InsertLogLines statement carries (unnest arrays; the
	// insert cost is flat past a few hundred rows).
	logInsertChunk = 1000
	// logQueueMax is the most lines the queue holds; past it PutLog drops the line and the next
	// flush reports how many.
	logQueueMax = 50000
	// logFlushTimeout bounds each statement of a flush.
	logFlushTimeout = 10 * time.Second
	// logTargetTTL is how long a task's resolution (its namespace and version, which never change)
	// is kept; the retry count is the SDK's, or read for the line when the SDK sends none.
	logTargetTTL = time.Minute
	// logTargetCacheSize is how many tasks' resolutions are kept.
	logTargetCacheSize = 10000
	// defaultLogPageSize and maxLogPageSize are v1's: a page is 1000 lines unless asked, 10000 at most.
	defaultLogPageSize = 1000
	maxLogPageSize     = 10000
)

// PutLogOpts is one line as the ingest layer validated it.
type PutLogOpts struct {
	TaskID uuid.UUID
	// Level is INFO when empty
	Level sqlcv2.V2LogLineLevel
	// Message is 1 to 10000 characters (the SDKs truncate)
	Message string
	// Metadata is a JSON document, or nil
	Metadata []byte
	// RetryCount is the task's retry count as the SDK saw it; nil takes the task row's
	RetryCount *int32
}

// LogLine is one row of v2_log_line.
type LogLine struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	TenantNamespaceID int64
	TaskID            uuid.UUID
	TaskVersionID     uuid.UUID
	Level             sqlcv2.V2LogLineLevel
	Message           string
	Metadata          []byte
	RetryCount        int32
}

// CreatedAt is the time the UUIDv7 carries.
func (l *LogLine) CreatedAt() time.Time { return uuidv7Time(l.ID) }

// LogLineRow is a listed line: the row and the display name of its task.
type LogLineRow struct {
	*LogLine
	TaskDisplayName string
}

// ListLogLinesOpts are v1's log list filters (ListLogsOpts in pkg/repository).
type ListLogLinesOpts struct {
	TaskIDs []uuid.UUID
	// WorkflowIDs are task versions: a DAG's version names its steps' versions too. StepIDs are
	// step versions (a step's id in v2 is its task version id); given both, a line must match both.
	WorkflowIDs []uuid.UUID
	StepIDs     []uuid.UUID
	// Levels as the API spells them; empty is every level
	Levels []string
	// Search is a case-insensitive substring of the message
	Search *string
	// Since and Until bound the lines' time as v1 does, exclusive on both sides, at the millisecond
	// of the id: the dashboard pages with until = the last line's time and polls with since = the
	// newest line's time, and either bound inclusive would return that line again
	Since *time.Time
	Until *time.Time
	// Attempt is the API's attempt: lines put at retry count attempt - 1
	Attempt *int32
	// Descending lists newest first (the dashboard); the API's default is oldest first
	Descending bool
	// Limit is the page size: 1 to maxLogPageSize, defaultLogPageSize when 0
	Limit int64
}

// LogPointMetricsOpts is the logs point metrics window and filters (GetLogLinePointMetricsOpts);
// the window is inclusive on both sides, as v1's BETWEEN.
type LogPointMetricsOpts struct {
	Since, Until time.Time
	Bucket       time.Duration
	Levels       []string
	Search       *string
	TaskIDs      []uuid.UUID
	// WorkflowIDs and StepIDs as ListLogLinesOpts
	WorkflowIDs []uuid.UUID
	StepIDs     []uuid.UUID
}

// LogPoint is one bucket of the logs point metrics: lines per level.
type LogPoint struct {
	Time                     time.Time
	Debug, Info, Warn, Error int64
}

// logTarget is where a task's lines go.
type logTarget struct {
	tenantNamespaceID int64
	taskVersionID     uuid.UUID
}

type logTargetKey struct {
	tenantID, taskID uuid.UUID
}

// logWriter is the process's one queue of lines and the goroutine that inserts it (started by the
// first PutLog, for the life of the process).
type logWriter struct {
	r *olapRepository

	mu      sync.Mutex
	pending []*LogLine
	// dropped is how many lines PutLog dropped since the last flush reported it
	dropped int64

	wake  chan struct{}
	start sync.Once
}

func newLogWriter(r *olapRepository) *logWriter {
	return &logWriter{r: r, wake: make(chan struct{}, 1)}
}

func newLogTargets() *expirable.LRU[logTargetKey, logTarget] {
	return expirable.NewLRU[logTargetKey, logTarget](logTargetCacheSize, nil, logTargetTTL)
}

func (r *olapRepository) PutLog(ctx context.Context, tenantID uuid.UUID, opts PutLogOpts) error {
	target, retryCount, err := r.logTarget(ctx, tenantID, opts.TaskID, opts.RetryCount == nil)

	if err != nil {
		return err
	}

	id, err := uuid.NewV7()

	if err != nil {
		return err
	}

	level := opts.Level

	if level == "" {
		level = sqlcv2.V2LogLineLevelINFO
	}

	if opts.RetryCount != nil {
		retryCount = *opts.RetryCount
	}

	r.logs.put(&LogLine{
		ID:                id,
		TenantID:          tenantID,
		TenantNamespaceID: target.tenantNamespaceID,
		TaskID:            opts.TaskID,
		TaskVersionID:     target.taskVersionID,
		Level:             level,
		Message:           opts.Message,
		Metadata:          opts.Metadata,
		RetryCount:        retryCount,
	})

	return nil
}

// logTarget is the task's namespace and version, from the active then the finalized view, kept
// logTargetTTL, and its retry count as the row has it now when the caller needs it (an SDK that
// sends none: the row is read for every such line, so a retry within the TTL is not misattributed).
// A task that is in neither view is ErrNoLogTask (and is not cached: the task may be created a
// moment later).
func (r *olapRepository) logTarget(ctx context.Context, tenantID, taskID uuid.UUID, withRetryCount bool) (logTarget, int32, error) {
	key := logTargetKey{tenantID: tenantID, taskID: taskID}

	if target, ok := r.logTargets.Get(key); ok && !withRetryCount {
		return target, 0, nil
	}

	row, err := r.queries.GetLogTask(ctx, r.pool, sqlcv2.GetLogTaskParams{ID: taskID, TenantID: tenantID})

	if errors.Is(err, pgx.ErrNoRows) {
		return logTarget{}, 0, ErrNoLogTask
	}

	if err != nil {
		return logTarget{}, 0, fmt.Errorf("could not resolve the task of a log line: %w", err)
	}

	target := logTarget{tenantNamespaceID: row.TenantNamespaceID, taskVersionID: row.TaskVersionID}
	r.logTargets.Add(key, target)

	return target, row.RetryCount, nil
}

// logBounds is v1's list window as id bounds: since and until both exclusive, at the millisecond.
func logBounds(since, until *time.Time) (uuid.UUID, uuid.UUID) {
	from, to := uuid.UUID{}, uuid.Max

	if since != nil {
		from = uuidv7LowerBound(since.Add(time.Millisecond))
	}

	if until != nil {
		to = uuidv7LowerBound(*until)
	}

	return from, to
}

// logVersionFilter is the task versions a workflow and step filter names: each workflow id and
// the step versions of its DAG (one query), intersected with the step ids when both are given (v1
// applies both). none says the filter can match nothing; nil versions is no filter.
func (r *olapRepository) logVersionFilter(ctx context.Context, db sqlcv2.DBTX, workflowIDs, stepIDs []uuid.UUID) (versions []uuid.UUID, none bool, err error) {
	if len(workflowIDs) == 0 {
		return nullUUIDs(stepIDs), false, nil
	}

	steps, err := r.queries.ListDAGStepVersions(ctx, db, workflowIDs)

	if err != nil {
		return nil, false, fmt.Errorf("could not list the step versions of the workflow filter: %w", err)
	}

	versions = append(append([]uuid.UUID{}, workflowIDs...), steps...)

	if len(stepIDs) == 0 {
		return versions, false, nil
	}

	both := make([]uuid.UUID, 0, len(stepIDs))

	for _, id := range stepIDs {
		if slices.Contains(versions, id) {
			both = append(both, id)
		}
	}

	return both, len(both) == 0, nil
}

// put queues a line, or drops it when the queue is full, and wakes the writer when the queue is
// deep enough for a flush ahead of the interval.
func (w *logWriter) put(line *LogLine) {
	w.start.Do(func() { go w.run() })

	w.mu.Lock()

	if len(w.pending) >= logQueueMax {
		w.dropped++
		w.mu.Unlock()

		return
	}

	w.pending = append(w.pending, line)
	n := len(w.pending)
	w.mu.Unlock()

	if n >= logFlushRows {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *logWriter) run() {
	ticker := time.NewTicker(logFlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-w.wake:
		}

		w.flush()
	}
}

// flush takes the queue and inserts it, logInsertChunk lines a statement; a statement that fails
// drops its lines.
func (w *logWriter) flush() {
	w.mu.Lock()
	batch, dropped := w.pending, w.dropped
	w.pending, w.dropped = nil, 0
	w.mu.Unlock()

	if dropped > 0 {
		w.r.l.Warn().Int64("lines", dropped).Msg("v2 logs: dropped log lines, the writer's queue was full")
	}

	for start := 0; start < len(batch); start += logInsertChunk {
		end := min(start+logInsertChunk, len(batch))

		w.insert(batch[start:end])
	}
}

func (w *logWriter) insert(lines []*LogLine) {
	ctx, cancel := context.WithTimeout(context.Background(), logFlushTimeout)
	defer cancel()

	params := sqlcv2.InsertLogLinesParams{
		TenantIds:          make([]uuid.UUID, len(lines)),
		TenantNamespaceIds: make([]int64, len(lines)),
		TaskIds:            make([]uuid.UUID, len(lines)),
		TaskVersionIds:     make([]uuid.UUID, len(lines)),
		Ids:                make([]uuid.UUID, len(lines)),
		Levels:             make([]string, len(lines)),
		Messages:           make([]string, len(lines)),
		Metadatas:          make([]string, len(lines)),
		RetryCounts:        make([]int32, len(lines)),
	}

	for i, l := range lines {
		params.TenantIds[i] = l.TenantID
		params.TenantNamespaceIds[i] = l.TenantNamespaceID
		params.TaskIds[i] = l.TaskID
		params.TaskVersionIds[i] = l.TaskVersionID
		params.Ids[i] = l.ID
		params.Levels[i] = string(l.Level)
		params.Messages[i] = l.Message
		params.Metadatas[i] = string(l.Metadata)
		params.RetryCounts[i] = l.RetryCount
	}

	if _, err := w.r.queries.InsertLogLines(ctx, w.r.pool, params); err != nil {
		w.r.l.Warn().Err(err).Int("lines", len(lines)).Msg("v2 logs: dropped a batch of log lines, the insert failed")

		var pgErr *pgconn.PgError

		if errors.As(err, &pgErr) && pgErr.Code == "23514" {
			// no partition of relation found for a row: a line ahead of the day partitions (the
			// controller's tick is late); created here so the next batch lands
			if _, ensureErr := w.r.EnsurePartitions(ctx); ensureErr != nil {
				w.r.l.Warn().Err(ensureErr).Msg("v2 logs: could not create the OLAP partitions after a line found none")
			}
		}
	}
}

// Readers.

func (r *olapRepository) ListLogLines(ctx context.Context, tenantID uuid.UUID, opts ListLogLinesOpts) ([]*LogLineRow, error) {
	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, r.pool, tenantID)

	if err != nil {
		return nil, fmt.Errorf("could not list the tenant's namespace ids: %w", err)
	}

	versions, none, err := r.logVersionFilter(ctx, r.pool, opts.WorkflowIDs, opts.StepIDs)

	if err != nil {
		return nil, err
	}

	if none {
		return []*LogLineRow{}, nil
	}

	from, to := logBounds(opts.Since, opts.Until)
	limit := opts.Limit

	if limit <= 0 {
		limit = defaultLogPageSize
	}

	if limit > maxLogPageSize {
		limit = maxLogPageSize
	}

	var retryCount pgtype.Int4

	if opts.Attempt != nil {
		retryCount = pgtype.Int4{Int32: *opts.Attempt - 1, Valid: true}
	}

	var search pgtype.Text

	if opts.Search != nil {
		search = pgtype.Text{String: *opts.Search, Valid: true}
	}

	var rows []*sqlcv2.V2LogLine

	if opts.Descending {
		rows, err = r.queries.ListLogLinesDesc(ctx, r.pool, sqlcv2.ListLogLinesDescParams{
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			IDFrom:             from,
			IDTo:               to,
			TaskIds:            nullUUIDs(opts.TaskIDs),
			TaskVersionIds:     versions,
			Levels:             nullStrings(opts.Levels),
			Search:             search,
			RetryCount:         retryCount,
			RowLimit:           limit,
		})
	} else {
		rows, err = r.queries.ListLogLinesAsc(ctx, r.pool, sqlcv2.ListLogLinesAscParams{
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			IDFrom:             from,
			IDTo:               to,
			TaskIds:            nullUUIDs(opts.TaskIDs),
			TaskVersionIds:     versions,
			Levels:             nullStrings(opts.Levels),
			Search:             search,
			RetryCount:         retryCount,
			RowLimit:           limit,
		})
	}

	if err != nil {
		return nil, fmt.Errorf("could not list the log lines: %w", err)
	}

	// the display names of the lines' tasks, one lookup per task of the page
	taskIDs := make([]uuid.UUID, 0, len(rows))

	for _, row := range rows {
		if !slices.Contains(taskIDs, row.TaskID) {
			taskIDs = append(taskIDs, row.TaskID)
		}
	}

	names := make(map[uuid.UUID]string, len(taskIDs))

	if len(taskIDs) > 0 {
		runs, err := r.ListRunsByIDs(ctx, tenantID, taskIDs)

		if err != nil {
			return nil, fmt.Errorf("could not read the tasks of the log lines: %w", err)
		}

		for _, run := range runs {
			names[run.ID] = run.APIDisplayName()
		}
	}

	out := make([]*LogLineRow, 0, len(rows))

	for _, row := range rows {
		out = append(out, &LogLineRow{
			LogLine: &LogLine{
				ID:                row.ID,
				TenantID:          row.TenantID,
				TenantNamespaceID: row.TenantNamespaceID,
				TaskID:            row.TaskID,
				TaskVersionID:     row.TaskVersionID,
				Level:             row.Level,
				Message:           row.Message,
				Metadata:          row.Metadata,
				RetryCount:        row.RetryCount,
			},
			TaskDisplayName: names[row.TaskID],
		})
	}

	return out, nil
}

// LogPointMetrics is lines per bucket by level over a window: from the aggregate of section 8 (the folded
// minutes and the unfolded deltas) when the filters are ones its key holds, counted from the table
// for a search or a task filter. Buckets with no lines are left out.
func (r *olapRepository) LogPointMetrics(ctx context.Context, tenantID uuid.UUID, opts LogPointMetricsOpts) ([]*LogPoint, error) {
	if opts.Bucket <= 0 || !opts.Until.After(opts.Since) {
		return []*LogPoint{}, nil
	}

	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, r.pool, tenantID)

	if err != nil {
		return nil, fmt.Errorf("could not list the tenant's namespace ids: %w", err)
	}

	versions, none, err := r.logVersionFilter(ctx, r.pool, opts.WorkflowIDs, opts.StepIDs)

	if err != nil {
		return nil, err
	}

	if none {
		return []*LogPoint{}, nil
	}

	width := pgtype.Interval{Microseconds: opts.Bucket.Microseconds(), Valid: true}
	out := make([]*LogPoint, 0)

	if opts.Search == nil && len(opts.TaskIDs) == 0 {
		// the aggregate is read on whole minutes (the window's until rounded up, as the run metrics);
		// the buckets below the aggregate's first retained day are a dropped day's: their lines are
		// gone and their deltas, until the fold or the maintenance pass discards them, would count.
		// The retained day and the sums are read in one snapshot, so a pass between them cannot
		// move the cutoff under the sums
		window := newMinuteWindow(opts.Since, &opts.Until)

		tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})

		if err != nil {
			return nil, err
		}

		defer tx.Rollback(ctx) // nolint:errcheck

		retainedFrom, err := r.queries.GetLogLineAggregateRetainedFrom(ctx, tx)

		if err != nil {
			return nil, fmt.Errorf("could not read the log aggregate's retained day: %w", err)
		}

		if retainedFrom.Valid && retainedFrom.Time.After(window.since) {
			window.since = retainedFrom.Time.UTC()
		}

		since, until := window.bounds()

		rows, err := r.queries.SumLogLineMinutePoints(ctx, tx, sqlcv2.SumLogLineMinutePointsParams{
			BucketWidth:        width,
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			Since:              since,
			Until:              until,
			TaskVersionIds:     versions,
		})

		if err != nil {
			return nil, fmt.Errorf("could not sum the log aggregates per bucket: %w", err)
		}

		// the level filter is applied here: the aggregate's row holds every level
		for _, row := range rows {
			out = append(out, maskLevels(&LogPoint{Time: row.Bucket.Time.UTC(), Debug: row.DebugCount, Info: row.InfoCount, Warn: row.WarnCount, Error: row.ErrorCount}, opts.Levels))
		}

		return out, nil
	}

	from, to := bounds(opts.Since, &opts.Until)

	var search pgtype.Text

	if opts.Search != nil {
		search = pgtype.Text{String: *opts.Search, Valid: true}
	}

	rows, err := r.queries.CountLogLinePoints(ctx, r.pool, sqlcv2.CountLogLinePointsParams{
		BucketWidth:        width,
		TenantNamespaceIds: namespaceIDs,
		TenantID:           tenantID,
		IDFrom:             from,
		IDTo:               to,
		TaskIds:            nullUUIDs(opts.TaskIDs),
		TaskVersionIds:     versions,
		Levels:             nullStrings(opts.Levels),
		Search:             search,
	})

	if err != nil {
		return nil, fmt.Errorf("could not count the log lines per bucket: %w", err)
	}

	for _, row := range rows {
		out = append(out, &LogPoint{Time: row.Bucket.Time.UTC(), Debug: row.DebugCount, Info: row.InfoCount, Warn: row.WarnCount, Error: row.ErrorCount})
	}

	return out, nil
}

// maskLevels zeroes the levels a filter leaves out; an empty filter keeps every level.
func maskLevels(p *LogPoint, levels []string) *LogPoint {
	if len(levels) == 0 {
		return p
	}

	if !slices.Contains(levels, string(sqlcv2.V2LogLineLevelDEBUG)) {
		p.Debug = 0
	}

	if !slices.Contains(levels, string(sqlcv2.V2LogLineLevelINFO)) {
		p.Info = 0
	}

	if !slices.Contains(levels, string(sqlcv2.V2LogLineLevelWARN)) {
		p.Warn = 0
	}

	if !slices.Contains(levels, string(sqlcv2.V2LogLineLevelERROR)) {
		p.Error = 0
	}

	return p
}
