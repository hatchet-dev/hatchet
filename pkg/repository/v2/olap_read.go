package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The read side of the OLAP repository (05b-olap-core.md): GETs from the core views and the log,
// LISTs as the union of the OLAP rows and the namespace's tail, all the reads of one list inside one
// REPEATABLE READ snapshot so the cursor, the OLAP rows and the tail agree.

// GET paths.

func (r *olapRepository) GetRun(ctx context.Context, id uuid.UUID, payloads bool) (*RunRow, error) {
	row, err := r.queries.GetRun(ctx, r.pool, id)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("could not read run %s: %w", id, err)
	}

	// the row names its namespace by surrogate: the placement and the name come from the cache,
	// which also checks the namespace is the tenant's
	place, namespace, err := r.partitions.ResolveID(ctx, row.TenantID, row.TenantNamespaceID)

	if err != nil {
		return nil, err
	}

	versions, err := r.describeVersions(ctx, r.pool, []uuid.UUID{row.TaskVersionID})

	if err != nil {
		return nil, err
	}

	// the version row: the kind, and the task's name (the view's display name is the version's)
	v, ok := versions[row.TaskVersionID]

	if !ok {
		v = &TaskVersionInfo{ID: row.TaskVersionID, Name: row.DisplayName}
	}

	// the view row carries every display field but the trigger (and a finalized run's metadata);
	// its ranges are the chunk list, the first of them the TASK_CREATED event's
	run := &RunRow{
		ID:                 row.ID,
		TenantID:           row.TenantID,
		TenantNamespaceID:  place.TenantNamespaceID,
		TaskVersionID:      row.TaskVersionID,
		IsDAG:              v.IsDAG,
		IsStep:             v.IsStep && row.ParentTaskID != nil, // the version's word until the header's below
		IsDurable:          v.IsDurable,
		IsRoot:             row.RootTaskID == row.ID,
		Status:             coreStatus(row.Status, row.Finalized),
		ParentTaskID:       row.ParentTaskID,
		WorkerID:           row.WorkerID,
		CreatedEventID:     row.CreatedEventID,
		FinalizedEventID:   int8Ptr(row.FinalizedEventID),
		LastEventID:        row.LastEventID,
		Chunks:             chunksOf(row.ChunkRanges),
		Namespace:          namespace,
		RootTaskID:         row.RootTaskID,
		RetryCount:         row.RetryCount,
		AdditionalMetadata: row.AdditionalMetadata,
		StartedAt:          timePtr(row.StartedAt),
		FinishedAt:         timePtr(row.FinishedAt),
		ErrorMessage:       textPtr(row.ErrorMessage),
		joined:             true,
	}

	run.setVersion(v)

	if len(run.Chunks) > 0 {
		run.CreatedChunkID = run.Chunks[0]
	}

	// the TASK_CREATED event: the trigger always, the metadata of a finalized run (not on its row),
	// the input when asked; the final event for the output. Each is probed by primary key in the
	// row's chunks, in parallel, through the reader.
	chunks, err := r.spanChunks(ctx, r.pool, run)

	if err != nil {
		return nil, err
	}

	if len(chunks) == 0 {
		return run, nil
	}

	reader := r.chunkReader(r.pool)
	created, err := r.readEvent(ctx, reader, run, run.CreatedEventID, chunks)

	if err != nil {
		return nil, err
	}

	if created != nil {
		var h TaskCreatedHeader

		if hb, err := HeaderOf(created.Payload); err == nil && json.Unmarshal(hb, &h) == nil {
			run.setAction(h.ActionID)
			run.IsStep = h.isStep()

			if h.Trigger != nil {
				run.TriggeringEventID = &h.Trigger.EventID
			}

			if run.AdditionalMetadata == nil {
				run.AdditionalMetadata = h.AdditionalMetadata
			}
		}

		if payloads {
			run.Input, _ = BodyOf(created.Payload)
		}
	}

	if payloads && run.FinalizedEventID != nil {
		final, err := r.readEvent(ctx, reader, run, *run.FinalizedEventID, chunks)

		if err != nil {
			return nil, err
		}

		if final != nil {
			if body, err := BodyOf(final.Payload); err == nil {
				run.Output = run.unwrapOutput(body)
			}
		}
	}

	return run, nil
}

// coreStatus maps a view row's status to the OLAP statuses.
func coreStatus(status string, finalized bool) sqlcv2.V2OlapRunStatus {
	if finalized {
		if status == string(sqlcv2.V2RunFinalStatusSKIPPED) {
			return sqlcv2.V2OlapRunStatusCOMPLETED
		}

		return sqlcv2.V2OlapRunStatus(status)
	}

	switch sqlcv2.V2RunActiveStatus(status) {
	case sqlcv2.V2RunActiveStatusASSIGNED, sqlcv2.V2RunActiveStatusRUNNING:
		return sqlcv2.V2OlapRunStatusRUNNING
	case sqlcv2.V2RunActiveStatusEVICTED:
		return sqlcv2.V2OlapRunStatusEVICTED
	case sqlcv2.V2RunActiveStatusQUEUED, sqlcv2.V2RunActiveStatusBLOCKEDBYCONCURRENCY, sqlcv2.V2RunActiveStatusBLOCKEDBYRATELIMIT,
		sqlcv2.V2RunActiveStatusWAITINGFORRETRY, sqlcv2.V2RunActiveStatusWAITINGFORCONDITIONS, sqlcv2.V2RunActiveStatusPAUSED:
	}

	return sqlcv2.V2OlapRunStatusQUEUED
}

// retainedChunks is the subset of the chunks whose Postgres copy exists: a probe of a dropped chunk's
// table is a 42P01 that aborts the batch it rides in, so every reader filters its chunk list first.
// The chunk table is small and hot; one query per request.
func (r *olapRepository) retainedChunks(ctx context.Context, db sqlcv2.DBTX, chunks []int64) ([]int64, error) {
	if len(chunks) == 0 {
		return nil, nil
	}

	ids, err := r.queries.ListRetainedChunkIDs(ctx, db, chunks)

	if err != nil {
		return nil, fmt.Errorf("could not check the chunks' retention: %w", err)
	}

	return ids, nil
}

// readEvent probes the chunks, in parallel, for one event of the run's topic by primary key; nil
// when no readable chunk has it (the chunk is offloaded, which is noted once).
func (r *olapRepository) readEvent(ctx context.Context, reader ChunkReader, run *RunRow, eventID int64, chunks []Chunk) (*LogEvent, error) {
	found := make([]*LogEvent, len(chunks))
	errs := make([]error, len(chunks))

	if err := r.eachChunk(ctx, chunks, func(ctx context.Context, i int, c Chunk) error {
		found[i], errs[i] = reader.ReadEvent(ctx, c, run.TenantNamespaceID, run.ID, eventID)
		return nil
	}); err != nil {
		return nil, err
	}

	for i := range chunks {
		if errs[i] != nil {
			if IsChunkOffloaded(errs[i]) {
				r.noteOffloaded(chunks[i].ID, "the run's payloads")
				continue
			}

			return nil, errs[i]
		}

		if found[i] != nil {
			return found[i], nil
		}
	}

	return nil, nil
}

// isMissingTable: the chunk table was dropped between the ranges read and the probe.
func isMissingTable(err error) bool {
	var pgErr interface{ SQLState() string }

	return errors.As(err, &pgErr) && pgErr.SQLState() == "42P01"
}

// isChunkGone is what a probe gets when its chunk table was dropped between the retained-chunk check
// and the probe (42P01), and what every later statement of the same transaction gets (25P02): the
// events of that chunk are simply not retained, and the read goes on without their bodies.
func isChunkGone(err error) bool {
	var pgErr interface{ SQLState() string }

	return errors.As(err, &pgErr) && (pgErr.SQLState() == "42P01" || pgErr.SQLState() == "25P02")
}

func (r *olapRepository) ReadPayloads(ctx context.Context, rows []*RunRow, input, output bool) error {
	type probe struct {
		row    *RunRow
		output bool
		chunk  int64
		res    *sqlcv2.GetEventPayloadBatchResults
	}

	// the chunks the probes would touch, those still in Postgres
	var all []int64

	for _, row := range rows {
		all = append(all, row.CreatedChunkID)
		all = append(all, row.outputChunks()...)
	}

	slices.Sort(all)
	retained, err := r.retainedChunks(ctx, r.pool, slices.Compact(all))

	if err != nil {
		return err
	}

	p := NewPipeline()
	var probes []probe

	for _, row := range rows {
		if input && slices.Contains(retained, row.CreatedChunkID) {
			probes = append(probes, probe{row: row, chunk: row.CreatedChunkID, res: r.queries.GetEventPayload(ctx, p.Chunk(row.CreatedChunkID), []sqlcv2.GetEventPayloadParams{{TenantNamespaceID: row.TenantNamespaceID, TopicID: row.ID, ID: row.CreatedEventID}})})
		}

		if output && row.FinalizedEventID != nil {
			for _, c := range row.outputChunks() {
				if slices.Contains(retained, c) {
					probes = append(probes, probe{row: row, output: true, chunk: c, res: r.queries.GetEventPayload(ctx, p.Chunk(c), []sqlcv2.GetEventPayloadParams{{TenantNamespaceID: row.TenantNamespaceID, TopicID: row.ID, ID: *row.FinalizedEventID}})})
				}
			}
		}
	}

	// the chunks that are not in Postgres: read through the reader (the object store, 06-offload.md)
	type coldProbe struct {
		row     *RunRow
		output  bool
		eventID int64
		chunks  []int64
		// state is what the reader is told of the chunks: COLD_STORAGE goes to the object store,
		// UPLOADED tries Postgres first
		state sqlcv2.V2ChunkState
	}

	var cold []coldProbe

	for _, row := range rows {
		if input && !slices.Contains(retained, row.CreatedChunkID) {
			cold = append(cold, coldProbe{row: row, eventID: row.CreatedEventID, chunks: []int64{row.CreatedChunkID}, state: sqlcv2.V2ChunkStateCOLDSTORAGE})
		}

		if output && row.FinalizedEventID != nil {
			var chunks []int64

			for _, c := range row.outputChunks() {
				if !slices.Contains(retained, c) {
					chunks = append(chunks, c)
				}
			}

			if len(chunks) > 0 {
				cold = append(cold, coldProbe{row: row, output: true, eventID: *row.FinalizedEventID, chunks: chunks, state: sqlcv2.V2ChunkStateCOLDSTORAGE})
			}
		}
	}

	var readErr error

	// aborted: a chunk of the probes was dropped between the retention read and the batch, which
	// failed as a whole (06-offload.md); its probes are read again through the reader, which goes
	// to Postgres for a chunk that is still there and to the object store for the one that is gone
	aborted := false

	if len(probes) > 0 {
		if err := p.Send(ctx, r.pool); err != nil {
			return err
		}

		for _, pr := range probes {
			pr.res.QueryRow(func(_ int, row *sqlcv2.GetEventPayloadRow, err error) {
				if err != nil {
					if isChunkGone(err) {
						aborted = true
					} else if !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
						readErr = err
					}

					return
				}

				body, err := BodyOf(row.Payload)

				if err != nil {
					return
				}

				if pr.output {
					pr.row.Output = pr.row.unwrapOutput(body)
				} else {
					pr.row.Input = body
				}
			})
		}

		if err := p.Close(); err != nil {
			if !isChunkGone(err) {
				return err
			}

			aborted = true
		}

		if readErr != nil {
			return readErr
		}
	}

	if aborted {
		for _, pr := range probes {
			eventID := pr.row.CreatedEventID

			if pr.output {
				eventID = *pr.row.FinalizedEventID
			}

			cold = append(cold, coldProbe{row: pr.row, output: pr.output, eventID: eventID, chunks: []int64{pr.chunk}, state: sqlcv2.V2ChunkStateUPLOADED})
		}
	}

	if len(cold) == 0 {
		return nil
	}

	reader := r.chunkReader(r.pool)

	return r.parallel(ctx, len(cold), func(ctx context.Context, i int) error {
		pr := cold[i]

		for _, c := range pr.chunks {
			ev, err := reader.ReadEvent(ctx, Chunk{ID: c, PartitionID: chunkPartition(c), State: pr.state}, pr.row.TenantNamespaceID, pr.row.ID, pr.eventID)

			if err != nil {
				if IsChunkOffloaded(err) {
					r.noteOffloaded(c, "the run's payloads")
					continue
				}

				return err
			}

			if ev == nil {
				continue
			}

			if body, err := BodyOf(ev.Payload); err == nil {
				if pr.output {
					pr.row.Output = pr.row.unwrapOutput(body)
				} else {
					pr.row.Input = body
				}
			}

			break
		}

		return nil
	})
}

// ListTaskEvents is the task's activity: its topic read in every chunk of its span (one read per
// chunk, in parallel, through the reader) and merged by id. A chunk of the span the reader cannot
// serve is skipped and noted once: the older part of the activity is offloaded.
func (r *olapRepository) ListTaskEvents(ctx context.Context, run *RunRow, payloads bool) ([]*TaskEvent, error) {
	chunks, err := r.spanChunks(ctx, r.pool, run)

	if err != nil {
		return nil, err
	}

	reader := r.chunkReader(r.pool)
	found := make([][]LogEvent, len(chunks))
	errs := make([]error, len(chunks))

	if err := r.eachChunk(ctx, chunks, func(ctx context.Context, i int, c Chunk) error {
		found[i], errs[i] = reader.ReadTopic(ctx, c, run.TenantNamespaceID, run.ID)
		return nil
	}); err != nil {
		return nil, err
	}

	var out []*TaskEvent

	for i := range chunks {
		if errs[i] != nil {
			if IsChunkOffloaded(errs[i]) {
				r.noteOffloaded(chunks[i].ID, "the task activity")
				continue
			}

			return nil, errs[i]
		}

		for _, ev := range found[i] {
			out = append(out, taskEventsOf(run, ev, payloads)...)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })

	return out, nil
}

// timelineKinds are the kinds of a task's topic the activity shows.
var timelineKinds = []EventKind{
	EventKindTaskCreated, EventKindTaskAssigned, EventKindTaskStarted, EventKindTaskCompleted, EventKindTaskFailed,
	EventKindTaskCancelled, EventKindTaskSkipped, EventKindTaskRequeued, EventKindTaskAssignmentLost, EventKindTaskEvicted,
}

// taskEventsOf is one log row of a task's topic as activity events; none for the kinds the activity
// does not show. A retry's TASK_REQUEUED is two events, as v1 shows a retried attempt: the attempt's
// FAILED, then RETRYING.
func taskEventsOf(run *RunRow, row LogEvent, payloads bool) []*TaskEvent {
	taskID, kind := run.ID, row.Kind

	if !slices.Contains(timelineKinds, kind) {
		return nil
	}

	ev := &TaskEvent{ID: row.ID, TaskID: taskID, Kind: kind, Timestamp: row.InsertedAt, InsertedAt: row.InsertedAt, ChunkID: row.ChunkID}
	hb, err := HeaderOf(row.Payload)

	if err != nil {
		return []*TaskEvent{ev}
	}

	// an if chain: a switch on the kind would have to name every event kind
	if kind == EventKindTaskAssigned {
		var h TaskAssignedHeader

		if json.Unmarshal(hb, &h) == nil {
			w, a := h.WorkerID, h.Attempt
			ev.WorkerID, ev.Attempt = &w, &a
			ev.Timestamp = reportTime(h.At, row.InsertedAt)
			ev.Message = fmt.Sprintf("Assigned to worker %s", h.WorkerID)
		}

		return []*TaskEvent{ev}
	}

	if kind == EventKindTaskRequeued {
		var h TaskRequeuedHeader

		if json.Unmarshal(hb, &h) != nil {
			return []*TaskEvent{ev}
		}

		a := h.AbandonedAttempt
		ev.Attempt = &a
		ev.Timestamp = reportTime(h.At, row.InsertedAt)

		if h.Reason != RequeueRetry {
			ev.Message = requeueMessages[h.Reason]
			return []*TaskEvent{ev}
		}

		ev.Kind, ev.Error, ev.Message = EventKindTaskFailed, h.Error, "Task failed."
		next := h.AbandonedAttempt + 1

		return []*TaskEvent{ev, {ID: row.ID, TaskID: taskID, Kind: kind, Retrying: true, Attempt: &next, Timestamp: ev.Timestamp, InsertedAt: row.InsertedAt, ChunkID: row.ChunkID, Message: retryMessage(h, ev.Timestamp)}}
	}

	if kind == EventKindTaskAssignmentLost {
		var h AssignmentLostHeader

		if json.Unmarshal(hb, &h) == nil {
			w, a := h.WorkerID, h.Attempt
			ev.WorkerID, ev.Attempt = &w, &a
			ev.Timestamp = reportTime(h.At, row.InsertedAt)
			ev.Message = "Assignment not acknowledged, sent again"
		}

		return []*TaskEvent{ev}
	}

	if kind == EventKindTaskEvicted {
		var h TaskEvictedHeader

		// v1's DURABLE_EVICTED carries the worker's reason as its message
		if json.Unmarshal(hb, &h) == nil {
			a := h.Attempt
			ev.Attempt = &a
			ev.Timestamp = reportTime(h.At, row.InsertedAt)
			ev.Message = h.Reason
		}

		return []*TaskEvent{ev}
	}

	if kind == EventKindTaskCreated {
		return []*TaskEvent{ev}
	}

	// TASK_STARTED, TASK_COMPLETED, TASK_FAILED, TASK_CANCELLED, TASK_SKIPPED: a report
	var h ReportHeader

	if json.Unmarshal(hb, &h) == nil {
		ev.Attempt = h.Attempt
		ev.Error = h.Error
		ev.Timestamp = reportTime(h.At, row.InsertedAt)

		// a worker's own report needs no message; an engine verdict (a cancellation reason) does
		if h.Reason != "" && h.Reason != "worker_report" {
			ev.Message = h.Reason
		}

		if kind == EventKindTaskCompleted && payloads {
			if body, err := BodyOf(row.Payload); err == nil {
				ev.Output = run.unwrapOutput(body)
			}
		}
	}

	return []*TaskEvent{ev}
}

// retryMessage is v1's message for a retry.
func retryMessage(h TaskRequeuedHeader, at time.Time) string {
	msg := fmt.Sprintf("This is retry number %d.", h.AbandonedAttempt+1)

	if h.RetryAt == nil {
		return msg
	}

	delay := h.RetryAt.Sub(at).Round(time.Millisecond)

	if h.Requested {
		return fmt.Sprintf("%s The task requested a retry in %s (%s).", msg, delay, h.RetryAt.Format(time.RFC3339))
	}

	return fmt.Sprintf("%s Retrying in %s (%s).", msg, delay, h.RetryAt.Format(time.RFC3339))
}

// GetShape is the DAG version's steps with their parents resolved to the parents' definitions.
func (r *olapRepository) GetShape(ctx context.Context, taskVersionID uuid.UUID) ([]*ShapeStep, error) {
	rows, err := r.queries.ListDAGShape(ctx, r.pool, taskVersionID)

	if err != nil {
		return nil, err
	}

	byReadableID := make(map[string]uuid.UUID, len(rows))

	for _, row := range rows {
		byReadableID[row.ReadableID] = row.TaskVersionID
	}

	out := make([]*ShapeStep, 0, len(rows))

	for _, row := range rows {
		step := &ShapeStep{TaskVersionID: row.TaskVersionID, ReadableID: row.ReadableID, Name: row.Name, ParentIDs: []uuid.UUID{}}

		for _, parent := range row.ParentReadableIds {
			if id, ok := byReadableID[parent]; ok {
				step.ParentIDs = append(step.ParentIDs, id)
			}
		}

		out = append(out, step)
	}

	return out, nil
}

// The join of a listed row (05b-olap-core.md, the slim table): the OLAP row holds its columns; the
// display name comes from the version row and the root, attempt and error from the task's lifecycle
// headers in the log, read by primary key range in the chunks the row names.

// outputChunks is where the row's final event can be: its chunk when the row names it, else every
// chunk of the row (a core view row: the final event is usually in the last chunk the topic wrote
// to, but a writer that still held an earlier chunk after a roll can have put it there).
func (r *RunRow) outputChunks() []int64 {
	if r.FinalizedChunkID != nil {
		return []int64{*r.FinalizedChunkID}
	}

	return r.Chunks
}

// chunkPartition is the partition a chunk id belongs to (v2_chunk_partition: the id's high bits).
func chunkPartition(chunkID int64) int16 {
	return int16(chunkID >> 48) // nolint:gosec
}

// resolveChunks sets Chunks on the rows that have none (OLAP rows): the chunks of the row's
// partition from the one before created_chunk_id through the one after finalized_chunk_id, or every
// later one while the run is live, whatever their state (the reader of a run's activity decides
// what it can serve, offloaded chunks included on the offload branch). One chunk either side because
// a writer whose placement cache has not seen a roll keeps writing to the previous chunk through the
// seal grace: a task created in the new chunk can have its start in the old one, a task created in
// the old one its start in the new one and its final event in the old one (Codex, 2026-12-14). One
// query over the chunk table for all the rows' partitions. It returns the ids still in Postgres:
// the pipelined probes of fill would abort on a dropped chunk's table.
func (r *olapRepository) resolveChunks(ctx context.Context, db sqlcv2.DBTX, rows []*RunRow) (map[int64]bool, error) {
	var (
		pending    []*RunRow
		partitions []int16
		from       int64
	)

	for _, row := range rows {
		if row.Chunks != nil {
			continue
		}

		pending = append(pending, row)

		if p := chunkPartition(row.CreatedChunkID); !slices.Contains(partitions, p) {
			partitions = append(partitions, p)
		}

		if from == 0 || row.CreatedChunkID-1 < from {
			from = row.CreatedChunkID - 1
		}
	}

	retained := make(map[int64]bool)

	if len(pending) == 0 {
		return retained, nil
	}

	chunks, err := r.queries.ListChunksOfPartitionsFrom(ctx, db, sqlcv2.ListChunksOfPartitionsFromParams{PartitionIds: partitions, FromChunkID: from})

	if err != nil {
		return nil, fmt.Errorf("could not list the rows' chunks: %w", err)
	}

	for _, c := range chunks {
		if chunkOf(c.ID, c.PartitionID, c.State, c.OpenedAt, c.ClosedAt).Retained() {
			retained[c.ID] = true
		}
	}

	for _, row := range pending {
		// resolved, possibly to nothing (the chunks are gone)
		row.Chunks = []int64{}

		for _, c := range chunks {
			if c.PartitionID != chunkPartition(row.CreatedChunkID) || c.ID < row.CreatedChunkID-1 {
				continue
			}

			if row.FinalizedChunkID != nil && c.ID > *row.FinalizedChunkID+1 {
				continue
			}

			row.Chunks = append(row.Chunks, c.ID)
		}
	}

	return retained, nil
}

// lifecycleKinds are the kinds fill reads from a task's topic: TASK_CREATED and the lifecycle events.
var lifecycleKinds = []int16{
	int16(EventKindTaskCreated), int16(EventKindTaskAssigned), int16(EventKindTaskStarted), int16(EventKindTaskCompleted),
	int16(EventKindTaskFailed), int16(EventKindTaskCancelled), int16(EventKindTaskSkipped), int16(EventKindTaskRequeued),
}

// fillVersions sets the display name of the rows from their version rows (cached), the kind too
// when a row's version is known.
func (r *olapRepository) fillVersions(ctx context.Context, db sqlcv2.DBTX, rows []*RunRow) error {
	var ids []uuid.UUID

	for _, row := range rows {
		if !row.joined && !slices.Contains(ids, row.TaskVersionID) {
			ids = append(ids, row.TaskVersionID)
		}
	}

	if len(ids) == 0 {
		return nil
	}

	versions, err := r.describeVersions(ctx, db, ids)

	if err != nil {
		return err
	}

	for _, row := range rows {
		if row.joined {
			continue
		}

		v, ok := versions[row.TaskVersionID]

		if !ok {
			// the version row is gone: the id as the name, as the writer projects it
			v = &TaskVersionInfo{ID: row.TaskVersionID, Name: row.TaskVersionID.String(), IsDAG: row.IsDAG, IsStep: row.IsStep}
		}

		row.setVersion(v)
	}

	return nil
}

// fill joins what the rows show beyond their columns: the display name from the version row, and
// from the lifecycle headers of each task's topic (one pipelined range read per row and chunk,
// headers only) the root of the spawn tree, the error and the attempt. A row whose chunks are gone
// keeps those fields empty, its root derived from the row. Rows that came with their fields (core
// view rows, tail projections) are left alone.
func (r *olapRepository) fill(ctx context.Context, db sqlcv2.DBTX, rows []*RunRow) error {
	if err := r.fillVersions(ctx, db, rows); err != nil {
		return err
	}

	var pending []*RunRow

	for _, row := range rows {
		if !row.joined {
			pending = append(pending, row)
		}
	}

	if len(pending) == 0 {
		return nil
	}

	retained, err := r.resolveChunks(ctx, db, pending)

	if err != nil {
		return err
	}

	type probe struct {
		row   *RunRow
		chunk int64
		res   *sqlcv2.ReadTopicLifecycleBatchResults
	}

	p := NewPipeline()
	var probes []probe

	for _, row := range pending {
		for _, c := range row.Chunks {
			if !retained[c] {
				continue
			}

			probes = append(probes, probe{row: row, chunk: c, res: r.queries.ReadTopicLifecycle(ctx, p.Chunk(c), []sqlcv2.ReadTopicLifecycleParams{{TenantNamespaceID: row.TenantNamespaceID, TopicID: row.ID, Kinds: lifecycleKinds}})})
		}
	}

	if len(probes) > 0 {
		if err := p.Send(ctx, db); err != nil {
			return err
		}

		events := make(map[uuid.UUID][]EventRow, len(pending))
		var readErr error

		for _, pr := range probes {
			pr.res.Query(func(_ int, items []*sqlcv2.ReadTopicLifecycleRow, err error) {
				if err != nil {
					// a chunk dropped since the span was resolved: its events are not retained
					if !isChunkGone(err) && readErr == nil {
						readErr = err
					}

					return
				}

				for _, it := range items {
					events[pr.row.ID] = append(events[pr.row.ID], eventRowOf(it.ID, pr.row.TenantNamespaceID, pr.row.ID, it.Kind, it.InsertedAt.Time, it.Header, pr.chunk))
				}
			})
		}

		if err := p.Close(); err != nil && !isChunkGone(err) && readErr == nil {
			readErr = err
		}

		if readErr != nil {
			return readErr
		}

		for _, row := range pending {
			evs := events[row.ID]
			sort.Slice(evs, func(i, j int) bool { return evs[i].ID < evs[j].ID })

			if err := row.fillFrom(evs); err != nil {
				return err
			}
		}
	}

	for _, row := range pending {
		row.joined = true

		if row.RootTaskID == uuid.Nil {
			if row.IsRoot || row.ParentTaskID == nil {
				row.RootTaskID = row.ID
			} else {
				row.RootTaskID = *row.ParentTaskID
			}
		}
	}

	return nil
}

// fillFrom sets the row's display fields from its lifecycle headers, in id order: the root from
// TASK_CREATED, the final event's error, the attempt. The row's own columns (metadata, the start and
// finish times) are not touched: the writer set them from the same events. A field the headers do
// not carry keeps what the row has.
func (r *RunRow) fillFrom(rows []EventRow) error {
	tt := &tailTopic{}

	for _, row := range rows {
		if row.Kind == EventKindTaskCreated {
			var h TaskCreatedHeader

			if err := json.Unmarshal(row.Header, &h); err != nil {
				return fmt.Errorf("event %d: bad TASK_CREATED header: %w", row.ID, err)
			}

			r.RootTaskID = h.RootTaskID
			r.setAction(h.ActionID)

			// a second TASK_CREATED is a durable replay's restart: the previous generation's
			// final and error are not this one's (as project resets the tail's topic)
			tt = &tailTopic{}

			continue
		}

		if err := tt.lifecycle(row); err != nil {
			return err
		}
	}

	if tt.attempt != nil && *tt.attempt > r.RetryCount {
		r.RetryCount = *tt.attempt
	}

	if tt.finish != nil {
		r.ErrorMessage = tt.err
	}

	return nil
}

// LIST paths.

// withTails runs fn inside one REPEATABLE READ read-only transaction with the tails of every active
// namespace of the tenant read first, so the OLAP reads of fn see the snapshot the cursors came from.
// namespaceIDs is every namespace of the tenant, active or not: the OLAP tables keep a paused
// namespace's history, and the list indexes lead with the namespace id.
func (r *olapRepository) withTails(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})

	if err != nil {
		return err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	// every optional filter is "arg IS NULL OR column = arg", which a generic plan (what pgx's
	// statement cache settles on after five runs) cannot turn into an index range: it walks the
	// window instead (a status-filtered count: 420 ms against 5 ms at 1M rows). Plan each
	// statement of this transaction for its actual arguments.
	if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_custom_plan"); err != nil {
		return fmt.Errorf("could not set the plan cache mode: %w", err)
	}

	namespaces, err := r.queries.ListTenantNamespaces(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not list the tenant's namespaces: %w", err)
	}

	tails := make([]*tail, 0, len(namespaces))

	for _, ns := range namespaces {
		t, err := r.readTail(ctx, tx, Namespace{ID: ns.ID, TenantID: tenantID, Namespace: ns.Namespace, PartitionID: ns.PartitionID})

		if err != nil {
			return err
		}

		tails = append(tails, t)
	}

	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not list the tenant's namespace ids: %w", err)
	}

	// read-only: the deferred rollback ends it, and a probe of a chunk dropped meanwhile (an aborted
	// transaction by then) does not fail a list whose rows are already in hand
	return fn(tx, tails, namespaceIDs)
}

// tailTopicIDs is every task topic any tail touches.
func tailTopicIDs(tails []*tail) []uuid.UUID {
	var ids []uuid.UUID

	for _, t := range tails {
		ids = append(ids, t.ids()...)
	}

	if ids == nil {
		ids = []uuid.UUID{}
	}

	return ids
}

// mergeTails is every row the tails contribute given the table rows of their topics.
func mergeTails(tails []*tail, table map[uuid.UUID]*RunRow) []*RunRow {
	var out []*RunRow

	for _, t := range tails {
		out = append(out, t.merged(table)...)
	}

	return out
}

// bounds is the id window of a since / until filter.
func bounds(since time.Time, until *time.Time) (uuid.UUID, uuid.UUID) {
	to := uuid.Max

	if until != nil {
		to = uuidv7LowerBound(until.Add(time.Millisecond))
	}

	return uuidv7LowerBound(since), to
}

// matches is the list filter in Go, for the tail's rows (the SQL applies the same to the table's).
func (o ListRunsOpts) matches(row *RunRow) bool {
	from, to := bounds(o.Since, o.Until)

	if compareUUID(row.ID, from) < 0 || compareUUID(row.ID, to) >= 0 {
		return false
	}

	if o.OnlyTasks {
		if row.IsDAG {
			return false
		}
	} else if !row.IsRoot {
		return false
	}

	if len(o.Statuses) > 0 && !slices.Contains(o.Statuses, row.Status) {
		return false
	}

	if len(o.TaskVersionIDs) > 0 && !slices.Contains(o.TaskVersionIDs, row.TaskVersionID) {
		return false
	}

	if o.WorkerID != nil && (row.WorkerID == nil || *row.WorkerID != *o.WorkerID) {
		return false
	}

	if o.ParentTaskID != nil && (row.ParentTaskID == nil || *row.ParentTaskID != *o.ParentTaskID) {
		return false
	}

	if o.TriggeringEventID != nil && (row.TriggeringEventID == nil || *row.TriggeringEventID != *o.TriggeringEventID) {
		return false
	}

	if len(o.IdempotencyKeys) > 0 && (row.IdempotencyKey == nil || !slices.Contains(o.IdempotencyKeys, *row.IdempotencyKey)) {
		return false
	}

	return metadataMatches(row.AdditionalMetadata, o.AdditionalMetadata, o.AdditionalMetadataAny)
}

// metadataMatches is jsonb @> for the flat key:value filters: every pair (or any, for the OR form)
// must be a top-level key whose value is the string, or whose text form is it.
func metadataMatches(metadata []byte, filters map[string]string, anyOf bool) bool {
	if len(filters) == 0 {
		return true
	}

	var doc map[string]json.RawMessage

	if json.Unmarshal(metadata, &doc) != nil {
		return false
	}

	for k, v := range filters {
		raw, ok := doc[k]
		match := false

		// a string value only, as the SQL's jsonb containment of {"k": "v"} (a number never matches)
		if ok {
			var s string

			if json.Unmarshal(raw, &s) == nil {
				match = s == v
			}
		}

		if anyOf && match {
			return true
		}

		if !anyOf && !match {
			return false
		}
	}

	return !anyOf
}

func compareUUID(a, b uuid.UUID) int {
	return slices.Compare(a[:], b[:])
}

// metadataArgs is the filters as the SQL takes them: one document of every pair for the AND form
// (additional_metadata @> it), one document per pair for the OR form (@> ANY of them).
func metadataArgs(filters map[string]string, anyOf bool) ([]byte, [][]byte) {
	if len(filters) == 0 {
		return nil, nil
	}

	if anyOf && len(filters) > 1 {
		docs := make([][]byte, 0, len(filters))

		for k, v := range filters {
			d, _ := json.Marshal(map[string]string{k: v})
			docs = append(docs, d)
		}

		return nil, docs
	}

	d, _ := json.Marshal(filters)

	return d, nil
}

// nullStatuses is a status filter as the SQL takes it: text[] (pgx has no encode plan for an array of
// the enum), nil when empty.
func nullStatuses(s []sqlcv2.V2OlapRunStatus) []string {
	if len(s) == 0 {
		return nil
	}

	out := make([]string, len(s))

	for i, st := range s {
		out[i] = string(st)
	}

	return out
}

func nullUUIDs(s []uuid.UUID) []uuid.UUID {
	if len(s) == 0 {
		return nil
	}

	return s
}

// ListRuns merges the tail in Go (mechanic B); a caller that asks for mechanic A gets the rolled-back
// apply while the tail is within readApplyMax events, and the Go merge past it.
func (r *olapRepository) ListRuns(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunRow, int64, error) {
	clamp(&opts)

	if opts.Mechanic != ListMechanicApply {
		return r.listRunsMerge(ctx, tenantID, opts)
	}

	rows, total, applied, err := r.listRunsApply(ctx, tenantID, opts)

	if err != nil || applied {
		return rows, total, err
	}

	return r.listRunsMerge(ctx, tenantID, opts)
}

// listRunsApply is mechanic A: one READ COMMITTED read-write transaction that applies every
// namespace's tail with the writer's statements, lists, and rolls back. applied is false when a tail
// is deeper than readApplyMax and nothing was done.
func (r *olapRepository) listRunsApply(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) (out []*RunRow, total int64, applied bool, err error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})

	if err != nil {
		return nil, 0, false, err
	}

	// never committed: the writer is the only committer of the OLAP tables
	defer tx.Rollback(ctx) // nolint:errcheck

	namespaces, err := r.queries.ListTenantNamespaces(ctx, tx, tenantID)

	if err != nil {
		return nil, 0, false, fmt.Errorf("could not list the tenant's namespaces: %w", err)
	}

	p := NewPipeline()

	for _, ns := range namespaces {
		n := Namespace{ID: ns.ID, TenantID: tenantID, Namespace: ns.Namespace, PartitionID: ns.PartitionID}
		t, err := r.readTail(ctx, tx, n)

		if err != nil {
			return nil, 0, false, err
		}

		if len(t.rows) > readApplyMax {
			return nil, 0, false, nil
		}

		if err := r.queueBatch(ctx, tx, p, n, t.rows, false, nil); err != nil {
			return nil, 0, false, err
		}
	}

	if p.Len() > 0 {
		if err := p.Send(ctx, tx); err != nil {
			return nil, 0, false, err
		}

		if err := p.Close(); err != nil {
			return nil, 0, false, fmt.Errorf("could not apply the tail: %w", err)
		}
	}

	// every namespace of the tenant, not only the active ones the tails were read for
	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, tx, tenantID)

	if err != nil {
		return nil, 0, false, fmt.Errorf("could not list the tenant's namespace ids: %w", err)
	}

	params := listParams(tenantID, namespaceIDs, opts, []uuid.UUID{})
	params.RowLimit, params.RowOffset = opts.Limit, opts.Offset
	params.PageDepth = params.RowLimit + params.RowOffset

	rows, err := r.queries.ListOLAPRuns(ctx, tx, params)

	if err != nil {
		return nil, 0, false, fmt.Errorf("could not list runs: %w", err)
	}

	out = make([]*RunRow, 0, len(rows))

	for _, row := range rows {
		out = append(out, rowOf(row))
	}

	if opts.IncludeTotal {
		if total, err = r.queries.CountOLAPRuns(ctx, tx, countParams(params)); err != nil {
			return nil, 0, false, fmt.Errorf("could not count runs: %w", err)
		}
	}

	if err := r.fill(ctx, tx, out); err != nil {
		return nil, 0, false, err
	}

	return out, total, true, nil
}

// listParams is the list statement's arguments for the filters, the tail's topics excluded.
// listParams is the list statement's arguments: the tenant's namespaces (the list indexes lead with
// the namespace surrogate), the window, the filters and the tail's topics to leave out.
func listParams(tenantID uuid.UUID, namespaceIDs []int64, opts ListRunsOpts, exclude []uuid.UUID) sqlcv2.ListOLAPRunsParams {
	from, to := bounds(opts.Since, opts.Until)
	all, anyOf := metadataArgs(opts.AdditionalMetadata, opts.AdditionalMetadataAny)

	return sqlcv2.ListOLAPRunsParams{
		TenantNamespaceIds: namespaceIDs,
		TenantID:           tenantID,
		IDFrom:             from,
		IDTo:               to,
		OnlyTasks:          opts.OnlyTasks,
		Statuses:           nullStatuses(opts.Statuses),
		TaskVersionIds:     nullUUIDs(opts.TaskVersionIDs),
		WorkerID:           opts.WorkerID,
		ParentTaskID:       opts.ParentTaskID,
		TriggeringEventID:  opts.TriggeringEventID,
		MetadataAll:        all,
		MetadataAny:        anyOf,
		IdempotencyKeys:    nullStrings(opts.IdempotencyKeys),
		ExcludeIds:         exclude,
	}
}

func nullStrings(s []string) []string {
	if len(s) == 0 {
		return nil
	}

	return s
}

// countParams is the count statement's arguments: the list's without the page.
func countParams(p sqlcv2.ListOLAPRunsParams) sqlcv2.CountOLAPRunsParams {
	return sqlcv2.CountOLAPRunsParams{
		TenantNamespaceIds: p.TenantNamespaceIds,
		TenantID:           p.TenantID,
		IDFrom:             p.IDFrom,
		IDTo:               p.IDTo,
		OnlyTasks:          p.OnlyTasks,
		Statuses:           p.Statuses,
		TaskVersionIds:     p.TaskVersionIds,
		WorkerID:           p.WorkerID,
		ParentTaskID:       p.ParentTaskID,
		TriggeringEventID:  p.TriggeringEventID,
		MetadataAll:        p.MetadataAll,
		MetadataAny:        p.MetadataAny,
		IdempotencyKeys:    p.IdempotencyKeys,
		ExcludeIds:         p.ExcludeIds,
	}
}

// countCap is where CountOLAPRuns stops counting (its LIMIT): a total at the cap is saturated.
const countCap = 20000

// listRunsMerge is mechanic B: the table's page without the tail's topics, the tail laid over its
// topics' rows in Go, filter, sort and page in Go.
func (r *olapRepository) listRunsMerge(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunRow, int64, error) {
	var (
		out   []*RunRow
		total int64
	)

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		exclude := tailTopicIDs(tails)
		params := listParams(tenantID, namespaceIDs, opts, exclude)
		// the table's page, offset + limit deep because the tail's rows interleave anywhere above it
		params.RowLimit, params.RowOffset = opts.Offset+opts.Limit, 0
		params.PageDepth = params.RowLimit

		rows, err := r.queries.ListOLAPRuns(ctx, tx, params)

		if err != nil {
			return fmt.Errorf("could not list runs: %w", err)
		}

		merged := make([]*RunRow, 0, len(rows))

		for _, row := range rows {
			merged = append(merged, rowOf(row))
		}

		// the tail's topics: their table rows (read by id) with the tail laid over, and the rows
		// created in the tail. The count runs over the whole window, tail topics included (an
		// exclusion list in the count is a comparison per row of the window: 1 s at 1M rows), and is
		// corrected here by what the tail changes for each topic.
		table, err := r.tailTable(ctx, tx, tenantID, exclude)

		if err != nil {
			return err
		}

		// at the cap the total stays the cap: the tail's corrections are meaningless against a
		// saturated count, and could take it below the cap or below zero
		capped := false

		if opts.IncludeTotal {
			count := countParams(params)
			count.ExcludeIds = []uuid.UUID{}

			if total, err = r.queries.CountOLAPRuns(ctx, tx, count); err != nil {
				return fmt.Errorf("could not count runs: %w", err)
			}

			capped = total >= countCap
		}

		for _, row := range mergeTails(tails, table) {
			was := false

			if before, ok := table[row.ID]; ok {
				was = opts.matches(before)
			}

			now := opts.matches(row)

			if now {
				merged = append(merged, row)
			}

			if opts.IncludeTotal && !capped {
				if now && !was {
					total++
				} else if was && !now {
					total--
				}
			}
		}

		if total < 0 {
			total = 0
		}

		sort.Slice(merged, func(i, j int) bool { return compareUUID(merged[i].ID, merged[j].ID) > 0 })
		out = page(merged, opts.Offset, opts.Limit)

		// the page's display fields, last: a chunk gone meanwhile ends the transaction, with the
		// rows in hand
		return r.fill(ctx, tx, out)
	})

	return out, total, err
}

// page is rows[offset:offset+limit] with the bounds clamped (the API lets a negative offset through).
func page[T any](rows []T, offset, limit int64) []T {
	if offset < 0 {
		offset = 0
	}

	if limit < 0 {
		limit = 0
	}

	if int(offset) >= len(rows) {
		return nil
	}

	rows = rows[offset:]

	if int(limit) < len(rows) {
		rows = rows[:limit]
	}

	return rows
}

// clamp makes the page bounds the SQL takes non-negative and the limit at least one.
func clamp(opts *ListRunsOpts) {
	if opts.Offset < 0 {
		opts.Offset = 0
	}

	if opts.Limit <= 0 {
		opts.Limit = 50
	}
}

// tailTable is the table rows of the tails' topics, by id, read inside tx.
func (r *olapRepository) tailTable(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]*RunRow, error) {
	table := make(map[uuid.UUID]*RunRow)

	if len(ids) > 0 {
		rows, err := r.queries.ListOLAPRunsByIDs(ctx, tx, sqlcv2.ListOLAPRunsByIDsParams{TenantID: tenantID, Ids: ids})

		if err != nil {
			return nil, fmt.Errorf("could not read the tail's rows: %w", err)
		}

		for _, row := range rows {
			table[row.ID] = rowOf(row)
		}
	}

	return table, nil
}

// tailRows is every row the tails contribute: the table rows of their topics (read by id inside tx)
// with the tail laid over, plus the rows created in the tail without a table row.
func (r *olapRepository) tailRows(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, tails []*tail, ids []uuid.UUID) ([]*RunRow, error) {
	table, err := r.tailTable(ctx, tx, tenantID, ids)

	if err != nil {
		return nil, err
	}

	return mergeTails(tails, table), nil
}

func (r *olapRepository) ListRunIDs(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]uuid.UUID, error) {
	var out []uuid.UUID

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		from, to := bounds(opts.Since, opts.Until)
		all, _ := metadataArgs(opts.AdditionalMetadata, false)
		exclude := tailTopicIDs(tails)

		ids, err := r.queries.ListOLAPRunIDs(ctx, tx, sqlcv2.ListOLAPRunIDsParams{
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			IDFrom:             from,
			IDTo:               to,
			Statuses:           nullStatuses(opts.Statuses),
			TaskVersionIds:     nullUUIDs(opts.TaskVersionIDs),
			MetadataAll:        all,
			ExcludeIds:         exclude,
		})

		if err != nil {
			return fmt.Errorf("could not list run ids: %w", err)
		}

		tailRows, err := r.tailRows(ctx, tx, tenantID, tails, exclude)

		if err != nil {
			return err
		}

		opts.OnlyTasks = false

		for _, row := range tailRows {
			if opts.matches(row) {
				ids = append(ids, row.ID)
			}
		}

		sort.Slice(ids, func(i, j int) bool { return compareUUID(ids[i], ids[j]) > 0 })
		out = ids

		return nil
	})

	return out, err
}

func (r *olapRepository) ListRunsByIDs(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*RunRow, error) {
	var out []*RunRow

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		rows, err := r.queries.ListOLAPRunsByIDs(ctx, tx, sqlcv2.ListOLAPRunsByIDsParams{TenantID: tenantID, Ids: ids})

		if err != nil {
			return err
		}

		table := make(map[uuid.UUID]*RunRow, len(rows))

		for _, row := range rows {
			table[row.ID] = rowOf(row)
		}

		for _, t := range tails {
			for id, tt := range t.topics {
				if slices.Contains(ids, id) {
					if row := tt.apply(table[id]); row != nil {
						table[id] = row
					}
				}
			}
		}

		for _, id := range ids {
			if row, ok := table[id]; ok {
				out = append(out, row)
			}
		}

		return r.fillVersions(ctx, tx, out)
	})

	return out, err
}

func (r *olapRepository) ListChildren(ctx context.Context, tenantID uuid.UUID, parentIDs []uuid.UUID) ([]*RunRow, error) {
	var out []*RunRow

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		rows, err := r.queries.ListOLAPChildren(ctx, tx, sqlcv2.ListOLAPChildrenParams{ParentTaskIds: parentIDs, TenantID: tenantID, IDFrom: minUUID(parentIDs)})

		if err != nil {
			return fmt.Errorf("could not list children: %w", err)
		}

		table := make(map[uuid.UUID]*RunRow, len(rows))

		for _, row := range rows {
			table[row.ID] = rowOf(row)
		}

		// a tail topic's table row that is not a child was not read above: read the rest by id
		exclude := tailTopicIDs(tails)
		var missing []uuid.UUID

		for _, id := range exclude {
			if _, ok := table[id]; !ok {
				missing = append(missing, id)
			}
		}

		if len(missing) > 0 {
			more, err := r.queries.ListOLAPRunsByIDs(ctx, tx, sqlcv2.ListOLAPRunsByIDsParams{TenantID: tenantID, Ids: missing})

			if err != nil {
				return err
			}

			for _, row := range more {
				table[row.ID] = rowOf(row)
			}
		}

		for _, row := range mergeTails(tails, table) {
			table[row.ID] = row
		}

		for _, row := range table {
			if row.ParentTaskID != nil && slices.Contains(parentIDs, *row.ParentTaskID) {
				out = append(out, row)
			}
		}

		sort.Slice(out, func(i, j int) bool { return compareUUID(out[i].ID, out[j].ID) < 0 })

		return r.fill(ctx, tx, out)
	})

	return out, err
}

// minUUID is the smallest of the ids (a child's UUIDv7 is above its parent's).
func minUUID(ids []uuid.UUID) uuid.UUID {
	if len(ids) == 0 {
		return uuid.Nil
	}

	m := ids[0]

	for _, id := range ids[1:] {
		if compareUUID(id, m) < 0 {
			m = id
		}
	}

	return m
}

func (r *olapRepository) CountChildren(ctx context.Context, tenantID uuid.UUID, parentIDs []uuid.UUID) (map[uuid.UUID]int, error) {
	out := make(map[uuid.UUID]int, len(parentIDs))

	if len(parentIDs) == 0 {
		return out, nil
	}

	rows, err := r.queries.CountOLAPChildren(ctx, r.pool, sqlcv2.CountOLAPChildrenParams{ParentTaskIds: parentIDs, TenantID: tenantID, IDFrom: minUUID(parentIDs)})

	if err != nil {
		return nil, fmt.Errorf("could not count children: %w", err)
	}

	for _, row := range rows {
		if row.ParentTaskID != nil {
			out[*row.ParentTaskID] = int(row.Count)
		}
	}

	return out, nil
}

// The metrics (section 7 of sql/schema/v2.sql): the aggregate and its unfolded deltas summed over the
// window in the tail's snapshot, then the tail merged: the table rows of the tail's topics leave the
// sums (the aggregate counted them in their table state) and the same rows with the tail laid over
// enter them, so the current minute is exact up to the snapshot. Both count the rows that are not
// a DAG's step (NOT is_step: a DAG of n steps counts 1, as in v1; section 7 of sql/schema/v2.sql).

func (r *olapRepository) StatusCounts(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) (map[sqlcv2.V2OlapRunStatus]int64, error) {
	counts := make(map[sqlcv2.V2OlapRunStatus]int64)
	window := newMinuteWindow(opts.Since, opts.Until)

	in := func(row *RunRow) bool {
		return !row.IsStep && window.holds(row) && (len(opts.TaskVersionIDs) == 0 || slices.Contains(opts.TaskVersionIDs, row.TaskVersionID))
	}

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		if err := window.clampToRetained(ctx, r.queries, tx); err != nil {
			return err
		}

		since, until := window.bounds()

		sums, err := r.queries.SumOLAPRunMinutes(ctx, tx, sqlcv2.SumOLAPRunMinutesParams{
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			Since:              since,
			Until:              until,
			TaskVersionIds:     nullUUIDs(opts.TaskVersionIDs),
		})

		if err != nil {
			return fmt.Errorf("could not sum the run aggregates: %w", err)
		}

		counts[sqlcv2.V2OlapRunStatusQUEUED] = sums.Queued
		counts[sqlcv2.V2OlapRunStatusRUNNING] = sums.Running
		counts[sqlcv2.V2OlapRunStatusCOMPLETED] = sums.Completed
		counts[sqlcv2.V2OlapRunStatusFAILED] = sums.Failed
		counts[sqlcv2.V2OlapRunStatusCANCELLED] = sums.Cancelled
		counts[sqlcv2.V2OlapRunStatusEVICTED] = sums.Evicted

		table, err := r.tailTable(ctx, tx, tenantID, tailTopicIDs(tails))

		if err != nil {
			return err
		}

		for _, row := range table {
			if in(row) {
				counts[row.Status]--
			}
		}

		for _, row := range mergeTails(tails, table) {
			if in(row) {
				counts[row.Status]++
			}
		}

		return nil
	})

	return counts, err
}

func (r *olapRepository) PointMetrics(ctx context.Context, tenantID uuid.UUID, since, until time.Time, bucket time.Duration) ([]*Point, error) {
	if bucket <= 0 || !until.After(since) {
		return []*Point{}, nil
	}

	window := newMinuteWindow(since, &until)
	points := make(map[time.Time]*Point)

	point := func(t time.Time) *Point {
		p, ok := points[t]

		if !ok {
			p = &Point{Time: t}
			points[t] = p
		}

		return p
	}

	adjust := func(row *RunRow, by int64) {
		if row.IsStep || !window.holds(row) {
			return
		}

		switch row.Status {
		case sqlcv2.V2OlapRunStatusCOMPLETED:
			point(binTime(row.CreatedAt(), bucket)).Succeeded += by
		case sqlcv2.V2OlapRunStatusFAILED:
			point(binTime(row.CreatedAt(), bucket)).Failed += by
		}
	}

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		if err := window.clampToRetained(ctx, r.queries, tx); err != nil {
			return err
		}

		from, to := window.bounds()

		rows, err := r.queries.SumOLAPRunMinutePoints(ctx, tx, sqlcv2.SumOLAPRunMinutePointsParams{
			BucketWidth:        pgtype.Interval{Microseconds: bucket.Microseconds(), Valid: true},
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			Since:              from,
			Until:              to,
		})

		if err != nil {
			return fmt.Errorf("could not sum the run aggregates per bucket: %w", err)
		}

		for _, row := range rows {
			p := point(row.Bucket.Time.UTC())
			p.Succeeded, p.Failed = row.Succeeded, row.Failed
		}

		table, err := r.tailTable(ctx, tx, tenantID, tailTopicIDs(tails))

		if err != nil {
			return err
		}

		for _, row := range table {
			adjust(row, -1)
		}

		for _, row := range mergeTails(tails, table) {
			adjust(row, 1)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	out := make([]*Point, 0, len(points))

	for _, p := range points {
		if p.Succeeded != 0 || p.Failed != 0 {
			out = append(out, p)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })

	return out, nil
}

// Workers (the API's list and get from the core worker tables; not OLAP rows, read here because the
// OLAP repository is the API's read model of a v2 tenant).

func (r *olapRepository) ListWorkers(ctx context.Context, tenantID uuid.UUID, opts ListWorkersOpts) ([]*WorkerRow, int64, error) {
	if opts.Limit <= 0 {
		opts.Limit = 1
	}

	if opts.Offset < 0 {
		opts.Offset = 0
	}

	params := sqlcv2.ListWorkersForAPIParams{
		TenantID:         tenantID,
		IncludeOperators: opts.IncludeOperators,
		Statuses:         nullStrings(opts.Statuses),
		LabelKeys:        nullStrings(opts.LabelKeys),
		LabelValues:      nullStrings(opts.LabelValues),
		RowLimit:         opts.Limit,
		RowOffset:        opts.Offset,
	}

	rows, err := r.queries.ListWorkersForAPI(ctx, r.pool, params)

	if err != nil {
		return nil, 0, fmt.Errorf("could not list workers: %w", err)
	}

	out := make([]*WorkerRow, 0, len(rows))
	var total int64

	// the total rides on the rows; an offset past the last row has none, so the first row is asked
	if len(rows) == 0 && opts.Offset > 0 {
		params.RowOffset, params.RowLimit = 0, 1

		if first, err := r.queries.ListWorkersForAPI(ctx, r.pool, params); err != nil {
			return nil, 0, fmt.Errorf("could not count workers: %w", err)
		} else if len(first) > 0 {
			total = first[0].Total
		}
	}

	for _, row := range rows {
		total = row.Total
		w, err := workerOf(&sqlcv2.GetWorkerForAPIRow{
			ID: row.ID, TenantID: row.TenantID, Namespace: row.Namespace, Name: row.Name, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
			ProcessID: row.ProcessID, OperatorID: row.OperatorID, Language: row.Language, LanguageVersion: row.LanguageVersion, Os: row.Os,
			RuntimeExtra: row.RuntimeExtra, SdkVersion: row.SdkVersion, Active: row.Active, IsPaused: row.IsPaused, Actions: row.Actions, Labels: row.Labels, Slots: row.Slots,
		})

		if err != nil {
			return nil, 0, err
		}

		out = append(out, w)
	}

	return out, total, nil
}

func (r *olapRepository) GetWorker(ctx context.Context, id uuid.UUID) (*WorkerRow, error) {
	row, err := r.queries.GetWorkerForAPI(ctx, r.pool, id)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("could not read worker %s: %w", id, err)
	}

	return workerOf(row)
}

func workerOf(row *sqlcv2.GetWorkerForAPIRow) (*WorkerRow, error) {
	w := &WorkerRow{
		ID:         row.ID,
		TenantID:   row.TenantID,
		Namespace:  row.Namespace,
		Name:       row.Name,
		CreatedAt:  row.CreatedAt.Time,
		UpdatedAt:  row.UpdatedAt.Time,
		ProcessID:  row.ProcessID,
		OperatorID: row.OperatorID,
		Active:     row.Active,
		Paused:     row.IsPaused,
		SDK: WorkerSDK{
			LanguageVersion: row.LanguageVersion.String,
			Version:         row.SdkVersion.String,
			OS:              row.Os.String,
		},
		Actions: row.Actions,
		Labels:  []WorkerLabelRow{},
		Slots:   map[string]int32{},
	}

	if row.Language.Valid {
		w.SDK.Language = string(row.Language.V2WorkerSdks)
	}

	if err := json.Unmarshal(row.Labels, &w.Labels); err != nil {
		return nil, fmt.Errorf("worker %s: bad labels: %w", row.ID, err)
	}

	if err := json.Unmarshal(row.Slots, &w.Slots); err != nil {
		return nil, fmt.Errorf("worker %s: bad slots: %w", row.ID, err)
	}

	return w, nil
}

// requeueMessages are what a reassignment's event says, by why the scheduler gave up on the worker.
var requeueMessages = map[RequeueReason]string{
	RequeueUnacknowledged: "No worker acknowledged the task; it was queued again.",
	RequeueWorkerDown:     "The task's worker died; it was queued again.",
	RequeueEvicted:        "The evicted task's wait ended; it was queued again.",
}
