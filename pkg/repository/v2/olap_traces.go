package v2

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatchetprom "github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The traces of a v2 tenant (section 9 of sql/schema/v2.sql). Two writers share the two tables: the
// OTLP collector stores the spans the SDKs export (CreateSpans), and the OLAP writer derives the
// engine's own spans of a run's lifecycle from the batch it has just applied (observe, below): the
// workflow run's root span on TASK_CREATED, the event span of the user event that triggered it, the
// queued span on TASK_ASSIGNED and the step run span on the final event, as v1's OLAP controller
// derives them from the task events (internal/services/controllers/olap/engine_spans.go), with the
// same ids. The engine spans are written after the batch and outside its transaction, best effort: a
// span write that fails is logged and the batch stands, and a replayed batch writes the same rows into
// the conflict. The same pass observes the tenant's Prometheus series (hatchet_tenant_*), which v1's
// controllers observe along their own writes.
//
// A run's spans are in the trace of its workflow run: the trace the SDK's traceparent names when the
// run's metadata carries one, else the trace of the run that spawned it or of the event's source,
// else one derived from the workflow run id. The root span decides, and names the trace in the
// lookup table; the lifecycle spans of a later batch find it there.

// olapObservers is what Apply reports beyond the tables. Both are off unless the engine is configured
// for them (WithTraces, WithTenantMetrics).
type olapObservers struct {
	traces  bool
	metrics *hatchetprom.Gate
}

// spanBatch is what one Apply collects for the observers: the created runs with their headers and
// versions, the user events of the batch, and the lifecycle events it applied.
type spanBatch struct {
	ns       Namespace
	created  []*createdRun
	events   map[uuid.UUID]*UserEventHeader
	assigned []lifecycleEvent
	final    []lifecycleEvent
	requeued []lifecycleEvent
	// started is when each attempt started, requeuedAt when each attempt was queued (the attempt a
	// TASK_REQUEUED moved the task on to)
	started    map[taskAttempt]time.Time
	requeuedAt map[taskAttempt]time.Time
}

type createdRun struct {
	row EventRow
	h   *TaskCreatedHeader
	v   *TaskVersionInfo
}

type lifecycleEvent struct {
	row     EventRow
	attempt int32
	at      time.Time
	err     *string
}

type taskAttempt struct {
	id      uuid.UUID
	attempt int32
}

func (r *olapRepository) newSpanBatch(ns Namespace) *spanBatch {
	if !r.observers.traces && r.observers.metrics == nil {
		return nil
	}

	return &spanBatch{ns: ns, events: make(map[uuid.UUID]*UserEventHeader), started: make(map[taskAttempt]time.Time), requeuedAt: make(map[taskAttempt]time.Time)}
}

func (sb *spanBatch) addCreated(row EventRow, h *TaskCreatedHeader, v *TaskVersionInfo) {
	if sb != nil {
		sb.created = append(sb.created, &createdRun{row: row, h: h, v: v})
	}
}

func (sb *spanBatch) addEvent(id uuid.UUID, h *UserEventHeader) {
	if sb != nil {
		sb.events[id] = h
	}
}

func (sb *spanBatch) addAssigned(row EventRow, h *TaskAssignedHeader) {
	if sb != nil {
		sb.assigned = append(sb.assigned, lifecycleEvent{row: row, attempt: h.Attempt, at: reportTime(h.At, row.InsertedAt)})
	}
}

func (sb *spanBatch) addStarted(row EventRow, h *ReportHeader) {
	if sb != nil {
		sb.started[taskAttempt{row.TopicID, derefInt32(h.Attempt)}] = reportTime(h.At, row.InsertedAt)
	}
}

func (sb *spanBatch) addRequeued(row EventRow, h *TaskRequeuedHeader) {
	if sb != nil {
		at := reportTime(h.At, row.InsertedAt)
		sb.requeued = append(sb.requeued, lifecycleEvent{row: row, attempt: h.AbandonedAttempt, at: at, err: h.Error})
		sb.requeuedAt[taskAttempt{row.TopicID, h.AbandonedAttempt + 1}] = at
	}
}

func (sb *spanBatch) addFinal(row EventRow, h *ReportHeader) {
	if sb != nil {
		sb.final = append(sb.final, lifecycleEvent{row: row, attempt: derefInt32(h.Attempt), at: reportTime(h.At, row.InsertedAt), err: h.Error})
	}
}

func (sb *spanBatch) empty() bool {
	return sb == nil || (len(sb.created) == 0 && len(sb.assigned) == 0 && len(sb.final) == 0 && len(sb.requeued) == 0)
}

// observe runs the observers over an applied batch. Nothing here fails the batch.
func (r *olapRepository) observe(ctx context.Context, sb *spanBatch) {
	if sb.empty() {
		return
	}

	runs, err := r.observedRuns(ctx, sb)

	if err != nil {
		r.l.Warn().Err(err).Int64("tenant_namespace_id", sb.ns.ID).Msg("v2 olap: could not read the runs of a batch for its spans and metrics")
		return
	}

	if r.observers.traces {
		if err := r.writeEngineSpans(ctx, sb, runs); err != nil {
			r.l.Warn().Err(err).Int64("tenant_namespace_id", sb.ns.ID).Msg("v2 olap: could not write the engine spans of a batch")
		}
	}

	if r.observers.metrics != nil && r.observers.metrics.Enabled(ctx, sb.ns.TenantID) {
		observeTenantMetrics(sb, runs)
	}
}

// observedRuns is every run the batch touched, with its version joined: the created ones from their
// headers, the others and the parents of the created ones from the table, which the batch has just
// written to.
func (r *olapRepository) observedRuns(ctx context.Context, sb *spanBatch) (map[uuid.UUID]*RunRow, error) {
	runs := make(map[uuid.UUID]*RunRow, len(sb.created)+len(sb.assigned)+len(sb.final))

	for _, c := range sb.created {
		runs[c.row.TopicID] = runFromHeader(sb.ns, c)
	}

	var lookup []uuid.UUID

	need := func(id uuid.UUID) {
		if _, ok := runs[id]; !ok && !slices.Contains(lookup, id) {
			lookup = append(lookup, id)
		}
	}

	for _, c := range sb.created {
		if c.h.ParentTaskID != nil {
			need(*c.h.ParentTaskID)
		}
	}

	for _, events := range [][]lifecycleEvent{sb.assigned, sb.final, sb.requeued} {
		for _, e := range events {
			need(e.row.TopicID)
		}
	}

	if len(lookup) == 0 {
		return runs, nil
	}

	rows, err := r.queries.ListOLAPRunsByIDs(ctx, r.pool, sqlcv2.ListOLAPRunsByIDsParams{TenantID: sb.ns.TenantID, Ids: lookup})

	if err != nil {
		return nil, err
	}

	found := make([]*RunRow, 0, len(rows))

	for _, row := range rows {
		run := rowOf(row)
		found = append(found, run)
		runs[run.ID] = run
	}

	if err := r.fillVersions(ctx, r.pool, found); err != nil {
		return nil, err
	}

	return runs, nil
}

// runFromHeader is a created run as its TASK_CREATED header and version describe it.
func runFromHeader(ns Namespace, c *createdRun) *RunRow {
	run := &RunRow{
		ID:                 c.row.TopicID,
		TenantID:           ns.TenantID,
		TenantNamespaceID:  ns.ID,
		TaskVersionID:      c.h.TaskVersionID,
		IsDAG:              c.v.IsDAG,
		IsStep:             c.h.isStep(),
		IsDurable:          c.v.IsDurable,
		IsRoot:             c.h.RootTaskID == c.row.TopicID,
		ParentTaskID:       c.h.ParentTaskID,
		CreatedEventID:     c.row.ID,
		CreatedChunkID:     c.row.ChunkID,
		AdditionalMetadata: c.h.AdditionalMetadata,
		RootTaskID:         c.h.RootTaskID,
		joined:             true,
	}

	if c.h.Trigger != nil {
		id := c.h.Trigger.EventID
		run.TriggeringEventID = &id
	}

	run.setVersion(c.v)
	run.setAction(c.h.ActionID)

	return run
}

// workflowRunID is what the API calls the run of a task: a step's DAG run, else the task itself.
func workflowRunID(run *RunRow) uuid.UUID {
	if run.IsStep && run.ParentTaskID != nil {
		return *run.ParentTaskID
	}

	return run.ID
}

// eventInfo is what the event spans need of a user event.
type eventInfo struct {
	id                 uuid.UUID
	key                string
	additionalMetadata []byte
}

func (e *eventInfo) seenAt() time.Time { return uuidv7Time(e.id) }

// writeEngineSpans derives and writes the engine spans of the batch.
func (r *olapRepository) writeEngineSpans(ctx context.Context, sb *spanBatch, runs map[uuid.UUID]*RunRow) error {
	events, err := r.triggeringEvents(ctx, sb, runs)

	if err != nil {
		return err
	}

	// the traces by workflow run id: the roots created here name theirs, the others are looked up
	traces := make(map[uuid.UUID][]byte)
	var spans []*repository.SpanData

	for _, c := range sb.created {
		run := runs[c.row.TopicID]

		if run.IsStep {
			continue
		}

		root, parentSpanID := rootSpanLinks(run, runs)
		traces[run.ID] = root.trace

		attrs, _ := json.Marshal(map[string]string{
			"hatchet.span_source":     "engine",
			"hatchet.workflow_run_id": run.ID.String(),
			"hatchet.workflow_id":     run.TaskVersionID.String(),
			"hatchet.workflow_name":   run.WorkflowName(),
		})

		at := nanos(run.CreatedAt())
		span := repository.NewEngineSpan(sb.ns.TenantID, repository.EngineSpanWorkflowRun, root.trace, repository.DeriveWorkflowRunSpanID(run.ID), parentSpanID, at, at, attrs)
		id := run.ID
		span.WorkflowRunID = &id
		spans = append(spans, span)

		if ev, ok := events[derefUUID(run.TriggeringEventID)]; ok {
			spans = append(spans, eventSpans(sb.ns.TenantID, run, ev, root)...)
		}
	}

	var lookups []uuid.UUID

	for _, events := range [][]lifecycleEvent{sb.assigned, sb.final} {
		for _, e := range events {
			if run, ok := runs[e.row.TopicID]; ok && !run.IsDAG {
				if wf := workflowRunID(run); traces[wf] == nil && !slices.Contains(lookups, wf) {
					lookups = append(lookups, wf)
				}
			}
		}
	}

	if len(lookups) > 0 {
		rows, err := r.queries.ListOTelTraceLookupsByRunIDs(ctx, r.pool, sqlcv2.ListOTelTraceLookupsByRunIDsParams{TenantID: sb.ns.TenantID, RunIds: lookups})

		if err != nil {
			return fmt.Errorf("could not look up the traces of the batch's runs: %w", err)
		}

		// ordered by run, attempt, start: the last row of a run is its highest attempt's newest
		for _, row := range rows {
			traces[row.RunID] = row.TraceID
		}
	}

	traceOf := func(run *RunRow) []byte {
		wf := workflowRunID(run)

		if t, ok := traces[wf]; ok {
			return t
		}

		// the root span is not written (yet): the trace the run's metadata or its id names
		t := resolveTraceID(run.AdditionalMetadata, wf)
		traces[wf] = t

		return t
	}

	for _, e := range sb.assigned {
		run, ok := runs[e.row.TopicID]

		if !ok || run.IsDAG {
			continue
		}

		start, ok := sb.requeuedAt[taskAttempt{run.ID, e.attempt}]

		if !ok {
			start = run.CreatedAt()
		}

		spans = append(spans, lifecycleSpan(sb.ns.TenantID, repository.EngineSpanQueued, "queued", run, e.attempt, traceOf(run), start, e.at, nil, ""))
	}

	for _, e := range sb.final {
		run, ok := runs[e.row.TopicID]

		if !ok || run.IsDAG || e.row.Kind == EventKindTaskSkipped {
			continue
		}

		start, ok := sb.started[taskAttempt{run.ID, e.attempt}]

		if !ok {
			if run.StartedAt != nil {
				start = *run.StartedAt
			} else {
				start = run.CreatedAt()
			}
		}

		var (
			status  = tracev1.Status_STATUS_CODE_OK
			message string
		)

		if e.row.Kind != EventKindTaskCompleted {
			status = tracev1.Status_STATUS_CODE_ERROR
			message = finalMessage(e)
		}

		spans = append(spans, lifecycleSpan(sb.ns.TenantID, repository.EngineSpanStepRun, "step_run", run, e.attempt, traceOf(run), start, e.at, &status, message))
	}

	return r.insertSpans(ctx, sb.ns.TenantID, spans)
}

// triggeringEvents is the user event of every created run an event triggered: from the batch when the
// event is in it, else its OLAP row.
func (r *olapRepository) triggeringEvents(ctx context.Context, sb *spanBatch, runs map[uuid.UUID]*RunRow) (map[uuid.UUID]*eventInfo, error) {
	events := make(map[uuid.UUID]*eventInfo)
	var lookup []uuid.UUID

	for _, c := range sb.created {
		run := runs[c.row.TopicID]

		if run.IsStep || run.TriggeringEventID == nil {
			continue
		}

		id := *run.TriggeringEventID

		if h, ok := sb.events[id]; ok {
			events[id] = &eventInfo{id: id, key: h.Key, additionalMetadata: h.AdditionalMetadata}
		} else if !slices.Contains(lookup, id) {
			lookup = append(lookup, id)
		}
	}

	if len(lookup) == 0 {
		return events, nil
	}

	rows, err := r.queries.ListOLAPEventsByIDs(ctx, r.pool, sqlcv2.ListOLAPEventsByIDsParams{TenantID: sb.ns.TenantID, Ids: lookup})

	if err != nil {
		return nil, fmt.Errorf("could not read the triggering events of the batch: %w", err)
	}

	for _, row := range rows {
		events[row.ID] = &eventInfo{id: row.ID, key: row.Key, additionalMetadata: row.AdditionalMetadata}
	}

	return events, nil
}

// rootTrace is the trace a workflow run's root span is in and how it got there.
type rootTrace struct {
	trace []byte
	// fromSDK: the trace is the one the SDK's traceparent named
	fromSDK bool
	// source is the run that pushed the triggering event, when its metadata says so
	source parentInfo
}

// parentInfo is what a run's metadata says of where it came from: the run that pushed the event that
// triggered it (hatchet__source_*), or the event alone (hatchet__event_id).
type parentInfo struct {
	wfRunID   uuid.UUID
	stepRunID uuid.UUID
	eventID   uuid.UUID
}

func parseParentInfo(additionalMetadata []byte) parentInfo {
	var pi parentInfo

	if len(additionalMetadata) == 0 {
		return pi
	}

	var meta map[string]interface{}

	if err := json.Unmarshal(additionalMetadata, &meta); err != nil {
		return pi
	}

	pi.wfRunID = metaUUID(meta, "hatchet__source_workflow_run_id")
	pi.stepRunID = metaUUID(meta, "hatchet__source_step_run_id")
	pi.eventID = metaUUID(meta, "hatchet__event_id")

	return pi
}

func metaUUID(meta map[string]interface{}, key string) uuid.UUID {
	s, _ := meta[key].(string)
	id, err := uuid.Parse(s)

	if err != nil {
		return uuid.Nil
	}

	return id
}

// rootSpanLinks is the trace and parent span of a workflow run's root span, as v1's
// buildWorkflowRunRootSpan decides them: a spawned child hangs under its parent task's step run span
// in the parent's trace; a run an event triggered hangs under the event's span, in the event's
// source's trace when a task pushed it; and an SDK traceparent in the run's metadata overrides the
// trace and, failing another parent, the parent span.
func rootSpanLinks(run *RunRow, runs map[uuid.UUID]*RunRow) (rootTrace, []byte) {
	pi := parseParentInfo(run.AdditionalMetadata)
	root := rootTrace{trace: repository.DeriveWorkflowRunTraceID(run.ID), source: pi}
	sdkTrace := repository.TraceIDFromTraceparent(run.AdditionalMetadata)

	var parentSpanID []byte

	switch {
	case run.ParentTaskID != nil:
		// the parent's workflow run names the trace; the parent's step run span is the parent
		parentWf := *run.ParentTaskID

		if parent, ok := runs[*run.ParentTaskID]; ok {
			parentWf = workflowRunID(parent)
		}

		root.trace = repository.DeriveWorkflowRunTraceID(parentWf)
		parentSpanID = repository.DeriveStepRunSpanID(*run.ParentTaskID, 0, "step_run")
	case pi.eventID != uuid.Nil:
		// the event span of this (event, run) pair, in the source run's trace when a task pushed
		// the event; with an SDK traceparent the event span is keyed by this run (eventSpans)
		eventWf := pi.wfRunID

		if eventWf == uuid.Nil || sdkTrace != nil {
			eventWf = run.ID
		} else {
			root.trace = repository.DeriveWorkflowRunTraceID(pi.wfRunID)
		}

		parentSpanID = repository.DeriveEventSpanID(pi.eventID, eventWf)
	case pi.wfRunID != uuid.Nil:
		root.trace = repository.DeriveWorkflowRunTraceID(pi.wfRunID)
	}

	if sdkTrace != nil {
		root.trace, root.fromSDK = sdkTrace, true

		if parentSpanID == nil {
			if sdkParent := repository.SpanIDFromTraceparent(run.AdditionalMetadata); sdkParent != nil && !bytes.Equal(sdkParent, repository.DeriveWorkflowRunSpanID(run.ID)) {
				parentSpanID = sdkParent
			}
		}
	}

	return root, parentSpanID
}

// eventSpans is the event span of a run an event triggered, in the run's trace (hung under the SDK's
// push span when the event carried a traceparent), and the event_emitted span of the task that pushed
// the event, when one did: in the source run's trace, under its step run span.
func eventSpans(tenantID uuid.UUID, run *RunRow, ev *eventInfo, root rootTrace) []*repository.SpanData {
	at := nanos(ev.seenAt())

	attrs, _ := json.Marshal(map[string]string{
		"hatchet.span_source": "engine",
		"hatchet.event_key":   ev.key,
		"hatchet.event_id":    ev.id.String(),
	})

	trace := repository.DeriveWorkflowRunTraceID(run.ID)
	var parentSpanID []byte

	if sdkTrace := repository.TraceIDFromTraceparent(ev.additionalMetadata); sdkTrace != nil {
		trace = sdkTrace
		parentSpanID = repository.SpanIDFromTraceparent(ev.additionalMetadata)
	}

	wf := run.ID
	span := repository.NewEngineSpan(tenantID, repository.EngineSpanEvent, trace, repository.DeriveEventSpanID(ev.id, run.ID), parentSpanID, at, at, attrs)
	span.WorkflowRunID = &wf
	spans := []*repository.SpanData{span}

	if root.source.wfRunID != uuid.Nil && root.source.stepRunID != uuid.Nil {
		triggered, _ := json.Marshal([]string{run.ID.String()})

		attrs, _ := json.Marshal(map[string]string{
			"hatchet.span_source":                "engine",
			"hatchet.event_key":                  ev.key,
			"hatchet.event_id":                   ev.id.String(),
			"hatchet.workflow_run_id":            root.source.wfRunID.String(),
			"hatchet.triggered_workflow_run_ids": string(triggered),
		})

		source := root.source.wfRunID
		emitted := repository.NewEngineSpan(tenantID, repository.EngineSpanEventEmitted, repository.DeriveWorkflowRunTraceID(source), repository.DeriveEventSpanID(ev.id, source), repository.DeriveStepRunSpanID(root.source.stepRunID, 0, "step_run"), at, at, attrs)
		emitted.WorkflowRunID = &source
		spans = append(spans, emitted)
	}

	return spans
}

// resolveTraceID is the trace of a run whose root span this writer has not seen: the SDK's
// traceparent, the event source's, else the workflow run's own.
func resolveTraceID(additionalMetadata []byte, wf uuid.UUID) []byte {
	if t := repository.TraceIDFromTraceparent(additionalMetadata); t != nil {
		return t
	}

	if pi := parseParentInfo(additionalMetadata); pi.wfRunID != uuid.Nil {
		return repository.DeriveWorkflowRunTraceID(pi.wfRunID)
	}

	return repository.DeriveWorkflowRunTraceID(wf)
}

// lifecycleSpan is a task attempt's queued or step run span, under the workflow run's root span.
func lifecycleSpan(tenantID uuid.UUID, name, kind string, run *RunRow, attempt int32, trace []byte, start, end time.Time, status *tracev1.Status_StatusCode, message string) *repository.SpanData {
	wf := workflowRunID(run)

	attrs, _ := json.Marshal(map[string]string{
		"hatchet.span_source":         "engine",
		"hatchet.step_run_id":         run.ID.String(),
		"hatchet.workflow_run_id":     wf.String(),
		"hatchet.step_name":           run.TaskName,
		"hatchet.retry_count":         fmt.Sprintf("%d", attempt),
		"hatchet.action_id":           run.ActionID,
		"hatchet.task_name":           run.TaskName,
		"hatchet.workflow_id":         run.TaskVersionID.String(),
		"hatchet.workflow_version_id": run.TaskVersionID.String(),
		"hatchet.step_id":             run.TaskVersionID.String(),
	})

	span := repository.NewEngineSpan(tenantID, name, trace, repository.DeriveStepRunSpanID(run.ID, attempt, kind), repository.DeriveWorkflowRunSpanID(wf), nanos(start), nanos(end), attrs)

	if status != nil {
		span.StatusCode = *status
		span.StatusMessage = message
	}

	id := run.ID
	span.TaskRunExternalID = &id
	span.WorkflowRunID = &wf
	span.RetryCount = attempt

	return span
}

func finalMessage(e lifecycleEvent) string {
	if e.err != nil && *e.err != "" {
		return *e.err
	}

	switch e.row.Kind { // nolint:exhaustive
	case EventKindTaskCancelled:
		return "task cancelled"
	case EventKindTaskFailed:
		return "task failed"
	default:
		return ""
	}
}

func nanos(t time.Time) uint64 {
	if n := t.UnixNano(); n > 0 {
		return uint64(n)
	}

	return 0
}

// CreateSpans stores spans the SDKs exported, and the lookup rows that find their runs' traces.
func (r *olapRepository) CreateSpans(ctx context.Context, tenantID uuid.UUID, spans []*repository.SpanData) error {
	return r.insertSpans(ctx, tenantID, spans)
}

// insertSpans writes the spans and their lookup rows, in two statements on the pool. Spans before the
// OLAP tables' first retained day have no partition and are dropped, as the writer drops the events
// of such runs; a lookup row is one per (run, attempt, trace) of a span's task and workflow run.
func (r *olapRepository) insertSpans(ctx context.Context, tenantID uuid.UUID, spans []*repository.SpanData) error {
	if len(spans) == 0 {
		return nil
	}

	retainedFrom, err := r.retained(ctx, r.pool)

	if err != nil {
		return err
	}

	n := len(spans)
	p := sqlcv2.InsertOTelSpansParams{}
	lookups := sqlcv2.InsertOTelTraceLookupsParams{}
	seen := make(map[string]bool)

	addLookup := func(id *uuid.UUID, attempt int32, trace []byte, start time.Time) {
		if id == nil || *id == uuid.Nil || (*id).Version() != 7 || uuidv7Time(*id).Before(retainedFrom) {
			return
		}

		key := fmt.Sprintf("%s/%d/%s", id, attempt, hex.EncodeToString(trace))

		if seen[key] {
			return
		}

		seen[key] = true
		lookups.TenantIds = append(lookups.TenantIds, tenantID)
		lookups.RunIds = append(lookups.RunIds, *id)
		lookups.Attempts = append(lookups.Attempts, attempt)
		lookups.TraceIds = append(lookups.TraceIds, trace)
		lookups.StartTimes = append(lookups.StartTimes, pgtype.Timestamptz{Time: start, Valid: true})
	}

	for _, sd := range spans {
		start := time.Unix(0, int64(sd.StartTimeUnixNano)) // nolint:gosec

		if start.Before(retainedFrom) {
			n--
			continue
		}

		resourceAttrs := []byte(sd.ResourceAttributes)

		if len(resourceAttrs) == 0 {
			resourceAttrs = []byte("{}")
		}

		spanAttrs := []byte(sd.Attributes)

		if len(spanAttrs) == 0 {
			spanAttrs = []byte("{}")
		}

		p.TenantIds = append(p.TenantIds, tenantID)
		p.TraceIds = append(p.TraceIds, sd.TraceID)
		p.SpanIds = append(p.SpanIds, sd.SpanID)
		p.ParentSpanIds = append(p.ParentSpanIds, nonNilBytes(sd.ParentSpanID))
		p.Names = append(p.Names, sd.Name)
		p.Kinds = append(p.Kinds, string(spanKindOf(sd.Kind)))
		p.ServiceNames = append(p.ServiceNames, serviceNameOf(resourceAttrs))
		p.StatusCodes = append(p.StatusCodes, string(statusCodeOf(sd.StatusCode)))
		p.StatusMessages = append(p.StatusMessages, sd.StatusMessage)
		p.DurationsNs = append(p.DurationsNs, int64(sd.EndTimeUnixNano-sd.StartTimeUnixNano)) // nolint:gosec
		p.ResourceAttributes = append(p.ResourceAttributes, resourceAttrs)
		p.SpanAttributes = append(p.SpanAttributes, spanAttrs)
		p.ScopeNames = append(p.ScopeNames, sd.InstrumentationScope)
		p.ScopeVersions = append(p.ScopeVersions, sd.InstrumentationScope)
		p.RunIds = append(p.RunIds, derefUUID(sd.TaskRunExternalID))
		p.WorkflowRunIds = append(p.WorkflowRunIds, derefUUID(sd.WorkflowRunID))
		p.Attempts = append(p.Attempts, sd.RetryCount)
		p.StartTimes = append(p.StartTimes, pgtype.Timestamptz{Time: start, Valid: true})

		addLookup(sd.TaskRunExternalID, sd.RetryCount, sd.TraceID, start)

		if sd.WorkflowRunID != nil && (sd.TaskRunExternalID == nil || *sd.WorkflowRunID != *sd.TaskRunExternalID) {
			addLookup(sd.WorkflowRunID, sd.RetryCount, sd.TraceID, start)
		}
	}

	if n == 0 {
		return nil
	}

	if err := r.queries.InsertOTelSpans(ctx, r.pool, p); err != nil {
		return fmt.Errorf("could not insert spans: %w", err)
	}

	if len(lookups.RunIds) > 0 {
		if err := r.queries.InsertOTelTraceLookups(ctx, r.pool, lookups); err != nil {
			return fmt.Errorf("could not insert trace lookups: %w", err)
		}
	}

	return nil
}

// LookUpTraceID is the trace of a run: the highest attempt's newest, pgx.ErrNoRows when none.
func (r *olapRepository) LookUpTraceID(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error) {
	return r.queries.LookUpOTelTrace(ctx, r.pool, sqlcv2.LookUpOTelTraceParams{RunID: runID, TenantID: tenantID})
}

// ListSpansByTraceID is a trace's spans by start time, a page of them, as the API renders a v1 span.
func (r *olapRepository) ListSpansByTraceID(ctx context.Context, tenantID uuid.UUID, traceID []byte, offset, limit int64) (*repository.ListSpansResult, error) {
	rows, err := r.queries.ListOTelSpansByTrace(ctx, r.pool, sqlcv2.ListOTelSpansByTraceParams{
		TenantID:   tenantID,
		TraceID:    traceID,
		SpanOffset: pgtype.Int8{Int64: offset, Valid: true},
		SpanLimit:  pgtype.Int8{Int64: limit, Valid: true},
	})

	if err != nil {
		return nil, fmt.Errorf("could not list the spans of a trace: %w", err)
	}

	spans := make([]*repository.OtelSpanRow, 0, len(rows))

	for _, row := range rows {
		var parent pgtype.Text

		if len(row.ParentSpanID) > 0 {
			parent = pgtype.Text{String: hex.EncodeToString(row.ParentSpanID), Valid: true}
		}

		spans = append(spans, &repository.OtelSpanRow{
			TraceID:            hex.EncodeToString(row.TraceID),
			SpanID:             hex.EncodeToString(row.SpanID),
			ParentSpanID:       parent,
			SpanName:           row.Name,
			SpanKind:           enums.V1OtelSpanKind(row.Kind),
			ServiceName:        row.ServiceName,
			StatusCode:         enums.V1OtelStatusCode(row.StatusCode),
			StatusMessage:      row.StatusMessage,
			DurationNs:         row.DurationNs,
			StartTime:          row.StartTime,
			ResourceAttributes: row.ResourceAttributes,
			SpanAttributes:     row.SpanAttributes,
			ScopeName:          row.ScopeName,
			ScopeVersion:       row.ScopeVersion,
			RetryCount:         row.Attempt,
		})
	}

	return &repository.ListSpansResult{Rows: spans, Total: int64(len(spans))}, nil
}

func spanKindOf(kind tracev1.Span_SpanKind) sqlcv2.V2OtelSpanKind {
	switch kind { // nolint:exhaustive
	case tracev1.Span_SPAN_KIND_INTERNAL:
		return sqlcv2.V2OtelSpanKindINTERNAL
	case tracev1.Span_SPAN_KIND_SERVER:
		return sqlcv2.V2OtelSpanKindSERVER
	case tracev1.Span_SPAN_KIND_CLIENT:
		return sqlcv2.V2OtelSpanKindCLIENT
	case tracev1.Span_SPAN_KIND_PRODUCER:
		return sqlcv2.V2OtelSpanKindPRODUCER
	case tracev1.Span_SPAN_KIND_CONSUMER:
		return sqlcv2.V2OtelSpanKindCONSUMER
	default:
		return sqlcv2.V2OtelSpanKindUNSPECIFIED
	}
}

func statusCodeOf(code tracev1.Status_StatusCode) sqlcv2.V2OtelStatusCode {
	switch code { // nolint:exhaustive
	case tracev1.Status_STATUS_CODE_OK:
		return sqlcv2.V2OtelStatusCodeOK
	case tracev1.Status_STATUS_CODE_ERROR:
		return sqlcv2.V2OtelStatusCodeERROR
	default:
		return sqlcv2.V2OtelStatusCodeUNSET
	}
}

func serviceNameOf(resourceAttrs []byte) string {
	var attrs map[string]interface{}

	if err := json.Unmarshal(resourceAttrs, &attrs); err == nil {
		if name, ok := attrs["service.name"].(string); ok && name != "" {
			return name
		}
	}

	return "unknown"
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}

	return b
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}

	return *id
}

func derefInt32(i *int32) int32 {
	if i == nil {
		return 0
	}

	return *i
}

// observeTenantMetrics observes the tenant's Prometheus series for the batch, as v1's controllers
// observe them along their writes: the task counters (a DAG run is not a task, its steps are) and the
// duration histogram of the workflow runs that ended (a standalone task's or a DAG run's, by the
// workflow's name and final status).
func observeTenantMetrics(sb *spanBatch, runs map[uuid.UUID]*RunRow) {
	tenant := sb.ns.TenantID.String()

	for _, c := range sb.created {
		if run := runs[c.row.TopicID]; run != nil && !run.IsDAG {
			hatchetprom.TenantCreatedTasks.WithLabelValues(tenant).Inc()
		}
	}

	for _, e := range sb.assigned {
		if run := runs[e.row.TopicID]; run != nil && !run.IsDAG {
			hatchetprom.TenantAssignedTasks.WithLabelValues(tenant).Inc()
		}
	}

	for _, e := range sb.requeued {
		if run := runs[e.row.TopicID]; run != nil && !run.IsDAG {
			hatchetprom.TenantRetriedTasks.WithLabelValues(tenant).Inc()
		}
	}

	for _, e := range sb.final {
		run := runs[e.row.TopicID]

		if run == nil {
			continue
		}

		if !run.IsDAG {
			switch e.row.Kind { // nolint:exhaustive
			case EventKindTaskCompleted:
				hatchetprom.TenantSucceededTasks.WithLabelValues(tenant).Inc()
			case EventKindTaskFailed:
				hatchetprom.TenantFailedTasks.WithLabelValues(tenant).Inc()
			case EventKindTaskCancelled:
				hatchetprom.TenantCancelledTasks.WithLabelValues(tenant).Inc()
			case EventKindTaskSkipped:
				hatchetprom.TenantSkippedTasks.WithLabelValues(tenant).Inc()
			}
		}

		if run.IsStep || e.row.Kind == EventKindTaskSkipped {
			continue
		}

		start, ok := sb.started[taskAttempt{run.ID, e.attempt}]

		if !ok && run.StartedAt != nil {
			start, ok = *run.StartedAt, true
		}

		if !ok || run.WorkflowName() == "" {
			continue
		}

		hatchetprom.TenantWorkflowDurationBuckets.WithLabelValues(tenant, run.WorkflowName(), string(lifecycleStatus[e.row.Kind])).Observe(float64(e.at.Sub(start).Milliseconds()))
	}
}
