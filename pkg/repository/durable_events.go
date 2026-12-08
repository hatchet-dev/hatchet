package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/trace"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type TaskExternalIdNodeIdBranchId struct {
	TaskExternalId uuid.UUID `validate:"required"`
	NodeId         int64     `validate:"required"`
	BranchId       int64     `validate:"required"`
}

// TaskInsertedAtRange is the inclusive inserted_at span of a set of tasks. An
// invalid Min or Max means the set is empty.
type TaskInsertedAtRange struct {
	Min pgtype.Timestamptz
	Max pgtype.Timestamptz
}

// Extend widens the range to include insertedAt.
func (r *TaskInsertedAtRange) Extend(insertedAt pgtype.Timestamptz) {
	if !insertedAt.Valid {
		return
	}

	if !r.Min.Valid || insertedAt.Time.Before(r.Min.Time) {
		r.Min = insertedAt
	}

	if !r.Max.Valid || insertedAt.Time.After(r.Max.Time) {
		r.Max = insertedAt
	}
}

type SatisfiedEventWithPayload struct {
	Result                []byte
	SatisfiedOrder        *int64
	ChildTaskIsFailure    bool
	ChildTaskErrorMessage *string
	BranchID              int64
	NodeID                int64
	InvocationCount       int32
	TaskExternalId        uuid.UUID
}

type BaseIngestEventOpts struct {
	Task            *sqlcv1.FlattenExternalIdsRow `validate:"required"`
	Kind            enums.V1DurableEventLogKind   `validate:"required"`
	InvocationCount int32
	TenantId        uuid.UUID `validate:"required"`
}

type IngestMemoOpts struct {
	Payload []byte
	MemoKey []byte
}

type IngestTriggerRunsOpts struct {
	TriggerOpts []*WorkflowNameTriggerOpts `validate:"required,min=1"`
}

type IngestWaitForOpts struct {
	WaitForConditions []CreateExternalSignalConditionOpt
	// Label is an optional human-readable message to display for this wait (e.g. "Waiting for payment confirmation").
	Label *string
}

type IngestDurableTaskEventOpts struct {
	*BaseIngestEventOpts
	Memo        *IngestMemoOpts
	TriggerRuns *IngestTriggerRunsOpts
	WaitFor     *IngestWaitForOpts
}

type IngestMemoResult struct {
	ResultPayload   []byte
	NodeId          int64
	BranchId        int64
	InvocationCount int32
	IsSatisfied     bool
	AlreadyExisted  bool
}

type IngestTriggerRunsEntry struct {
	ResultPayload         []byte
	SatisfiedOrder        *int64
	ChildTaskIsFailure    bool
	ChildTaskErrorMessage *string
	NodeId                int64
	BranchId              int64
	WorkflowRunExternalId uuid.UUID
	IsSatisfied           bool
	AlreadyExisted        bool

	ChildNeedsReplay bool

	// ReExecuted is true when the entry lives on the log's current branch, meaning the child ran
	// (or is running) as part of the current replay rather than being a cached result carried
	// over from an earlier branch. Children of such a step must re-run on replay too.
	ReExecuted bool
}

type IngestTriggerRunsResult struct {
	Entries         []*IngestTriggerRunsEntry
	PendingTriggers []PendingDurableRunTrigger
	InvocationCount int32
}

type IngestWaitForResult struct {
	ResultPayload   []byte
	SatisfiedOrder  *int64
	NodeId          int64
	BranchId        int64
	InvocationCount int32
	IsSatisfied     bool
	AlreadyExisted  bool
}

type IngestDurableTaskEventResult struct {
	MemoResult        *IngestMemoResult
	TriggerRunsResult *IngestTriggerRunsResult
	WaitForResult     *IngestWaitForResult
	Kind              enums.V1DurableEventLogKind
}

type HandleBranchResult struct {
	EventLogFile *sqlcv1.V1DurableEventLogFile
	NodeId       int64
	BranchId     int64
	// no branch was created, and the caller must not enqueue a replay of the task
	TaskCannotBeReplayed bool
}

type IncrementDurableTaskInvocationCountsOpts struct {
	TaskInsertedAt pgtype.Timestamptz
	TaskId         int64
	TenantId       uuid.UUID
}

type CompleteMemoEntryOpts struct {
	MemoKey         []byte
	Payload         []byte
	BranchId        int64
	NodeId          int64
	InvocationCount int32
	TenantId        uuid.UUID
	TaskExternalId  uuid.UUID
}

type NodeIdBranchIdTuple struct {
	NodeId   int64
	BranchId int64
}

type TriggerPendingRunEntriesOpt struct {
	Task        *sqlcv1.FlattenExternalIdsRow
	PendingRuns []PendingDurableRunTrigger
}

type DurableEventsRepository interface {
	IngestDurableTaskEvent(ctx context.Context, opts IngestDurableTaskEventOpts) (*IngestDurableTaskEventResult, error)
	HandleBranch(ctx context.Context, tenantId uuid.UUID, nodeId, branchId int64, task *sqlcv1.FlattenExternalIdsRow) (*HandleBranchResult, error)
	HandleBranchForDAGReplay(ctx context.Context, tenantId uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, forcedChildExternalIds []uuid.UUID) (*HandleBranchResult, error)
	TriggerPendingRunEntries(ctx context.Context, tenantId uuid.UUID, tasks []TriggerPendingRunEntriesOpt) ([]*V1TaskWithPayload, []*DAGWithData, []CELEvaluationFailure, error)

	// GetSatisfiedDurableEvents returns the satisfied entries among events.
	// taskInsertedAtRange must cover the inserted_at of every task referenced by
	// events so the query can prune durable log partitions.
	GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, events []TaskExternalIdNodeIdBranchId, taskInsertedAtRange TaskInsertedAtRange) ([]*SatisfiedEventWithPayload, error)
	GetDurableTaskInvocationCounts(ctx context.Context, tenantId uuid.UUID, tasks []IdInsertedAt) (map[IdInsertedAt]*int32, error)
	CompleteMemoEntry(ctx context.Context, opts CompleteMemoEntryOpts) error
	ListDurableEventLog(ctx context.Context, tenantId uuid.UUID, taskInsertedAt pgtype.Timestamptz, taskId, limit, offset int64) ([]*sqlcv1.ListDurableEventLogForTaskRow, error)

	// ListDurableEventLogStages returns one branch of the log collapsed into stages. branchId
	// defaults to the latest branch.
	ListDurableEventLogStages(ctx context.Context, opts ListDurableEventLogStagesOpts) (*DurableEventLogStages, error)
}

type durableEventsRepository struct {
	*sharedRepository

	ingestBuffer *durableEventIngestBuffer
}

// DurableEventBufferOpts configures the buffer we use to batch IngestDurableTaskEvent writes.
// If we haven't flushed in the last FlushInterval, we flush right away so requests don't sit
// around waiting when there isn't much traffic. Otherwise, we wait until the interval is up
// so we can write a batch of up to MaxBatchSize requests in one transaction.
// MaxConcurrentFlushes limits how many flushes can run at the same time.
type DurableEventBufferOpts struct {
	FlushInterval        time.Duration
	MaxBatchSize         int
	MaxConcurrentFlushes int
}

func newDurableEventsRepository(shared *sharedRepository, opts DurableEventBufferOpts) (*durableEventsRepository, func()) {
	r := &durableEventsRepository{
		sharedRepository: shared,
	}

	ingestBufferCtx, stopIngestBuffer := context.WithCancel(context.Background())

	r.ingestBuffer = newDurableEventIngestBuffer(ingestBufferCtx, r.appendDurableEventLogBatch, opts.FlushInterval, opts.MaxBatchSize, opts.MaxConcurrentFlushes)

	return r, stopIngestBuffer
}

type durableTaskId int64

type appendDurableEventLogResult struct {
	logEntries                   []*EventLogEntryWithResultPayload
	childExternalIdToTriggerOpts map[uuid.UUID]*WorkflowNameTriggerOpts
	latestBranchId               int64
}

type durableEventIngestResponse struct {
	result           *appendDurableEventLogResult
	err              error
	flushSpanContext trace.SpanContext
}

type durableEventIngestRequest struct {
	// ctx is the submitting caller's context, held only so the flush span can link back to the
	// request's trace — the flush itself intentionally does not run under it
	ctx        context.Context
	taskId     durableTaskId
	opts       IngestDurableTaskEventOpts
	responseCh chan durableEventIngestResponse
}

type durableEventIngestBuffer struct {
	pendingRequests *msgqueue.BatchBuffer[*durableEventIngestRequest]
	flushSemaphore  chan struct{}
	ingest          func(ctx context.Context, batch map[durableTaskId]IngestDurableTaskEventOpts) (map[durableTaskId]*appendDurableEventLogResult, map[durableTaskId]error, error)
}

func newDurableEventIngestBuffer(
	ctx context.Context,
	ingest func(ctx context.Context, batch map[durableTaskId]IngestDurableTaskEventOpts) (map[durableTaskId]*appendDurableEventLogResult, map[durableTaskId]error, error),
	flushInterval time.Duration,
	maxBatchSize int,
	maxConcurrentFlushes int,
) *durableEventIngestBuffer {
	b := &durableEventIngestBuffer{
		flushSemaphore: make(chan struct{}, maxConcurrentFlushes),
		ingest:         ingest,
	}

	b.pendingRequests = msgqueue.NewBatchBuffer(ctx, flushInterval, maxBatchSize, func(requests []*durableEventIngestRequest) {
		// the batch buffer only starts the next batch once this function returns, so the flush runs
		// in its own goroutine to let up to maxConcurrentFlushes batches be written at the same time
		go b.flush(requests, "buffer_flush")
	})

	return b
}

func (b *durableEventIngestBuffer) submit(ctx context.Context, taskId durableTaskId, opts IngestDurableTaskEventOpts) (*appendDurableEventLogResult, error) {
	ctx, span := telemetry.NewSpan(ctx, "wait-for-durable-event-ingest-flush")
	defer span.End()

	request := &durableEventIngestRequest{
		ctx:        ctx,
		taskId:     taskId,
		opts:       opts,
		responseCh: make(chan durableEventIngestResponse, 1),
	}

	if err := b.pendingRequests.Enqueue(request); err != nil {
		return nil, err
	}

	select {
	case response := <-request.responseCh:
		if response.flushSpanContext.IsValid() {
			telemetry.WithAttributes(span,
				telemetry.AttributeKV{Key: "flush_trace_id", Value: response.flushSpanContext.TraceID().String()},
				telemetry.AttributeKV{Key: "flush_span_id", Value: response.flushSpanContext.SpanID().String()},
			)
		}

		return response.result, response.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *durableEventIngestBuffer) flush(requests []*durableEventIngestRequest, trigger string) {
	batch := make(map[durableTaskId]IngestDurableTaskEventOpts, len(requests))
	requestByTaskId := make(map[durableTaskId]*durableEventIngestRequest, len(requests))

	// concurrent requests for the same task (parallel durable operations in user code, or a stale
	// invocation racing a replay) used to be serialized by the log file row lock, with each
	// transaction reading the latest_node_id the previous one committed. A batch takes that lock
	// once and reads the log file once, so same-task duplicates would plan colliding node ids from
	// the same snapshot — instead they wait for a follow-up flush, which starts after this batch's
	// ingest completes and therefore sees its committed state
	var deferredRequests []*durableEventIngestRequest

	for _, request := range requests {
		if _, exists := batch[request.taskId]; exists {
			deferredRequests = append(deferredRequests, request)
			continue
		}

		batch[request.taskId] = request.opts
		requestByTaskId[request.taskId] = request
	}

	links := make([]trace.Link, 0, len(requestByTaskId))
	for _, request := range requestByTaskId {
		if requestSpanContext := trace.SpanContextFromContext(request.ctx); requestSpanContext.IsValid() {
			links = append(links, trace.Link{SpanContext: requestSpanContext})
		}
	}

	// the flush serves many request contexts at once, so it runs as its own root trace, linked to
	// each waiting request's span (and each request's wait span records this trace's id)
	ctx, span := telemetry.NewSpanWithLinks(context.Background(), "durable-event-ingest-flush", links)
	defer span.End()

	semaphoreWaitStart := time.Now()
	b.flushSemaphore <- struct{}{}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "batch_size", Value: len(batch)},
		telemetry.AttributeKV{Key: "deferred_count", Value: len(deferredRequests)},
		telemetry.AttributeKV{Key: "semaphore_wait_ms", Value: time.Since(semaphoreWaitStart).Milliseconds()},
		telemetry.AttributeKV{Key: "trigger", Value: trigger},
	)

	results, taskErrors, err := b.ingest(ctx, batch)
	<-b.flushSemaphore

	// a batch-wide error can't be attributed to a single task, so retry each request as its own
	// single-request batch: a poison request then only fails its own caller instead of every
	// sibling that happened to share the flush window
	if err != nil && len(batch) > 1 {
		for _, request := range requestByTaskId {
			go b.flush([]*durableEventIngestRequest{request}, "error_split_retry")
		}

		if len(deferredRequests) > 0 {
			go b.flush(deferredRequests, "deferred")
		}

		return
	}

	flushSpanContext := span.SpanContext()

	for taskId, request := range requestByTaskId {
		if err != nil {
			request.responseCh <- durableEventIngestResponse{err: err, flushSpanContext: flushSpanContext}
			continue
		}

		if taskErr, ok := taskErrors[taskId]; ok {
			request.responseCh <- durableEventIngestResponse{err: taskErr, flushSpanContext: flushSpanContext}
			continue
		}

		request.responseCh <- durableEventIngestResponse{result: results[taskId], flushSpanContext: flushSpanContext}
	}

	if len(deferredRequests) > 0 {
		go b.flush(deferredRequests, "deferred")
	}
}

type NonDeterminismDetail struct {
	Expected        string
	Received        string
	InputDifference *string
}

type NonDeterminismError struct {
	Detail                               *NonDeterminismDetail
	ExistingEntryInsertedAt              pgtype.Timestamptz
	ExpectedKind                         enums.V1DurableEventLogKind
	ActualKind                           enums.V1DurableEventLogKind
	ExpectedIdempotencyKey               []byte
	ActualIdempotencyKey                 []byte
	NodeId                               int64
	BranchId                             int64
	ExistingEntryId                      int64
	TaskExternalId                       uuid.UUID
	ExistingEntryTenantId                uuid.UUID
	ExistingEntryExternalId              uuid.UUID
	ExistingEntryResultPayloadExternalId uuid.UUID
	ReceivedChildExternalId              uuid.UUID
}

func (m *NonDeterminismError) Error() string {
	msg := fmt.Sprintf("non-determinism error in task %s at node %d:%d", m.TaskExternalId, m.NodeId, m.BranchId)

	if m.Detail != nil {
		msg += "\n  expected: " + m.Detail.Expected + "\n  received: " + m.Detail.Received

		if m.Detail.InputDifference != nil && *m.Detail.InputDifference != "" {
			msg += "\n  " + *m.Detail.InputDifference
		}
	}

	return msg
}

type StaleInvocationError struct {
	TaskExternalId          uuid.UUID
	ExpectedInvocationCount int32
	ActualInvocationCount   int32
}

func (e *StaleInvocationError) Error() string {
	return fmt.Sprintf("invocation count mismatch for task %s: server has %d, worker sent %d", e.TaskExternalId.String(), e.ExpectedInvocationCount, e.ActualInvocationCount)
}

type DurableWaitConditionKind string

const (
	DurableWaitConditionKindSleep         DurableWaitConditionKind = "SLEEP"
	DurableWaitConditionKindUserEvent     DurableWaitConditionKind = "USER_EVENT"
	DurableWaitConditionKindChildWorkflow DurableWaitConditionKind = "CHILD_WORKFLOW"
)

type DurableWaitCondition struct {
	Kind            DurableWaitConditionKind `json:"kind"`
	SleepDurationMs *int64                   `json:"sleepDurationMs,omitempty"`
	EventKey        *string                  `json:"eventKey,omitempty"`
	WorkflowName    *string                  `json:"workflowName,omitempty"`
	// Joins against satisfied_keys.
	ReadableDataKey string `json:"readableDataKey,omitempty"`
}

type DurableWaitOrGroup struct {
	Conditions []DurableWaitCondition `json:"conditions"`
}

type WaitData struct {
	Conditions []DurableWaitCondition `json:"conditions,omitempty"`
	OrGroups   []DurableWaitOrGroup   `json:"orGroups,omitempty"`
}

func parseDurationMs(s *string) *int64 {
	if s == nil {
		return nil
	}

	d, err := time.ParseDuration(*s)
	if err != nil {
		return nil
	}

	ms := d.Milliseconds()
	return &ms
}

func describeCondition(c DurableWaitCondition) string {
	switch c.Kind {
	case DurableWaitConditionKindSleep:
		if c.SleepDurationMs != nil {
			sleepDuration := time.Duration(*c.SleepDurationMs) * time.Millisecond
			return "sleep(" + sleepDuration.String() + ")"
		}
		return "sleep"
	case DurableWaitConditionKindUserEvent:
		if c.EventKey != nil {
			return "event(" + *c.EventKey + ")"
		}
		return "event"
	case DurableWaitConditionKindChildWorkflow:
		if c.WorkflowName != nil {
			return "run(" + *c.WorkflowName + ")"
		}
		return "run"
	default:
		return string(c.Kind)
	}
}

func describeOrGroup(group DurableWaitOrGroup) string {
	if len(group.Conditions) == 0 {
		return "waiting"
	}

	parts := make([]string, 0, len(group.Conditions))
	for _, c := range group.Conditions {
		parts = append(parts, describeCondition(c))
	}

	if len(parts) == 1 {
		return parts[0]
	}

	return "any of: " + strings.Join(parts, ", ")
}

func (w *WaitData) ToReadableMessage() string {
	if w == nil || (len(w.Conditions) == 0 && len(w.OrGroups) == 0) {
		return "waiting"
	}

	parts := make([]string, 0, len(w.Conditions)+len(w.OrGroups))

	for _, c := range w.Conditions {
		parts = append(parts, describeCondition(c))
	}

	for _, group := range w.OrGroups {
		parts = append(parts, describeOrGroup(group))
	}

	if len(parts) == 1 {
		return parts[0]
	}

	return strings.Join(parts, " and ")
}

func waitDataFromWaitForConditions(conditions []CreateExternalSignalConditionOpt) *WaitData {
	if len(conditions) == 0 {
		return nil
	}

	groupOrder := make([]uuid.UUID, 0, len(conditions))
	seen := make(map[uuid.UUID]struct{}, len(conditions))
	groups := make(map[uuid.UUID][]DurableWaitCondition, len(conditions))

	for _, c := range conditions {
		if _, exists := seen[c.OrGroupId]; !exists {
			groupOrder = append(groupOrder, c.OrGroupId)
			seen[c.OrGroupId] = struct{}{}
		}

		var cond DurableWaitCondition
		switch c.Kind {
		case CreateExternalSignalConditionKindSLEEP:
			cond = DurableWaitCondition{Kind: DurableWaitConditionKindSleep, SleepDurationMs: parseDurationMs(c.SleepFor), ReadableDataKey: c.ReadableDataKey}
		case CreateExternalSignalConditionKindUSEREVENT:
			cond = DurableWaitCondition{Kind: DurableWaitConditionKindUserEvent, EventKey: c.UserEventKey, ReadableDataKey: c.ReadableDataKey}
		default:
			continue
		}

		groups[c.OrGroupId] = append(groups[c.OrGroupId], cond)
	}

	var standalone []DurableWaitCondition
	var orGroups []DurableWaitOrGroup

	for _, id := range groupOrder {
		g := groups[id]
		if len(g) == 1 {
			standalone = append(standalone, g[0])
		} else if len(g) > 1 {
			orGroups = append(orGroups, DurableWaitOrGroup{Conditions: g})
		}
	}

	return &WaitData{Conditions: standalone, OrGroups: orGroups}
}

func waitDataFromTriggerOpt(triggerOpt *WorkflowNameTriggerOpts) *WaitData {
	if triggerOpt == nil {
		return nil
	}

	name := triggerOpt.WorkflowName
	return &WaitData{
		Conditions: []DurableWaitCondition{{Kind: DurableWaitConditionKindChildWorkflow, WorkflowName: &name}},
	}
}

func marshalWaitData(wd *WaitData) string {
	if wd == nil {
		return ""
	}

	b, err := json.Marshal(wd)
	if err != nil {
		return ""
	}

	return string(b)
}

func (opts IngestDurableTaskEventOpts) formatCall() string {
	switch opts.Kind {
	case enums.V1DurableEventLogKindRUN:
		if opts.TriggerRuns != nil {
			names := make([]string, 0, len(opts.TriggerRuns.TriggerOpts))
			for _, t := range opts.TriggerRuns.TriggerOpts {
				names = append(names, t.WorkflowName)
			}
			return "run(" + strings.Join(names, ", ") + ")"
		}
	case enums.V1DurableEventLogKindWAITFOR:
		if opts.WaitFor != nil {
			wd := waitDataFromWaitForConditions(opts.WaitFor.WaitForConditions)
			if wd != nil {
				return wd.ToReadableMessage()
			}
		}
	case enums.V1DurableEventLogKindMEMO:
		return "memo"
	}

	return string(opts.Kind)
}

func formatStoredPayload(kind enums.V1DurableEventLogKind, payload []byte) string {
	if len(payload) == 0 {
		return string(kind)
	}

	switch kind {
	case enums.V1DurableEventLogKindRUN:
		var triggerOpts WorkflowNameTriggerOpts

		if err := json.Unmarshal(payload, &triggerOpts); err != nil {
			return string(kind)
		}

		if triggerOpts.WorkflowName != "" {
			return "run(" + triggerOpts.WorkflowName + ")"
		}
	case enums.V1DurableEventLogKindWAITFOR:
		var conditions []CreateExternalSignalConditionOpt

		if err := json.Unmarshal(payload, &conditions); err != nil {
			return string(kind)
		}

		if len(conditions) > 0 {
			wd := waitDataFromWaitForConditions(conditions)
			if wd != nil {
				return wd.ToReadableMessage()
			}
		}
	case enums.V1DurableEventLogKindMEMO:
		return "memo"
	}

	return string(kind)
}

func nonDeterminismDetail(opts IngestDurableTaskEventOpts, expectedKind enums.V1DurableEventLogKind, existingPayload []byte) *NonDeterminismDetail {
	return &NonDeterminismDetail{
		Expected: formatStoredPayload(expectedKind, existingPayload),
		Received: opts.formatCall(),
	}
}

type GetOrCreateLogEntryOpt struct {
	Kind                enums.V1DurableEventLogKind
	IdempotencyKey      []byte
	InputPayload        []byte
	ResultPayload       []byte
	NodeId              int64
	BranchId            int64
	IsSatisfied         bool
	UserMessage         *string
	WaitData            string // JSON-encoded WaitData, empty string means no wait data
	IsDagStepTrigger    bool
	ChildTaskExternalId uuid.UUID
	ShouldSkip          bool
	// IsTriggered creates the entry with triggered_at already set: the child's task rows exist
	// (an in-place replay), so there is no run left for the trigger path to spawn.
	IsTriggered bool
	TriggerOpts *WorkflowNameTriggerOpts
}

func (o GetOrCreateLogEntryOpt) idempotencyKeyMatches(existing *sqlcv1.BulkGetDurableEventLogEntriesRow) bool {
	if o.IsDagStepTrigger || bytes.Equal(o.IdempotencyKey, existing.IdempotencyKey) {
		return true
	}

	return len(existing.IdempotencyKeyIgnoringInputKeyOrder) > 0 &&
		bytes.Equal(o.idempotencyKeyIgnoringInputKeyOrder(), existing.IdempotencyKeyIgnoringInputKeyOrder)
}

// Postgres jsonb reorders object keys, so a child result passed into a later child's input
// changes IdempotencyKey on replay even though the input is the same.
func (o GetOrCreateLogEntryOpt) idempotencyKeyIgnoringInputKeyOrder() []byte {
	if o.TriggerOpts == nil || o.TriggerOpts.TriggerTaskData == nil || o.IsDagStepTrigger {
		return nil
	}

	decoder := json.NewDecoder(bytes.NewReader(o.TriggerOpts.Data))
	decoder.UseNumber()

	var input any
	if err := decoder.Decode(&input); err != nil {
		return nil
	}

	inputWithSortedKeys, err := json.Marshal(input)
	if err != nil {
		return nil
	}

	taskData := *o.TriggerOpts.TriggerTaskData
	taskData.Data = inputWithSortedKeys

	triggerOpts := *o.TriggerOpts
	triggerOpts.TriggerTaskData = &taskData

	key, _ := createIdempotencyKey(o.Kind, &triggerOpts, nil)

	return key
}

type GetOrCreateLogEntryOpts struct {
	DurableTaskInsertedAt pgtype.Timestamptz
	Entries               []GetOrCreateLogEntryOpt
	DurableTaskId         int64
	TenantId              uuid.UUID
	DurableTaskExternalId uuid.UUID
}

type EventLogEntryWithResultPayload struct {
	Entry          *sqlcv1.BulkGetDurableEventLogEntriesRow
	ResultPayload  []byte
	AlreadyExisted bool
}

func (r *durableEventsRepository) GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, events []TaskExternalIdNodeIdBranchId, taskInsertedAtRange TaskInsertedAtRange) ([]*SatisfiedEventWithPayload, error) {
	// An empty range means no task in events resolved, so there is nothing to
	// look up.
	if len(events) == 0 || !taskInsertedAtRange.Min.Valid || !taskInsertedAtRange.Max.Valid {
		return nil, nil
	}

	db := r.pool.ForTenant(tenantId)

	taskExternalIds := make([]uuid.UUID, len(events))
	nodeIds := make([]int64, len(events))
	branchIds := make([]int64, len(events))
	isSatisfieds := make([]bool, len(events))

	for i, e := range events {
		if err := r.v.Validate(e); err != nil {
			return nil, fmt.Errorf("invalid event at index %d: %w", i, err)
		}

		taskExternalIds[i] = e.TaskExternalId
		nodeIds[i] = e.NodeId
		branchIds[i] = e.BranchId
		isSatisfieds[i] = true
	}

	rows, err := r.queries.ListSatisfiedEntries(ctx, db, sqlcv1.ListSatisfiedEntriesParams{
		Taskexternalids:   taskExternalIds,
		Nodeids:           nodeIds,
		Branchids:         branchIds,
		Tenantid:          tenantId,
		Mintaskinsertedat: taskInsertedAtRange.Min,
		Maxtaskinsertedat: taskInsertedAtRange.Max,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list satisfied entries: %w", err)
	}

	retrievePayloadOpts := make([]PayloadRef[DurableEventLogEntryResultDataShape], len(rows))

	for i, row := range rows {
		retrievePayloadOpts[i] = PayloadRef[DurableEventLogEntryResultDataShape]{
			Id:         row.ID,
			InsertedAt: row.InsertedAt,
			TenantId:   tenantId,
			ExternalId: row.ResultPayloadExternalID,
		}
	}

	payloads, err := r.payloadStore.DurableEventLogEntryResultData().Retrieve(ctx, db, retrievePayloadOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve payloads for satisfied callbacks: %w", err)
	}

	result := make([]*SatisfiedEventWithPayload, 0, len(rows))

	for _, row := range rows {
		retrieveOpt := PayloadRef[DurableEventLogEntryResultDataShape]{
			Id:         row.ID,
			InsertedAt: row.InsertedAt,
			TenantId:   tenantId,
			ExternalId: row.ResultPayloadExternalID,
		}

		payload := payloads[retrieveOpt].BytesOrEmptyJSONObject()

		var childTaskErrorMessage *string
		if row.ChildTaskErrorMessage.Valid {
			childTaskErrorMessage = &row.ChildTaskErrorMessage.String
		}

		result = append(result, &SatisfiedEventWithPayload{
			TaskExternalId:        row.TaskExternalID,
			NodeID:                row.NodeID,
			BranchID:              row.BranchID,
			InvocationCount:       row.InvocationCount,
			Result:                payload,
			SatisfiedOrder:        satisfiedOrderPtr(row.SatisfiedOrder),
			ChildTaskIsFailure:    row.ChildTaskIsFailure,
			ChildTaskErrorMessage: childTaskErrorMessage,
		})
	}

	return result, nil
}

func getDurableTaskSignalKey(taskExternalId uuid.UUID, nodeId int64) string {
	return fmt.Sprintf("durable:%s:%d", taskExternalId.String(), nodeId)
}

func satisfiedOrderPtr(v pgtype.Int8) *int64 {
	if !v.Valid {
		return nil
	}
	order := v.Int64
	return &order
}

func createIdempotencyKey(kind enums.V1DurableEventLogKind, triggerOpts *WorkflowNameTriggerOpts, waitForConditions []CreateExternalSignalConditionOpt) ([]byte, error) {
	// note: can't use additional metadata here because it's not stable, since we store trace information in it w/ the otel instrumentors
	dataToHash := []byte(kind)

	if triggerOpts != nil {
		dataToHash = append(dataToHash, triggerOpts.Data...)
		dataToHash = append(dataToHash, []byte(triggerOpts.WorkflowName)...)

		if triggerOpts.IsDagStepTrigger {
			if triggerOpts.TargetActionId != nil {
				dataToHash = append(dataToHash, []byte(*triggerOpts.TargetActionId)...)
			}

			if triggerOpts.ChildIndex != nil {
				dataToHash = append(dataToHash, []byte(strconv.FormatInt(*triggerOpts.ChildIndex, 10))...)
			}
		}
	}

	if waitForConditions != nil {
		sort.Slice(waitForConditions, func(i, j int) bool {
			condI := waitForConditions[i]
			condJ := waitForConditions[j]

			if condI.Expression != condJ.Expression {
				return condI.Expression < condJ.Expression
			}

			if condI.ReadableDataKey != condJ.ReadableDataKey {
				return condI.ReadableDataKey < condJ.ReadableDataKey
			}

			if condI.Kind != condJ.Kind {
				return condI.Kind < condJ.Kind
			}

			if condI.SleepFor != nil && condJ.SleepFor != nil {
				if *condI.SleepFor != *condJ.SleepFor {
					return *condI.SleepFor < *condJ.SleepFor
				}
			}

			if condI.UserEventKey != nil && condJ.UserEventKey != nil {
				if *condI.UserEventKey != *condJ.UserEventKey {
					return *condI.UserEventKey < *condJ.UserEventKey
				}
			}

			return false
		})

		for _, cond := range waitForConditions {
			toHash := cond.Expression + cond.ReadableDataKey + string(cond.Kind)

			if cond.SleepFor != nil {
				toHash += *cond.SleepFor
			}

			if cond.UserEventKey != nil {
				toHash += *cond.UserEventKey
			}

			dataToHash = append(dataToHash, []byte(toHash)...)
		}
	}

	h := sha256.New()
	h.Write(dataToHash)
	hashBytes := h.Sum(nil)
	idempotencyKey := make([]byte, hex.EncodedLen(len(hashBytes)))
	hex.Encode(idempotencyKey, hashBytes)

	return idempotencyKey, nil
}

func (r *sharedRepository) incrementDurableTaskInvocationCounts(ctx context.Context, tx sqlcv1.DBTX, opts []IncrementDurableTaskInvocationCountsOpts) (map[IncrementDurableTaskInvocationCountsOpts]*int32, error) {
	taskIds := make([]int64, len(opts))
	taskInsertedAts := make([]pgtype.Timestamptz, len(opts))
	tenantIds := make([]uuid.UUID, len(opts))

	for i, opt := range opts {
		taskIds[i] = opt.TaskId
		taskInsertedAts[i] = opt.TaskInsertedAt
		tenantIds[i] = opt.TenantId
	}

	logFiles, err := r.queries.IncrementLogFileInvocationCounts(ctx, tx, sqlcv1.IncrementLogFileInvocationCountsParams{
		Durabletaskids:         taskIds,
		Durabletaskinsertedats: taskInsertedAts,
		Tenantids:              tenantIds,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to increment invocation counts: %w", err)
	}

	result := make(map[IncrementDurableTaskInvocationCountsOpts]*int32, len(opts))

	for _, logFile := range logFiles {
		opt := IncrementDurableTaskInvocationCountsOpts{
			TenantId:       logFile.TenantID,
			TaskId:         logFile.DurableTaskID,
			TaskInsertedAt: logFile.DurableTaskInsertedAt,
		}

		result[opt] = &logFile.LatestInvocationCount
	}

	return result, nil
}

func (r *durableEventsRepository) getAndLockLogFile(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, durableTaskId int64, durableTaskInsertedAt pgtype.Timestamptz) (*sqlcv1.V1DurableEventLogFile, map[int64]*sqlcv1.V1DurableEventLogBranchPoint, error) {
	ctx, span := telemetry.NewSpan(ctx, "get-and-lock-durable-event-log-file")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: tenantId},
		telemetry.AttributeKV{Key: "durable_task_id", Value: durableTaskId},
	)

	rows, err := r.queries.GetAndLockLogFilesWithBranchPoints(ctx, tx, sqlcv1.GetAndLockLogFilesWithBranchPointsParams{
		Durabletaskids:           []int64{durableTaskId},
		Durabletaskinsertedats:   []pgtype.Timestamptz{durableTaskInsertedAt},
		Tenantids:                []uuid.UUID{tenantId},
		Mindurabletaskinsertedat: durableTaskInsertedAt,
		Maxdurabletaskinsertedat: durableTaskInsertedAt,
	})

	if err != nil {
		return nil, nil, err
	}

	if len(rows) == 0 {
		return nil, nil, pgx.ErrNoRows
	}

	logFile := rows[0].V1DurableEventLogFile

	nextBranchIdToBranchPoint := make(map[int64]*sqlcv1.V1DurableEventLogBranchPoint, len(rows))

	for _, row := range rows {
		logFile := row.V1DurableEventLogFile

		if !row.NextBranchID.Valid {
			continue
		}

		nextBranchIdToBranchPoint[row.NextBranchID.Int64] = &sqlcv1.V1DurableEventLogBranchPoint{
			TenantID:               logFile.TenantID,
			ID:                     row.ID.Int64,
			InsertedAt:             row.InsertedAt,
			DurableTaskID:          logFile.DurableTaskID,
			DurableTaskInsertedAt:  logFile.DurableTaskInsertedAt,
			FirstNodeIDInNewBranch: row.FirstNodeIDInNewBranch.Int64,
			ParentBranchID:         row.ParentBranchID.Int64,
			NextBranchID:           row.NextBranchID.Int64,
		}
	}

	return &logFile, nextBranchIdToBranchPoint, nil
}

type BranchIdFromNodeIdTuple struct {
	BranchId   int64
	FromNodeId int64
}

func resolveBranchForNode(nodeId, currentBranchId int64, nextBranchIdToBranchPoint map[int64]*sqlcv1.V1DurableEventLogBranchPoint) int64 {
	tree := make([]BranchIdFromNodeIdTuple, 0)

	currBranchId := currentBranchId
	for {
		branchPoint, found := nextBranchIdToBranchPoint[currBranchId]

		if !found {
			tree = append(tree, BranchIdFromNodeIdTuple{currBranchId, 0})
			break
		}

		tree = append(tree, BranchIdFromNodeIdTuple{currBranchId, branchPoint.FirstNodeIDInNewBranch})
		currBranchId = branchPoint.ParentBranchID
	}

	sort.Slice(tree, func(i, j int) bool {
		if tree[i].FromNodeId != tree[j].FromNodeId {
			return tree[i].FromNodeId < tree[j].FromNodeId
		}
		return tree[i].BranchId < tree[j].BranchId
	})

	i := sort.Search(len(tree), func(i int) bool { return tree[i].FromNodeId > nodeId })
	return tree[i-1].BranchId
}

type taskNodeBranchKey struct {
	taskId   durableTaskId
	nodeId   int64
	branchId int64
}

type taskLogEntryState struct {
	taskId             durableTaskId
	opts               GetOrCreateLogEntryOpts
	skipOpts           []GetOrCreateLogEntryOpt
	nonSkipOpts        []GetOrCreateLogEntryOpt
	existedEntries     map[NodeIdBranchIdTuple]*sqlcv1.BulkGetDurableEventLogEntriesRow
	newEntryByKey      map[NodeIdBranchIdTuple]GetOrCreateLogEntryOpt
	createdEntryByKey  map[NodeIdBranchIdTuple]*sqlcv1.BulkCreateDurableEventLogEntriesRow
	skipEntryByChildId map[uuid.UUID]*sqlcv1.BulkGetDurableEventLogEntriesRow
}

func (r *durableEventsRepository) getOrCreateEventLogEntriesForTasks(
	ctx context.Context,
	tx sqlcv1.DBTX,
	batch []GetOrCreateLogEntryOpts,
	existingByKey map[taskNodeBranchKey]*sqlcv1.BulkGetDurableEventLogEntriesRow,
) (map[durableTaskId][]*EventLogEntryWithResultPayload, []StorePayloadOpts, map[durableTaskId]error, error) {
	ctx, span := telemetry.NewSpan(ctx, "get-or-create-durable-event-log-entries")
	defer span.End()

	entryCount := 0
	for _, opts := range batch {
		entryCount += len(opts.Entries)
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "task_count", Value: len(batch)},
		telemetry.AttributeKV{Key: "entry_count", Value: entryCount},
	)

	taskErrors := make(map[durableTaskId]error)
	resultsByTaskId := make(map[durableTaskId][]*EventLogEntryWithResultPayload, len(batch))

	states := make([]*taskLogEntryState, 0, len(batch))
	stateByTaskId := make(map[durableTaskId]*taskLogEntryState, len(batch))

	for _, opts := range batch {
		if len(opts.Entries) == 0 {
			continue
		}

		state := &taskLogEntryState{
			taskId:             durableTaskId(opts.DurableTaskId),
			opts:               opts,
			existedEntries:     make(map[NodeIdBranchIdTuple]*sqlcv1.BulkGetDurableEventLogEntriesRow),
			newEntryByKey:      make(map[NodeIdBranchIdTuple]GetOrCreateLogEntryOpt),
			createdEntryByKey:  make(map[NodeIdBranchIdTuple]*sqlcv1.BulkCreateDurableEventLogEntriesRow),
			skipEntryByChildId: make(map[uuid.UUID]*sqlcv1.BulkGetDurableEventLogEntriesRow),
		}

		for _, o := range opts.Entries {
			if o.ShouldSkip {
				state.skipOpts = append(state.skipOpts, o)
			} else {
				state.nonSkipOpts = append(state.nonSkipOpts, o)
			}
		}

		states = append(states, state)
		stateByTaskId[state.taskId] = state
	}

	survivingStates := make([]*taskLogEntryState, 0, len(states))

	for _, state := range states {
		var nonDeterminismErr error

		for _, o := range state.nonSkipOpts {
			key := NodeIdBranchIdTuple{o.NodeId, o.BranchId}
			e, found := existingByKey[taskNodeBranchKey{state.taskId, o.NodeId, o.BranchId}]
			if !found {
				state.newEntryByKey[key] = o
				continue
			}
			// a DAG step trigger skips the key check, so only the kind check stops it from taking
			// over another kind's entry
			if o.Kind != e.Kind || !o.idempotencyKeyMatches(e) {
				nonDeterminismErr = &NonDeterminismError{
					BranchId:                o.BranchId,
					NodeId:                  o.NodeId,
					TaskExternalId:          state.opts.DurableTaskExternalId,
					ExpectedIdempotencyKey:  e.IdempotencyKey,
					ActualIdempotencyKey:    o.IdempotencyKey,
					ExpectedKind:            e.Kind,
					ActualKind:              o.Kind,
					ExistingEntryId:         e.ID,
					ExistingEntryInsertedAt: e.InsertedAt,
					ExistingEntryTenantId:   e.TenantID,
					ReceivedChildExternalId: o.ChildTaskExternalId,
				}
				break
			}
			state.existedEntries[key] = e
		}

		if nonDeterminismErr != nil {
			taskErrors[state.taskId] = nonDeterminismErr
			continue
		}

		survivingStates = append(survivingStates, state)
	}

	createParams := sqlcv1.BulkCreateDurableEventLogEntriesParams{
		Tenantids:                            make([]uuid.UUID, 0),
		Externalids:                          make([]uuid.UUID, 0),
		Childtaskexternalids:                 make([]uuid.UUID, 0),
		Durabletaskids:                       make([]int64, 0),
		Durabletaskinsertedats:               make([]pgtype.Timestamptz, 0),
		Kinds:                                make([]string, 0),
		Nodeids:                              make([]int64, 0),
		Branchids:                            make([]int64, 0),
		Idempotencykeys:                      make([][]byte, 0),
		Idempotencykeysignoringinputkeyorder: make([][]byte, 0),
		Issatisfieds:                         make([]bool, 0),
		Istriggereds:                         make([]bool, 0),
		Usermessages:                         make([]string, 0),
		Waitdatas:                            make([]string, 0),
	}

	for _, state := range survivingStates {
		for _, entry := range state.newEntryByKey {
			createParams.Tenantids = append(createParams.Tenantids, state.opts.TenantId)
			createParams.Externalids = append(createParams.Externalids, uuid.New())
			createParams.Childtaskexternalids = append(createParams.Childtaskexternalids, entry.ChildTaskExternalId)
			createParams.Durabletaskids = append(createParams.Durabletaskids, state.opts.DurableTaskId)
			createParams.Durabletaskinsertedats = append(createParams.Durabletaskinsertedats, state.opts.DurableTaskInsertedAt)
			createParams.Kinds = append(createParams.Kinds, string(entry.Kind))
			createParams.Nodeids = append(createParams.Nodeids, entry.NodeId)
			createParams.Branchids = append(createParams.Branchids, entry.BranchId)
			createParams.Idempotencykeys = append(createParams.Idempotencykeys, entry.IdempotencyKey)
			createParams.Idempotencykeysignoringinputkeyorder = append(createParams.Idempotencykeysignoringinputkeyorder, entry.idempotencyKeyIgnoringInputKeyOrder())
			createParams.Issatisfieds = append(createParams.Issatisfieds, entry.IsSatisfied)
			createParams.Istriggereds = append(createParams.Istriggereds, entry.IsTriggered)

			if entry.UserMessage != nil {
				createParams.Usermessages = append(createParams.Usermessages, *entry.UserMessage)
			} else {
				createParams.Usermessages = append(createParams.Usermessages, "")
			}

			createParams.Waitdatas = append(createParams.Waitdatas, entry.WaitData)
		}
	}

	var pendingStorePayloadOpts []StorePayloadOpts

	if len(createParams.Nodeids) > 0 {
		durableTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(createParams.Durabletaskinsertedats)
		createParams.Mindurabletaskinsertedat = durableTaskInsertedAtBounds.Min
		createParams.Maxdurabletaskinsertedat = durableTaskInsertedAtBounds.Max

		createdRows, createErr := r.queries.BulkCreateDurableEventLogEntries(ctx, tx, createParams)
		if createErr != nil {
			return nil, nil, nil, fmt.Errorf("failed to bulk-create event log entries: %w", createErr)
		}

		for _, createdRow := range createdRows {
			state, ok := stateByTaskId[durableTaskId(createdRow.DurableTaskID)]
			if !ok {
				continue
			}

			key := NodeIdBranchIdTuple{createdRow.NodeID, createdRow.BranchID}
			state.createdEntryByKey[key] = createdRow

			opt, ok := state.newEntryByKey[key]
			if !ok {
				continue
			}
			if len(opt.InputPayload) > 0 {
				pendingStorePayloadOpts = append(pendingStorePayloadOpts, PayloadRef[DurableEventLogEntryDataShape]{
					Id:         createdRow.ID,
					InsertedAt: createdRow.InsertedAt,
					ExternalId: createdRow.ExternalID,
					TenantId:   state.opts.TenantId,
				}.StoreOpts(NewPayload[DurableEventLogEntryDataShape](opt.InputPayload)))
			}
			if len(opt.ResultPayload) > 0 {
				pendingStorePayloadOpts = append(pendingStorePayloadOpts, PayloadRef[DurableEventLogEntryResultDataShape]{
					Id:         createdRow.ID,
					InsertedAt: createdRow.InsertedAt,
					ExternalId: createdRow.ResultPayloadExternalID,
					TenantId:   state.opts.TenantId,
				}.StoreOpts(NewPayload[DurableEventLogEntryResultDataShape](opt.ResultPayload)))
			}
		}
	}

	for _, state := range survivingStates {
		if len(state.skipOpts) == 0 {
			continue
		}

		childTaskExternalIds := make([]uuid.UUID, 0, len(state.skipOpts))
		seenChildTaskExternalIds := make(map[uuid.UUID]struct{}, len(state.skipOpts))
		for _, o := range state.skipOpts {
			if o.ChildTaskExternalId == uuid.Nil {
				return nil, nil, nil, fmt.Errorf("skipped child entries must include a non-nil child task external id")
			}

			if _, ok := seenChildTaskExternalIds[o.ChildTaskExternalId]; ok {
				continue
			}

			seenChildTaskExternalIds[o.ChildTaskExternalId] = struct{}{}
			childTaskExternalIds = append(childTaskExternalIds, o.ChildTaskExternalId)
		}

		skipRows, err := r.queries.GetDurableEventLogEntriesByChildTaskExternalIds(ctx, tx, sqlcv1.GetDurableEventLogEntriesByChildTaskExternalIdsParams{
			Durabletaskid:         state.opts.DurableTaskId,
			Durabletaskinsertedat: state.opts.DurableTaskInsertedAt,
			Childtaskexternalids:  childTaskExternalIds,
		})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to get log entries by child task external ids: %w", err)
		}

		for _, row := range skipRows {
			if row.ChildTaskExternalID == nil {
				continue
			}
			// node ids restart every re-invocation, so a child's newest entry is on the highest branch
			if existing, ok := state.skipEntryByChildId[*row.ChildTaskExternalID]; ok && existing.BranchID >= row.BranchID {
				continue
			}

			converted := sqlcv1.BulkGetDurableEventLogEntriesRow(*row)
			state.skipEntryByChildId[*row.ChildTaskExternalID] = &converted
		}

		for _, o := range state.skipOpts {
			e, ok := state.skipEntryByChildId[o.ChildTaskExternalId]

			if !ok {
				return nil, nil, nil, fmt.Errorf("expected to find log entry for skipped child task external id %s", o.ChildTaskExternalId)
			}

			if len(o.IdempotencyKey) > 0 && !o.idempotencyKeyMatches(e) {
				return nil, nil, nil, &NonDeterminismError{
					BranchId:                e.BranchID,
					NodeId:                  e.NodeID,
					TaskExternalId:          state.opts.DurableTaskExternalId,
					ExpectedIdempotencyKey:  e.IdempotencyKey,
					ActualIdempotencyKey:    o.IdempotencyKey,
					ExpectedKind:            e.Kind,
					ActualKind:              o.Kind,
					ExistingEntryId:         e.ID,
					ExistingEntryInsertedAt: e.InsertedAt,
					ExistingEntryTenantId:   e.TenantID,
					ExistingEntryExternalId: e.ExternalID,
					ReceivedChildExternalId: o.ChildTaskExternalId,
				}
			}
		}
	}

	var retrieveOpts []PayloadRef[DurableEventLogEntryResultDataShape]

	for _, state := range survivingStates {
		for _, entry := range state.existedEntries {
			retrieveOpts = append(retrieveOpts, PayloadRef[DurableEventLogEntryResultDataShape]{
				Id:         entry.ID,
				InsertedAt: entry.InsertedAt,
				TenantId:   state.opts.TenantId,
				ExternalId: entry.ResultPayloadExternalID,
			})
		}

		for _, entry := range state.skipEntryByChildId {
			retrieveOpts = append(retrieveOpts, PayloadRef[DurableEventLogEntryResultDataShape]{
				Id:         entry.ID,
				InsertedAt: entry.InsertedAt,
				TenantId:   state.opts.TenantId,
				ExternalId: entry.ResultPayloadExternalID,
			})
		}
	}

	var existingPayloads map[PayloadRef[DurableEventLogEntryResultDataShape]]Payload[DurableEventLogEntryResultDataShape]
	if len(retrieveOpts) > 0 {
		var err error
		existingPayloads, err = r.payloadStore.DurableEventLogEntryResultData().Retrieve(ctx, tx, retrieveOpts...)
		if err != nil {
			existingPayloads = nil
		}
	}

	resultPayload := func(tenantId uuid.UUID, e *sqlcv1.BulkGetDurableEventLogEntriesRow) []byte {
		if existingPayloads == nil {
			return nil
		}

		payload := existingPayloads[PayloadRef[DurableEventLogEntryResultDataShape]{
			Id:         e.ID,
			InsertedAt: e.InsertedAt,
			TenantId:   tenantId,
			ExternalId: e.ResultPayloadExternalID,
		}]

		if !e.IsSatisfied {
			return payload.Bytes()
		}

		return payload.BytesOrEmptyJSONObject()
	}

	for _, state := range survivingStates {
		var results []*EventLogEntryWithResultPayload

		for _, o := range state.nonSkipOpts {
			key := NodeIdBranchIdTuple{o.NodeId, o.BranchId}
			if e, ok := state.existedEntries[key]; ok {
				results = append(results, &EventLogEntryWithResultPayload{
					Entry:          e,
					ResultPayload:  resultPayload(state.opts.TenantId, e),
					AlreadyExisted: true,
				})
			} else {
				created := state.createdEntryByKey[key]
				results = append(results, &EventLogEntryWithResultPayload{
					Entry: &sqlcv1.BulkGetDurableEventLogEntriesRow{
						TenantID:              created.TenantID,
						ExternalID:            created.ExternalID,
						ChildTaskExternalID:   created.ChildTaskExternalID,
						ID:                    created.ID,
						DurableTaskID:         created.DurableTaskID,
						DurableTaskInsertedAt: created.DurableTaskInsertedAt,
						Kind:                  created.Kind,
						NodeID:                created.NodeID,
						BranchID:              created.BranchID,
						IdempotencyKey:        created.IdempotencyKey,
						IsSatisfied:           created.IsSatisfied,
						SatisfiedOrder:        created.SatisfiedOrder,
						TriggeredAt:           created.TriggeredAt,
						InvocationCount:       created.InvocationCount,
					},
					ResultPayload:  o.ResultPayload,
					AlreadyExisted: false,
				})
			}
		}

		for _, o := range state.skipOpts {
			e := state.skipEntryByChildId[o.ChildTaskExternalId]
			results = append(results, &EventLogEntryWithResultPayload{
				Entry:          e,
				AlreadyExisted: true,
				ResultPayload:  resultPayload(state.opts.TenantId, e),
			})
		}

		slices.SortFunc(results, func(i, j *EventLogEntryWithResultPayload) int {
			if i.Entry.NodeID != j.Entry.NodeID {
				return int(i.Entry.NodeID - j.Entry.NodeID)
			}
			return int(i.Entry.BranchID - j.Entry.BranchID)
		})

		resultsByTaskId[state.taskId] = results
	}

	return resultsByTaskId, pendingStorePayloadOpts, taskErrors, nil
}

func (r *durableEventsRepository) resolveOrphanedChildDedupes(
	ctx context.Context,
	tx sqlcv1.DBTX,
	logFile *sqlcv1.V1DurableEventLogFile,
	nextBranchIdToBranchPoint map[int64]*sqlcv1.V1DurableEventLogBranchPoint,
	triggerOpts []*WorkflowNameTriggerOpts,
) (map[uuid.UUID]bool, error) {
	childrenToReplay := make(map[uuid.UUID]bool)
	skipChildIds := make([]uuid.UUID, 0)

	for _, to := range triggerOpts {
		if to.ShouldSkip {
			skipChildIds = append(skipChildIds, to.ExternalId)
		}
	}

	if len(skipChildIds) == 0 {
		return childrenToReplay, nil
	}

	rows, err := r.queries.GetDurableEventLogEntriesByChildTaskExternalIds(ctx, tx, sqlcv1.GetDurableEventLogEntriesByChildTaskExternalIdsParams{
		Durabletaskid:         logFile.DurableTaskID,
		Durabletaskinsertedat: logFile.DurableTaskInsertedAt,
		Childtaskexternalids:  skipChildIds,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to get log entries for deduped child runs: %w", err)
	}

	// A NULL forced set (pre-column branch points, or worker-initiated HandleBranch) means every
	// orphaned child is replayed.
	var forcedReplayChildren map[uuid.UUID]bool

	if bp, ok := nextBranchIdToBranchPoint[logFile.LatestBranchID]; ok && bp.ReplayChildExternalIds != nil {
		forcedReplayChildren = make(map[uuid.UUID]bool, len(bp.ReplayChildExternalIds))
		for _, id := range bp.ReplayChildExternalIds {
			forcedReplayChildren[id] = true
		}
	}

	childOnActiveBranch := make(map[uuid.UUID]bool)
	latestEntryByChild := make(map[uuid.UUID]*sqlcv1.GetDurableEventLogEntriesByChildTaskExternalIdsRow)

	for _, row := range rows {
		if row.ChildTaskExternalID == nil {
			continue
		}

		if resolveBranchForNode(row.NodeID, logFile.LatestBranchID, nextBranchIdToBranchPoint) == row.BranchID {
			childOnActiveBranch[*row.ChildTaskExternalID] = true
		}

		// node ids restart every re-invocation, so a child's newest entry is on the highest branch
		if latest, ok := latestEntryByChild[*row.ChildTaskExternalID]; !ok || row.BranchID > latest.BranchID {
			latestEntryByChild[*row.ChildTaskExternalID] = row
		}
	}

	for _, to := range triggerOpts {
		if !to.ShouldSkip || childOnActiveBranch[to.ExternalId] {
			continue
		}

		latestEntry := latestEntryByChild[to.ExternalId]

		if !to.ReplayOrphanedChildren {
			to.ShouldSkip = false
			to.ExternalId = uuid.New()
			continue
		}

		childExternalIdWasReservedWithoutAnEntry := latestEntry == nil

		if childExternalIdWasReservedWithoutAnEntry {
			to.ShouldSkip = false
			continue
		}

		forced := forcedReplayChildren[to.ExternalId] || to.ParentReExecuted

		if forcedReplayChildren != nil && !forced && latestEntry.IsSatisfied {
			// untouched subtree: the skip path returns the cached result without re-running
			continue
		}

		to.ShouldSkip = false

		// an untriggered latest entry means the child task was never created (a crash between
		// committing the entry and the trigger tx), so it is left to the trigger path, which
		// creates it under the same child external id
		if latestEntry.TriggeredAt.Valid {
			childrenToReplay[to.ExternalId] = true
		}
	}

	return childrenToReplay, nil
}

type PendingDurableRunTrigger struct {
	NodeId      int64
	BranchId    int64
	TriggerOpts *WorkflowNameTriggerOpts
}

func (r *durableEventsRepository) IngestDurableTaskEvent(ctx context.Context, opts IngestDurableTaskEventOpts) (*IngestDurableTaskEventResult, error) {
	ctx, span := telemetry.NewSpan(ctx, "ingest-durable-task-event")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: opts.TenantId},
		telemetry.AttributeKV{Key: "kind", Value: string(opts.Kind)},
		telemetry.AttributeKV{Key: "invocation_count", Value: opts.InvocationCount},
	)

	if opts.Task != nil {
		telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "task_external_id", Value: opts.Task.ExternalID})
	}

	if err := r.v.Validate(opts); err != nil {
		return nil, fmt.Errorf("invalid opts: %w", err)
	}

	if opts.Kind == enums.V1DurableEventLogKindRUN && len(opts.TriggerRuns.TriggerOpts) == 0 {
		return nil, fmt.Errorf("TriggerOptsList is required and must be non-empty for RUN kind")
	}

	tenantId := opts.TenantId
	task := opts.Task

	appendResult, err := r.ingestBuffer.submit(ctx, durableTaskId(task.ID), opts)

	if err != nil {
		r.enrichNonDeterminismErrorDetail(ctx, opts, err)
		return nil, err
	}

	logEntries := appendResult.logEntries
	childExternalIdToTriggerOpts := appendResult.childExternalIdToTriggerOpts

	var memoResult *IngestMemoResult
	var waitForResult *IngestWaitForResult
	var triggerRunsResult *IngestTriggerRunsResult

	switch opts.Kind {
	case enums.V1DurableEventLogKindRUN:
		entries := make([]*IngestTriggerRunsEntry, len(logEntries))

		for i, entry := range logEntries {
			// the run's external id lives in child_task_external_id; entries written before that
			// column existed left it null and stored the id in external_id instead, so fall back to
			// external_id for those older entries.
			workflowRunExternalId := entry.Entry.ExternalID
			if entry.Entry.ChildTaskExternalID != nil {
				workflowRunExternalId = *entry.Entry.ChildTaskExternalID
			}

			var childTaskErrorMessage *string

			if entry.Entry.ChildTaskErrorMessage.Valid {
				childTaskErrorMessage = &entry.Entry.ChildTaskErrorMessage.String
			}

			childNeedsReplay := !entry.AlreadyExisted &&
				!entry.Entry.IsSatisfied &&
				entry.Entry.TriggeredAt.Valid

			entries[i] = &IngestTriggerRunsEntry{
				NodeId:                entry.Entry.NodeID,
				BranchId:              entry.Entry.BranchID,
				IsSatisfied:           entry.Entry.IsSatisfied,
				AlreadyExisted:        entry.AlreadyExisted,
				ResultPayload:         entry.ResultPayload,
				WorkflowRunExternalId: workflowRunExternalId,
				SatisfiedOrder:        satisfiedOrderPtr(entry.Entry.SatisfiedOrder),
				ChildTaskIsFailure:    entry.Entry.ChildTaskIsFailure,
				ChildTaskErrorMessage: childTaskErrorMessage,
				ChildNeedsReplay:      childNeedsReplay,
				ReExecuted:            entry.Entry.BranchID == appendResult.latestBranchId,
			}
		}

		triggerRunsResult = &IngestTriggerRunsResult{
			InvocationCount: opts.InvocationCount,
			Entries:         entries,
		}

		var pending []PendingDurableRunTrigger
		pendingEntryKeys := make(map[NodeIdBranchIdTuple]bool)

		for _, le := range logEntries {
			// an untriggered entry, new or deduped, has no child run yet; TriggerPendingRunEntries
			// claims it in the same tx that creates the child, so re-triggering is idempotent
			if le.Entry.TriggeredAt.Valid {
				continue
			}

			entryKey := NodeIdBranchIdTuple{le.Entry.NodeID, le.Entry.BranchID}
			if pendingEntryKeys[entryKey] {
				continue
			}

			if le.Entry.ChildTaskExternalID == nil {
				return nil, fmt.Errorf("untriggered RUN log entry at nodeId %d branchId %d is missing child_task_external_id", le.Entry.NodeID, le.Entry.BranchID)
			}

			// child external id is stable across replays so use that to get triggerOpts
			triggerOpts, ok := childExternalIdToTriggerOpts[*le.Entry.ChildTaskExternalID]
			if !ok {
				return nil, fmt.Errorf("untriggered RUN log entry at nodeId %d branchId %d (child %s) has no matching trigger in the request", le.Entry.NodeID, le.Entry.BranchID, *le.Entry.ChildTaskExternalID)
			}

			// trigger using the child external id already committed on the entry so re-triggering
			// reuses the same child instead of spawning a new one
			triggerOptsCopy := *triggerOpts
			triggerOptsCopy.ExternalId = *le.Entry.ChildTaskExternalID

			pending = append(pending, PendingDurableRunTrigger{
				NodeId:      le.Entry.NodeID,
				BranchId:    le.Entry.BranchID,
				TriggerOpts: &triggerOptsCopy,
			})
			pendingEntryKeys[entryKey] = true
		}

		triggerRunsResult.PendingTriggers = pending
	case enums.V1DurableEventLogKindWAITFOR:
		if len(logEntries) != 1 {
			// note: we implicitly assume that there will only be one log entry for wait for conditions
			// if we get more than one, it's an indication something is wrong
			return nil, fmt.Errorf("expected to get exactly one log entry for wait for condition, but got %d", len(logEntries))
		}
		le := logEntries[0]

		if !le.Entry.TriggeredAt.Valid {
			if err := r.triggerPendingWaitFor(ctx, tenantId, task, le.Entry.BranchID, le.Entry.NodeID, opts.WaitFor.WaitForConditions); err != nil {
				return nil, fmt.Errorf("failed to handle wait for conditions: %w", err)
			}
		}

		waitForResult = &IngestWaitForResult{
			InvocationCount: opts.InvocationCount,
			IsSatisfied:     le.Entry.IsSatisfied,
			NodeId:          le.Entry.NodeID,
			BranchId:        le.Entry.BranchID,
			AlreadyExisted:  le.AlreadyExisted,
			ResultPayload:   le.ResultPayload,
			SatisfiedOrder:  satisfiedOrderPtr(le.Entry.SatisfiedOrder),
		}
	case enums.V1DurableEventLogKindMEMO:
		if len(logEntries) != 1 {
			// note: we implicitly assume that there will only be one log entry for memo
			// if we get more than one, it's an indication something is wrong
			return nil, fmt.Errorf("expected to get exactly one log entry for memo, but got %d", len(logEntries))
		}

		le := logEntries[0]

		memoResult = &IngestMemoResult{
			InvocationCount: opts.InvocationCount,
			IsSatisfied:     le.Entry.IsSatisfied,
			NodeId:          le.Entry.NodeID,
			BranchId:        le.Entry.BranchID,
			ResultPayload:   le.ResultPayload,
			AlreadyExisted:  le.AlreadyExisted,
		}
	}

	if opts.Kind == enums.V1DurableEventLogKindWAITFOR {
		waitForResult, err = r.handleEventLookback(ctx, tenantId, task, waitForResult, opts.WaitFor.WaitForConditions)

		if err != nil {
			return nil, err
		}
	}

	return &IngestDurableTaskEventResult{
		Kind:              opts.Kind,
		MemoResult:        memoResult,
		WaitForResult:     waitForResult,
		TriggerRunsResult: triggerRunsResult,
	}, nil
}

type resolveChildExternalIdsTask struct {
	tenantId        uuid.UUID
	task            *sqlcv1.FlattenExternalIdsRow
	triggerOpts     []*WorkflowNameTriggerOpts
	invocationCount int32
}

type taskIdSpawnKey struct {
	taskId   int64
	spawnKey string
}

func buildChildSignalCreatedEventParams(tasks []resolveChildExternalIdsTask, durableTaskInsertedAtBounds sqlchelpers.TimeBounds) (sqlcv1.BulkUpsertDurableChildSignalCreatedEventsParams, map[taskIdSpawnKey]uuid.UUID) {
	candidateIdByKey := make(map[taskIdSpawnKey]uuid.UUID)
	params := sqlcv1.BulkUpsertDurableChildSignalCreatedEventsParams{
		Mindurabletaskinsertedat: durableTaskInsertedAtBounds.Min,
		Maxdurabletaskinsertedat: durableTaskInsertedAtBounds.Max,
	}

	for _, t := range tasks {
		for _, opt := range t.triggerOpts {
			spawnKey := opt.childSpawnKey()

			if spawnKey == "" {
				continue
			}

			key := taskIdSpawnKey{taskId: t.task.ID, spawnKey: spawnKey}

			if _, seen := candidateIdByKey[key]; seen {
				continue
			}

			childExternalId := uuid.New()
			candidateIdByKey[key] = childExternalId

			params.Tenantids = append(params.Tenantids, t.tenantId)
			params.Durabletaskids = append(params.Durabletaskids, t.task.ID)
			params.Durabletaskinsertedats = append(params.Durabletaskinsertedats, t.task.InsertedAt)
			params.Eventkeys = append(params.Eventkeys, spawnKey)
			params.Childexternalids = append(params.Childexternalids, childExternalId)
			params.Invocationcounts = append(params.Invocationcounts, t.invocationCount)
		}
	}

	return params, candidateIdByKey
}

func setResolvedChildExternalIds(
	tasks []resolveChildExternalIdsTask,
	candidateIdByKey map[taskIdSpawnKey]uuid.UUID,
	upsertedEvents []*sqlcv1.BulkUpsertDurableChildSignalCreatedEventsRow,
) error {
	resolvedIdByKey := enumerables.ToMap(
		upsertedEvents,
		func(row *sqlcv1.BulkUpsertDurableChildSignalCreatedEventsRow) taskIdSpawnKey {
			return taskIdSpawnKey{taskId: row.TaskID, spawnKey: row.EventKey.String}
		},
		func(row *sqlcv1.BulkUpsertDurableChildSignalCreatedEventsRow) uuid.UUID { return *row.ChildExternalID },
	)

	seenKeys := make(map[taskIdSpawnKey]struct{})

	for _, t := range tasks {
		for _, opt := range t.triggerOpts {
			spawnKey := opt.childSpawnKey()

			if spawnKey == "" {
				opt.ExternalId = uuid.New()
				continue
			}

			key := taskIdSpawnKey{taskId: t.task.ID, spawnKey: spawnKey}

			resolvedId, ok := resolvedIdByKey[key]

			if !ok {
				return fmt.Errorf("no child external id resolved for task %d spawn key %s", key.taskId, key.spawnKey)
			}

			_, isRepeatedSpawnKey := seenKeys[key]
			seenKeys[key] = struct{}{}

			opt.ExternalId = resolvedId
			// only the first opt for a spawn key may trigger a new child; the rest reuse it
			opt.ShouldSkip = isRepeatedSpawnKey || resolvedId != candidateIdByKey[key]
		}
	}

	return nil
}

func (r *durableEventsRepository) appendDurableEventLogBatch(ctx context.Context, batch map[durableTaskId]IngestDurableTaskEventOpts) (map[durableTaskId]*appendDurableEventLogResult, map[durableTaskId]error, error) {
	ctx, span := telemetry.NewSpan(ctx, "append-durable-event-log-batch")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "batch_size", Value: len(batch)})

	taskIds := make([]durableTaskId, 0, len(batch))
	for taskId := range batch {
		taskIds = append(taskIds, taskId)
	}
	slices.Sort(taskIds)

	tx, rollbackOpenTransactionAndRelease, err := r.acquireConnForBatchedTransaction(ctx, r.pool.ForShared())

	if err != nil {
		return nil, nil, fmt.Errorf("failed to prepare tx: %w", err)
	}

	defer rollbackOpenTransactionAndRelease()

	pendingWrites := newWriteBatch()

	lockParams := sqlcv1.GetAndLockLogFilesWithBranchPointsParams{
		Durabletaskids:         make([]int64, 0, len(batch)),
		Durabletaskinsertedats: make([]pgtype.Timestamptz, 0, len(batch)),
		Tenantids:              make([]uuid.UUID, 0, len(batch)),
	}

	for _, taskId := range taskIds {
		opts := batch[taskId]
		lockParams.Durabletaskids = append(lockParams.Durabletaskids, opts.Task.ID)
		lockParams.Durabletaskinsertedats = append(lockParams.Durabletaskinsertedats, opts.Task.InsertedAt)
		lockParams.Tenantids = append(lockParams.Tenantids, opts.TenantId)
	}

	durableTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(lockParams.Durabletaskinsertedats)
	lockParams.Mindurabletaskinsertedat = durableTaskInsertedAtBounds.Min
	lockParams.Maxdurabletaskinsertedat = durableTaskInsertedAtBounds.Max

	runTaskByTaskId := make(map[durableTaskId]resolveChildExternalIdsTask)
	runTasks := make([]resolveChildExternalIdsTask, 0, len(batch))

	entriesAfterLatestNodeParams := sqlcv1.BulkGetDurableEventLogEntriesAfterLatestNodeParams{
		Durabletaskids:           lockParams.Durabletaskids,
		Durabletaskinsertedats:   lockParams.Durabletaskinsertedats,
		Entrycounts:              make([]int64, 0, len(batch)),
		Mindurabletaskinsertedat: durableTaskInsertedAtBounds.Min,
		Maxdurabletaskinsertedat: durableTaskInsertedAtBounds.Max,
	}

	for _, taskId := range taskIds {
		opts := batch[taskId]
		entryCount := int64(1)

		if opts.Kind == enums.V1DurableEventLogKindRUN {
			entryCount = int64(len(opts.TriggerRuns.TriggerOpts))

			runTask := resolveChildExternalIdsTask{
				tenantId:        opts.TenantId,
				task:            opts.Task,
				triggerOpts:     opts.TriggerRuns.TriggerOpts,
				invocationCount: opts.InvocationCount,
			}

			runTaskByTaskId[taskId] = runTask
			runTasks = append(runTasks, runTask)
		}

		entriesAfterLatestNodeParams.Entrycounts = append(entriesAfterLatestNodeParams.Entrycounts, entryCount)
	}

	childSignalParams, candidateChildExternalIdByKey := buildChildSignalCreatedEventParams(runTasks, durableTaskInsertedAtBounds)

	lockCtx, lockSpan := telemetry.NewSpan(ctx, "lock-durable-event-log-files")
	telemetry.WithAttributes(lockSpan,
		telemetry.AttributeKV{Key: "n_tasks", Value: len(batch)},
		telemetry.AttributeKV{Key: "n_keys", Value: len(childSignalParams.Eventkeys)},
	)

	lockRows, upsertedChildSignalEvents, entriesAfterLatestNode, err := r.queries.BeginAndLockLogFilesForAppend(lockCtx, tx, lockParams, childSignalParams, entriesAfterLatestNodeParams)

	lockSpan.End()

	if err != nil {
		return nil, nil, fmt.Errorf("failed to lock log files: %w", err)
	}

	existingEntryByKey := enumerables.ToMap(
		entriesAfterLatestNode,
		func(row *sqlcv1.BulkGetDurableEventLogEntriesAfterLatestNodeRow) taskNodeBranchKey {
			return taskNodeBranchKey{durableTaskId(row.DurableTaskID), row.NodeID, row.BranchID}
		},
		func(row *sqlcv1.BulkGetDurableEventLogEntriesAfterLatestNodeRow) *sqlcv1.BulkGetDurableEventLogEntriesRow {
			entry := sqlcv1.BulkGetDurableEventLogEntriesRow(*row)
			return &entry
		},
	)

	logFileByTaskId := make(map[durableTaskId]*sqlcv1.V1DurableEventLogFile, len(batch))
	branchPointsByTaskId := make(map[durableTaskId]map[int64]*sqlcv1.V1DurableEventLogBranchPoint, len(batch))

	for _, row := range lockRows {
		logFile := row.V1DurableEventLogFile
		taskId := durableTaskId(logFile.DurableTaskID)

		if _, ok := logFileByTaskId[taskId]; !ok {
			logFileCopy := logFile
			logFileByTaskId[taskId] = &logFileCopy
			branchPointsByTaskId[taskId] = make(map[int64]*sqlcv1.V1DurableEventLogBranchPoint)
		}

		if !row.NextBranchID.Valid {
			continue
		}

		branchPointsByTaskId[taskId][row.NextBranchID.Int64] = &sqlcv1.V1DurableEventLogBranchPoint{
			TenantID:               logFile.TenantID,
			ID:                     row.ID.Int64,
			InsertedAt:             row.InsertedAt,
			DurableTaskID:          logFile.DurableTaskID,
			DurableTaskInsertedAt:  logFile.DurableTaskInsertedAt,
			FirstNodeIDInNewBranch: row.FirstNodeIDInNewBranch.Int64,
			ParentBranchID:         row.ParentBranchID.Int64,
			NextBranchID:           row.NextBranchID.Int64,
			ReplayChildExternalIds: row.ReplayChildExternalIds,
		}
	}

	taskErrors := make(map[durableTaskId]error)
	planByTaskId := make(map[durableTaskId]*durableEventLogAppendPlan, len(batch))
	orderedGetOrCreateOpts := make([]GetOrCreateLogEntryOpts, 0, len(batch))
	eligibleTaskIds := make([]durableTaskId, 0, len(batch))

	for _, taskId := range taskIds {
		opts := batch[taskId]

		logFile, ok := logFileByTaskId[taskId]

		if !ok {
			taskErrors[taskId] = fmt.Errorf("failed to lock log file: %w", pgx.ErrNoRows)
			continue
		}

		if logFile.LatestInvocationCount != opts.InvocationCount {
			taskErrors[taskId] = &StaleInvocationError{
				TaskExternalId:          opts.Task.ExternalID,
				ExpectedInvocationCount: logFile.LatestInvocationCount,
				ActualInvocationCount:   opts.InvocationCount,
			}
			continue
		}

		eligibleTaskIds = append(eligibleTaskIds, taskId)
	}

	resolveTasks := make([]resolveChildExternalIdsTask, 0, len(eligibleTaskIds))

	for _, taskId := range eligibleTaskIds {
		if runTask, ok := runTaskByTaskId[taskId]; ok {
			resolveTasks = append(resolveTasks, runTask)
		}
	}

	if len(resolveTasks) > 0 {
		if resolveErr := setResolvedChildExternalIds(resolveTasks, candidateChildExternalIdByKey, upsertedChildSignalEvents); resolveErr != nil {
			return nil, nil, fmt.Errorf("failed to resolve child external ids: %w", resolveErr)
		}
	}

	for _, taskId := range eligibleTaskIds {
		opts := batch[taskId]
		logFile := logFileByTaskId[taskId]

		plan, taskErr, fatalErr := r.planDurableEventLogAppend(ctx, tx, opts, logFile, branchPointsByTaskId[taskId])

		if fatalErr != nil {
			return nil, nil, fatalErr
		}

		if taskErr != nil {
			taskErrors[taskId] = taskErr
			continue
		}

		planByTaskId[taskId] = plan
		orderedGetOrCreateOpts = append(orderedGetOrCreateOpts, plan.getOrCreateOpts)
	}

	logEntriesByTaskId, entryStorePayloadOpts, entryTaskErrors, err := r.getOrCreateEventLogEntriesForTasks(ctx, tx, orderedGetOrCreateOpts, existingEntryByKey)

	if err != nil {
		return nil, nil, fmt.Errorf("failed to get or create event log entries: %w", err)
	}

	for taskId, entryErr := range entryTaskErrors {
		taskErrors[taskId] = fmt.Errorf("failed to get or create event log entries: %w", entryErr)
		delete(planByTaskId, taskId)
	}

	if len(entryStorePayloadOpts) > 0 {
		if storeErr := r.payloadStore.Store(ctx, pendingWrites, entryStorePayloadOpts...); storeErr != nil {
			return nil, nil, fmt.Errorf("failed to store payloads for new entries: %w", storeErr)
		}
	}

	// Re-executed children keep their task rows, so no new run will be triggered for them — but
	// the previous completion match was consumed when the old entry was satisfied, so a fresh
	// match tied to the new entry must be registered before the caller replays the task.
	replayMatchOptsByTenantId := make(map[uuid.UUID][]CreateMatchOpts)

	for _, taskId := range taskIds {
		plan, ok := planByTaskId[taskId]

		if !ok {
			continue
		}

		task := plan.opts.Task

		for _, le := range logEntriesByTaskId[taskId] {
			if le.AlreadyExisted || le.Entry.IsSatisfied || !le.Entry.TriggeredAt.Valid || le.Entry.ChildTaskExternalID == nil {
				continue
			}

			childExternalId := *le.Entry.ChildTaskExternalID

			// re-executed operator step children keep this match even with direct completion: the replay
			// can create the child already FAILED, which is never finalized and only emits a FAILED event
			childHint := childExternalId.String()
			orGroupId := uuid.New()

			conditions := []GroupMatchCondition{
				{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeCOMPLETED),
					ReadableDataKey:   "output",
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
				{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeFAILED),
					ReadableDataKey:   "output",
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
				{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeCANCELLED),
					ReadableDataKey:   "output",
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
			}

			nodeId := le.Entry.NodeID
			branchId := le.Entry.BranchID
			runEventLogEntrySignalKey := fmt.Sprintf("durable_run:%s:%d:%d", task.ExternalID.String(), branchId, nodeId)
			signalTaskId := task.ID

			replayMatchOptsByTenantId[plan.opts.TenantId] = append(replayMatchOptsByTenantId[plan.opts.TenantId], CreateMatchOpts{
				Kind:                         sqlcv1.V1MatchKindSIGNAL,
				Conditions:                   conditions,
				SignalTaskId:                 &signalTaskId,
				SignalTaskInsertedAt:         task.InsertedAt,
				SignalExternalId:             &childExternalId,
				SignalTaskExternalId:         &task.ExternalID,
				SignalKey:                    &runEventLogEntrySignalKey,
				DurableEventLogEntryNodeId:   &nodeId,
				DurableEventLogEntryBranchId: &branchId,
			})
		}
	}

	for tenantId, replayMatchOpts := range replayMatchOptsByTenantId {
		if matchErr := r.createEventMatches(ctx, tx, tenantId, replayMatchOpts); matchErr != nil {
			return nil, nil, fmt.Errorf("failed to register replayed run completion matches: %w", matchErr)
		}
	}

	nodeIdUpdateParams := sqlcv1.UpdateLogFileLatestNodeIdsParams{}

	for _, taskId := range taskIds {
		plan, ok := planByTaskId[taskId]

		if !ok {
			continue
		}

		maxNodeId := int64(0)
		for _, le := range logEntriesByTaskId[taskId] {
			if le.Entry.NodeID > maxNodeId {
				maxNodeId = le.Entry.NodeID
			}
		}

		if maxNodeId > 0 {
			nodeIdUpdateParams.Durabletaskids = append(nodeIdUpdateParams.Durabletaskids, plan.opts.Task.ID)
			nodeIdUpdateParams.Durabletaskinsertedats = append(nodeIdUpdateParams.Durabletaskinsertedats, plan.opts.Task.InsertedAt)
			nodeIdUpdateParams.Nodeids = append(nodeIdUpdateParams.Nodeids, maxNodeId)
		}
	}

	if len(nodeIdUpdateParams.Durabletaskids) > 0 {
		durableTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(nodeIdUpdateParams.Durabletaskinsertedats)
		nodeIdUpdateParams.Mindurabletaskinsertedat = durableTaskInsertedAtBounds.Min
		nodeIdUpdateParams.Maxdurabletaskinsertedat = durableTaskInsertedAtBounds.Max

		if updateErr := r.queries.UpdateLogFileLatestNodeIds(ctx, pendingWrites, nodeIdUpdateParams); updateErr != nil {
			return nil, nil, fmt.Errorf("failed to update latest node ids: %w", updateErr)
		}
	}

	commitCtx, commitSpan := telemetry.NewSpan(ctx, "commit-durable-event-ingest-batch")

	if err := pendingWrites.sendWithCommit(commitCtx, tx); err != nil {
		commitSpan.End()
		return nil, nil, err
	}

	commitSpan.End()

	results := make(map[durableTaskId]*appendDurableEventLogResult, len(planByTaskId))

	for taskId, plan := range planByTaskId {
		results[taskId] = &appendDurableEventLogResult{
			logEntries:                   logEntriesByTaskId[taskId],
			childExternalIdToTriggerOpts: plan.childExternalIdToTriggerOpts,
			latestBranchId:               logFileByTaskId[taskId].LatestBranchID,
		}
	}

	return results, taskErrors, nil
}

type durableEventLogAppendPlan struct {
	opts                         IngestDurableTaskEventOpts
	getOrCreateOpts              GetOrCreateLogEntryOpts
	childExternalIdToTriggerOpts map[uuid.UUID]*WorkflowNameTriggerOpts
}

// planDurableEventLogAppend builds the log entries to get-or-create for one task in the batch. A
// non-nil taskErr fails only this task's request; a non-nil fatalErr means a query inside the
// shared transaction failed, which aborts the transaction and therefore the whole batch.
func (r *durableEventsRepository) planDurableEventLogAppend(
	ctx context.Context,
	tx sqlcv1.DBTX,
	opts IngestDurableTaskEventOpts,
	logFile *sqlcv1.V1DurableEventLogFile,
	nextBranchIdToBranchPoint map[int64]*sqlcv1.V1DurableEventLogBranchPoint,
) (plan *durableEventLogAppendPlan, taskErr error, fatalErr error) {
	tenantId := opts.TenantId
	task := opts.Task

	baseNodeId := logFile.LatestNodeID + 1

	var getOrCreateOpts GetOrCreateLogEntryOpts

	childExternalIdToTriggerOpts := make(map[uuid.UUID]*WorkflowNameTriggerOpts)
	childrenToReplay := make(map[uuid.UUID]bool)

	switch opts.Kind {
	case enums.V1DurableEventLogKindRUN:
		resolvedChildrenToReplay, dedupeErr := r.resolveOrphanedChildDedupes(ctx, tx, logFile, nextBranchIdToBranchPoint, opts.TriggerRuns.TriggerOpts)
		if dedupeErr != nil {
			return nil, nil, dedupeErr
		}

		childrenToReplay = resolvedChildrenToReplay

		innerOpts := make([]GetOrCreateLogEntryOpt, len(opts.TriggerRuns.TriggerOpts))

		nonSkipOffset := int64(0)
		for i, triggerOpts := range opts.TriggerRuns.TriggerOpts {
			if triggerOpts.ShouldSkip {
				// only index-based dedupe is validated against the existing entry's
				// idempotency key: an explicit child_key intentionally reuses the
				// cached child even when the inputs differ
				var idempotencyKey []byte
				if triggerOpts.ChildKey == nil {
					key, keyErr := createIdempotencyKey(enums.V1DurableEventLogKindRUN, triggerOpts, nil)
					if keyErr != nil {
						return nil, fmt.Errorf("failed to create idempotency key: %w", keyErr), nil
					}
					idempotencyKey = key
				}

				if _, exists := childExternalIdToTriggerOpts[triggerOpts.ExternalId]; !exists {
					childExternalIdToTriggerOpts[triggerOpts.ExternalId] = triggerOpts
				}

				innerOpts[i] = GetOrCreateLogEntryOpt{
					Kind:                enums.V1DurableEventLogKindRUN,
					ChildTaskExternalId: triggerOpts.ExternalId,
					IdempotencyKey:      idempotencyKey,
					IsDagStepTrigger:    triggerOpts.IsDagStepTrigger,
					ShouldSkip:          true,
					TriggerOpts:         triggerOpts,
				}
				continue
			}

			nodeId := baseNodeId + nonSkipOffset
			nonSkipOffset++
			branchId := resolveBranchForNode(nodeId, logFile.LatestBranchID, nextBranchIdToBranchPoint)

			if _, exists := childExternalIdToTriggerOpts[triggerOpts.ExternalId]; !exists {
				childExternalIdToTriggerOpts[triggerOpts.ExternalId] = triggerOpts
			}

			inputPayload, marshalErr := json.Marshal(triggerOpts)
			if marshalErr != nil {
				return nil, fmt.Errorf("failed to marshal trigger opts: %w", marshalErr), nil
			}

			idempotencyKey, keyErr := createIdempotencyKey(enums.V1DurableEventLogKindRUN, triggerOpts, nil)
			if keyErr != nil {
				return nil, fmt.Errorf("failed to create idempotency key: %w", keyErr), nil
			}

			// A child that is being cancelled or skipped never runs, so no completion event
			// will arrive for it (trigger.go creates it directly in a terminal state,
			// bypassing the match pipeline): its entry is terminal at creation regardless of
			// whether this is a first run or a replay.
			isSatisfied := triggerOpts.IsCancelled || triggerOpts.IsSkipped

			innerOpts[i] = GetOrCreateLogEntryOpt{
				Kind:                enums.V1DurableEventLogKindRUN,
				NodeId:              nodeId,
				BranchId:            branchId,
				ChildTaskExternalId: triggerOpts.ExternalId,
				IdempotencyKey:      idempotencyKey,
				InputPayload:        inputPayload,
				WaitData:            marshalWaitData(waitDataFromTriggerOpt(triggerOpts)),
				UserMessage:         triggerOpts.UserMessage,
				IsDagStepTrigger:    triggerOpts.IsDagStepTrigger,
				IsSatisfied:         isSatisfied,
				IsTriggered:         childrenToReplay[triggerOpts.ExternalId],
				TriggerOpts:         triggerOpts,
			}
		}

		getOrCreateOpts = GetOrCreateLogEntryOpts{
			TenantId:              tenantId,
			DurableTaskId:         task.ID,
			DurableTaskInsertedAt: task.InsertedAt,
			DurableTaskExternalId: task.ExternalID,
			Entries:               innerOpts,
		}
	case enums.V1DurableEventLogKindWAITFOR:
		branchId := resolveBranchForNode(baseNodeId, logFile.LatestBranchID, nextBranchIdToBranchPoint)

		inputPayload, marshalErr := json.Marshal(opts.WaitFor.WaitForConditions)
		if marshalErr != nil {
			return nil, fmt.Errorf("failed to marshal wait for conditions: %w", marshalErr), nil
		}

		idempotencyKey, keyErr := createIdempotencyKey(enums.V1DurableEventLogKindWAITFOR, nil, opts.WaitFor.WaitForConditions)
		if keyErr != nil {
			return nil, fmt.Errorf("failed to create idempotency key: %w", keyErr), nil
		}

		getOrCreateOpts = GetOrCreateLogEntryOpts{
			TenantId:              tenantId,
			DurableTaskExternalId: task.ExternalID,
			DurableTaskId:         task.ID,
			DurableTaskInsertedAt: task.InsertedAt,
			Entries: []GetOrCreateLogEntryOpt{{
				Kind:           enums.V1DurableEventLogKindWAITFOR,
				NodeId:         baseNodeId,
				BranchId:       branchId,
				IdempotencyKey: idempotencyKey,
				InputPayload:   inputPayload,
				UserMessage:    opts.WaitFor.Label,
				WaitData:       marshalWaitData(waitDataFromWaitForConditions(opts.WaitFor.WaitForConditions)),
			}},
		}
	case enums.V1DurableEventLogKindMEMO:
		branchId := resolveBranchForNode(baseNodeId, logFile.LatestBranchID, nextBranchIdToBranchPoint)

		var resultPayload []byte
		isSatisfied := false
		if len(opts.Memo.Payload) > 0 {
			isSatisfied = true
			resultPayload = opts.Memo.Payload
		}

		getOrCreateOpts = GetOrCreateLogEntryOpts{
			TenantId:              tenantId,
			DurableTaskExternalId: task.ExternalID,
			DurableTaskId:         task.ID,
			DurableTaskInsertedAt: task.InsertedAt,
			Entries: []GetOrCreateLogEntryOpt{{
				Kind:           enums.V1DurableEventLogKindMEMO,
				NodeId:         baseNodeId,
				BranchId:       branchId,
				IdempotencyKey: opts.Memo.MemoKey,
				IsSatisfied:    isSatisfied,
				ResultPayload:  resultPayload,
			}},
		}
	default:
		return nil, fmt.Errorf("unsupported durable event log entry kind: %s", opts.Kind), nil
	}

	return &durableEventLogAppendPlan{
		opts:                         opts,
		getOrCreateOpts:              getOrCreateOpts,
		childExternalIdToTriggerOpts: childExternalIdToTriggerOpts,
	}, nil, nil
}

func (r *durableEventsRepository) enrichNonDeterminismErrorDetail(ctx context.Context, opts IngestDurableTaskEventOpts, err error) {
	var nde *NonDeterminismError
	if !errors.As(err, &nde) || nde.Detail != nil {
		return
	}

	retrieveOpts := PayloadRef[DurableEventLogEntryDataShape]{
		Id:         nde.ExistingEntryId,
		InsertedAt: nde.ExistingEntryInsertedAt,
		TenantId:   nde.ExistingEntryTenantId,
		ExternalId: nde.ExistingEntryExternalId,
	}

	existingPayload, retrieveErr := r.payloadStore.DurableEventLogEntryData().RetrieveOne(ctx, r.pool.ForTenant(opts.TenantId), retrieveOpts)
	if retrieveErr != nil {
		existingPayload = Payload[DurableEventLogEntryDataShape]{}
	}

	nde.Detail = nonDeterminismDetail(opts, nde.ExpectedKind, existingPayload.Bytes())

	if nde.ExpectedKind != enums.V1DurableEventLogKindRUN || nde.ActualKind != enums.V1DurableEventLogKindRUN || opts.TriggerRuns == nil {
		return
	}

	for _, received := range opts.TriggerRuns.TriggerOpts {
		if received.ExternalId == nde.ReceivedChildExternalId {
			nde.Detail.InputDifference = runInputDifference(existingPayload.Bytes(), received)
			return
		}
	}
}

func runInputDifference(existingPayload []byte, received *WorkflowNameTriggerOpts) *string {
	var existing WorkflowNameTriggerOpts

	if err := json.Unmarshal(existingPayload, &existing); err != nil || existing.TriggerTaskData == nil || bytes.Equal(existing.Data, received.Data) {
		return nil
	}

	position := 0

	for position < len(existing.Data) && position < len(received.Data) && existing.Data[position] == received.Data[position] {
		position++
	}

	excerptAroundPosition := func(input []byte) string {
		return strings.ToValidUTF8(string(input[max(0, position-20):min(len(input), position+40)]), "")
	}

	msg := fmt.Sprintf(
		"input differs at byte %d:\n    expected: %s\n    received: %s",
		position, excerptAroundPosition(existing.Data), excerptAroundPosition(received.Data),
	)

	return &msg
}

func (r *durableEventsRepository) TriggerPendingRunEntries(ctx context.Context, tenantId uuid.UUID, tasks []TriggerPendingRunEntriesOpt) ([]*V1TaskWithPayload, []*DAGWithData, []CELEvaluationFailure, error) {
	ctx, span := telemetry.NewSpan(ctx, "trigger-pending-durable-run-entries")
	defer span.End()

	conn, rollbackOpenTransactionAndRelease, err := r.acquireConnForBatchedTransaction(ctx, r.pool.ForTenant(tenantId))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to prepare tx: %w", err)
	}

	pendingWrites := newWriteBatch()

	optTx := &OptimisticTx{
		tx:         conn,
		commit:     func(ctx context.Context) error { return pendingWrites.sendWithCommit(ctx, conn) },
		rollback:   rollbackOpenTransactionAndRelease,
		postCommit: make([]func(), 0),
	}

	defer optTx.Rollback()

	tx := optTx.tx

	nodesToClaim := make([]DurableTaskEventLogEntryKey, 0)

	for _, t := range tasks {
		for _, p := range t.PendingRuns {
			nodesToClaim = append(nodesToClaim, DurableTaskEventLogEntryKey{
				NodeID:                p.NodeId,
				BranchID:              p.BranchId,
				DurableTaskID:         t.Task.ID,
				DurableTaskInsertedAt: t.Task.InsertedAt,
				DurableTaskExternalId: t.Task.ExternalID,
			})
		}
	}

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "nodes_to_claim", Value: len(nodesToClaim)})

	claimedSet, err := r.claimDurableEventLogEntriesForTrigger(ctx, tx, r.queries.BeginAndClaimDurableEventLogEntriesForTrigger, nodesToClaim)

	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to claim durable run entries for trigger: %w", err)
	}

	if len(claimedSet) == 0 {
		return nil, nil, nil, nil
	}

	triggerOpts := make([]*WorkflowNameTriggerOpts, 0, len(claimedSet))
	externalIdToEventLogEntryPK := make(map[uuid.UUID]DurableTaskEventLogEntryKey, len(claimedSet))
	// poorly named: with SERVER_CHILD_RUN_DIRECT_SPAWN on, this holds every durable child, not just DAG steps
	dagStepChildExternalIds := make(map[uuid.UUID]struct{})
	stepChildrenSkipMatch := r.operatorStepChildrenSkipCompletionMatch(ctx, tx, tenantId)

	for _, t := range tasks {
		for _, p := range t.PendingRuns {
			k := DurableTaskEventLogEntryKey{
				NodeID:                p.NodeId,
				BranchID:              p.BranchId,
				DurableTaskID:         t.Task.ID,
				DurableTaskInsertedAt: t.Task.InsertedAt,
				DurableTaskExternalId: t.Task.ExternalID,
			}

			if _, ok := claimedSet[k.claim()]; !ok {
				continue
			}

			triggerOpts = append(triggerOpts, p.TriggerOpts)
			externalIdToEventLogEntryPK[p.TriggerOpts.ExternalId] = k

			if r.childRunDirectSpawn || (p.TriggerOpts.IsDagStepTrigger && stepChildrenSkipMatch) {
				dagStepChildExternalIds[p.TriggerOpts.ExternalId] = struct{}{}
			}
		}
	}

	createdTasks, createdDags, _, celFailures, triggerStorePayloadOpts, err := r.triggerFromWorkflowNames(ctx, optTx, tenantId, triggerOpts)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to trigger workflows: %w", err)
	}

	if len(triggerStorePayloadOpts) > 0 {
		if err := r.payloadStore.Store(ctx, pendingWrites, triggerStorePayloadOpts...); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to store payloads for triggered runs: %w", err)
		}
	}

	createMatchOpts := make([]CreateMatchOpts, 0, len(createdTasks)+len(createdDags))

	dagExternalIds := make(map[uuid.UUID]struct{}, len(createdDags))

	for _, dag := range createdDags {
		// operator runs are signaled by their orchestrator task's completion, not
		// by per-step conditions, so they're handled in the created tasks loop below
		if dag.IsOperatorRun {
			continue
		}

		dagExternalIds[dag.ExternalID] = struct{}{}
	}

	for _, ct := range createdTasks {
		if _, isDagTask := dagExternalIds[ct.WorkflowRunID]; isDagTask {
			continue
		}

		// an operator step child satisfies its entry in its own finalize transaction, see satisfyOperatorStepChildEntries.
		// a child created already FAILED is never finalized, so its FAILED internal event still needs this match.
		if _, isDagStepChild := dagStepChildExternalIds[ct.ExternalID]; isDagStepChild && ct.InitialState == sqlcv1.V1TaskInitialStateQUEUED {
			continue
		}

		childHint := ct.ExternalID.String()
		orGroupId := uuid.New()

		conditions := []GroupMatchCondition{
			{
				GroupId:           orGroupId,
				EventType:         sqlcv1.V1EventTypeINTERNAL,
				EventKey:          string(sqlcv1.V1TaskEventTypeCOMPLETED),
				ReadableDataKey:   "output",
				EventResourceHint: &childHint,
				Expression:        "true",
				Action:            enums.V1MatchConditionActionCREATE,
			},
			{
				GroupId:           orGroupId,
				EventType:         sqlcv1.V1EventTypeINTERNAL,
				EventKey:          string(sqlcv1.V1TaskEventTypeFAILED),
				ReadableDataKey:   "output",
				EventResourceHint: &childHint,
				Expression:        "true",
				Action:            enums.V1MatchConditionActionCREATE,
			},
			{
				GroupId:           orGroupId,
				EventType:         sqlcv1.V1EventTypeINTERNAL,
				EventKey:          string(sqlcv1.V1TaskEventTypeCANCELLED),
				ReadableDataKey:   "output",
				EventResourceHint: &childHint,
				Expression:        "true",
				Action:            enums.V1MatchConditionActionCREATE,
			},
		}

		eventLogEntryKey := externalIdToEventLogEntryPK[ct.ExternalID]

		nodeId := eventLogEntryKey.NodeID
		branchId := eventLogEntryKey.BranchID
		taskExternalId := eventLogEntryKey.DurableTaskExternalId
		taskId := eventLogEntryKey.DurableTaskID

		runEventLogEntrySignalKey := fmt.Sprintf("durable_run:%s:%d:%d", taskExternalId.String(), branchId, nodeId)

		createMatchOpts = append(createMatchOpts, CreateMatchOpts{
			Kind:                         sqlcv1.V1MatchKindSIGNAL,
			Conditions:                   conditions,
			SignalTaskId:                 &taskId,
			SignalTaskInsertedAt:         eventLogEntryKey.DurableTaskInsertedAt,
			SignalExternalId:             &ct.ExternalID,
			SignalTaskExternalId:         &taskExternalId,
			SignalKey:                    &runEventLogEntrySignalKey,
			DurableEventLogEntryNodeId:   &nodeId,
			DurableEventLogEntryBranchId: &branchId,
		})
	}

	for _, dag := range createdDags {
		if dag.IsOperatorRun {
			continue
		}

		conditions := make([]GroupMatchCondition, 0, len(dag.TaskExternalIDs)*3)

		for i, taskExtId := range dag.TaskExternalIDs {
			childHint := taskExtId.String()
			orGroupId := uuid.New()

			readableDataKey := "output"
			if i < len(dag.TaskStepReadableIDs) {
				readableDataKey = dag.TaskStepReadableIDs[i]
			}

			conditions = append(conditions,
				GroupMatchCondition{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeCOMPLETED),
					ReadableDataKey:   readableDataKey,
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
				GroupMatchCondition{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeFAILED),
					ReadableDataKey:   readableDataKey,
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
				GroupMatchCondition{
					GroupId:           orGroupId,
					EventType:         sqlcv1.V1EventTypeINTERNAL,
					EventKey:          string(sqlcv1.V1TaskEventTypeCANCELLED),
					ReadableDataKey:   readableDataKey,
					EventResourceHint: &childHint,
					Expression:        "true",
					Action:            enums.V1MatchConditionActionCREATE,
				},
			)
		}

		eventLogEntryKey := externalIdToEventLogEntryPK[dag.ExternalID]

		nodeId := eventLogEntryKey.NodeID
		branchId := eventLogEntryKey.BranchID
		taskExternalId := eventLogEntryKey.DurableTaskExternalId

		runEventLogEntrySignalKey := fmt.Sprintf("durable_run:%s:%d:%d", taskExternalId.String(), branchId, nodeId)

		taskId := eventLogEntryKey.DurableTaskID
		dagExternalId := dag.ExternalID

		createMatchOpts = append(createMatchOpts, CreateMatchOpts{
			Kind:                         sqlcv1.V1MatchKindSIGNAL,
			Conditions:                   conditions,
			SignalTaskId:                 &taskId,
			SignalTaskInsertedAt:         eventLogEntryKey.DurableTaskInsertedAt,
			SignalExternalId:             &dagExternalId,
			SignalTaskExternalId:         &taskExternalId,
			SignalKey:                    &runEventLogEntrySignalKey,
			DurableEventLogEntryNodeId:   &nodeId,
			DurableEventLogEntryBranchId: &branchId,
		})
	}

	if len(createMatchOpts) > 0 {
		if err := r.createEventMatches(ctx, tx, tenantId, createMatchOpts); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to register run completion matches: %w", err)
		}
	}

	if err := optTx.Commit(ctx); err != nil {
		return nil, nil, nil, err
	}

	return createdTasks, createdDags, celFailures, nil
}

func (r *durableEventsRepository) triggerPendingWaitFor(ctx context.Context, tenantId uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, branchId, nodeId int64, waitForConditions []CreateExternalSignalConditionOpt) error {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "trigger-pending-durable-wait-for")
	defer span.End()

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return fmt.Errorf("failed to prepare tx: %w", err)
	}
	defer rollback()

	claimedSet, err := r.claimDurableEventLogEntriesForTrigger(ctx, tx, r.queries.ClaimDurableEventLogEntriesForTrigger, []DurableTaskEventLogEntryKey{{
		NodeID:                nodeId,
		BranchID:              branchId,
		DurableTaskID:         task.ID,
		DurableTaskInsertedAt: task.InsertedAt,
		DurableTaskExternalId: task.ExternalID,
	}})
	if err != nil {
		return fmt.Errorf("failed to claim durable wait for entry for trigger: %w", err)
	}

	if len(claimedSet) == 0 {
		return nil
	}

	if err := r.handleWaitFor(ctx, tx, tenantId, branchId, nodeId, waitForConditions, task); err != nil {
		return err
	}

	return commit(ctx)
}

type DurableTaskEventLogEntryKey struct {
	DurableTaskID         int64
	DurableTaskInsertedAt pgtype.Timestamptz
	DurableTaskExternalId uuid.UUID
	NodeID                int64
	BranchID              int64
}

type durableEventLogEntryClaim struct {
	DurableTaskID int64
	NodeID        int64
	BranchID      int64
}

func (k DurableTaskEventLogEntryKey) claim() durableEventLogEntryClaim {
	return durableEventLogEntryClaim{
		DurableTaskID: k.DurableTaskID,
		NodeID:        k.NodeID,
		BranchID:      k.BranchID,
	}
}

type claimDurableEventLogEntriesQuery func(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.ClaimDurableEventLogEntriesForTriggerParams) ([]*sqlcv1.V1DurableEventLogEntry, error)

func (r *durableEventsRepository) claimDurableEventLogEntriesForTrigger(ctx context.Context, tx sqlcv1.DBTX, claim claimDurableEventLogEntriesQuery, nodesToClaim []DurableTaskEventLogEntryKey) (map[durableEventLogEntryClaim]struct{}, error) {
	nodeIds := make([]int64, len(nodesToClaim))
	branchIds := make([]int64, len(nodesToClaim))
	durableTaskIds := make([]int64, len(nodesToClaim))
	durableTaskInsertedAts := make([]pgtype.Timestamptz, len(nodesToClaim))

	for i, k := range nodesToClaim {
		nodeIds[i] = k.NodeID
		branchIds[i] = k.BranchID
		durableTaskIds[i] = k.DurableTaskID
		durableTaskInsertedAts[i] = k.DurableTaskInsertedAt
	}

	durableTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(durableTaskInsertedAts)

	claimed, err := claim(ctx, tx, sqlcv1.ClaimDurableEventLogEntriesForTriggerParams{
		Durabletaskids:           durableTaskIds,
		Durabletaskinsertedats:   durableTaskInsertedAts,
		Nodeids:                  nodeIds,
		Branchids:                branchIds,
		Mindurabletaskinsertedat: durableTaskInsertedAtBounds.Min,
		Maxdurabletaskinsertedat: durableTaskInsertedAtBounds.Max,
	})

	if err != nil {
		return nil, err
	}

	claimedSet := make(map[durableEventLogEntryClaim]struct{}, len(claimed))

	for _, c := range claimed {
		claimedSet[durableEventLogEntryClaim{
			DurableTaskID: c.DurableTaskID,
			NodeID:        c.NodeID,
			BranchID:      c.BranchID,
		}] = struct{}{}
	}

	return claimedSet, nil
}

func (r *durableEventsRepository) handleEventLookback(ctx context.Context, tenantId uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, initialWaitForResult *IngestWaitForResult, waitForConditions []CreateExternalSignalConditionOpt) (*IngestWaitForResult, error) {
	if initialWaitForResult.IsSatisfied {
		return initialWaitForResult, nil
	}

	ctx, span := telemetry.NewSpan(ctx, "durable-wait-for-event-lookback")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: tenantId},
		telemetry.AttributeKV{Key: "task_external_id", Value: task.ExternalID},
	)

	lookbackOptTx, err := r.PrepareOptimisticTx(ctx, tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to prepare tx for retroactive matching: %w", err)
	}

	defer lookbackOptTx.Rollback()

	lookbackTx := lookbackOptTx.tx

	lookbackParams := sqlcv1.GetPreviousMatchingEventsByKeysWithScopeHintParams{
		Tenantid: tenantId,
	}

	for _, c := range waitForConditions {
		if c.UserEventScope != nil && c.UserEventConsiderEventsSince != nil && c.UserEventKey != nil {
			lookbackParams.Keys = append(lookbackParams.Keys, *c.UserEventKey)
			lookbackParams.Seensinces = append(lookbackParams.Seensinces, sqlchelpers.TimestamptzFromTime(*c.UserEventConsiderEventsSince))
			lookbackParams.Scopes = append(lookbackParams.Scopes, *c.UserEventScope)
		}
	}

	previousEventsFound, err := r.queries.GetPreviousMatchingEventsByKeysWithScopeHint(ctx, lookbackTx, lookbackParams)

	if err != nil {
		return nil, fmt.Errorf("failed to look up recent user events for retroactive matching: %w", err)
	}

	if len(previousEventsFound) == 0 {
		return initialWaitForResult, nil
	}

	targetMatchID, err := r.queries.GetActiveMatchForDurableWait(ctx, lookbackTx, sqlcv1.GetActiveMatchForDurableWaitParams{
		Tenantid:              tenantId,
		Eventkeys:             lookbackParams.Keys,
		Eventscopes:           lookbackParams.Scopes,
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
		Durabletaskexternalid: task.ExternalID,
		Nodeid:                initialWaitForResult.NodeId,
		Branchid:              initialWaitForResult.BranchId,
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return initialWaitForResult, nil
		}

		return nil, fmt.Errorf("failed to find active match for durable wait: %w", err)
	}

	retrievePayloadOpts := make([]PayloadRef[UserEventInputShape], 0, len(previousEventsFound))

	for _, row := range previousEventsFound {
		retrievePayloadOpts = append(retrievePayloadOpts, PayloadRef[UserEventInputShape]{
			Id:                 row.ID,
			InsertedAt:         row.SeenAt,
			TenantId:           tenantId,
			ExternalId:         row.ExternalID,
			PayloadReferenceId: row.PayloadReferenceID,
		})
	}

	retrieveOptsToPayload, err := r.payloadStore.UserEventInputs().Retrieve(ctx, lookbackTx, retrievePayloadOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve payloads for recent user events for retroactive matching: %w", err)
	}

	retroCandidates := make([]CandidateEventMatch, 0, len(previousEventsFound))

	for _, row := range previousEventsFound {
		retrieveOpts := PayloadRef[UserEventInputShape]{
			Id:                 row.ID,
			InsertedAt:         row.SeenAt,
			TenantId:           tenantId,
			ExternalId:         row.ExternalID,
			PayloadReferenceId: row.PayloadReferenceID,
		}

		payload := retrieveOptsToPayload[retrieveOpts].Bytes()

		var resourceHint *string
		if row.Scope.Valid {
			resourceHint = &row.Scope.String
		}

		retroCandidates = append(retroCandidates, CandidateEventMatch{
			ID:             row.ExternalID,
			EventTimestamp: row.SeenAt.Time,
			Key:            row.Key,
			ResourceHint:   resourceHint,
			Data:           payload,
		})
	}

	retroMatchResults, err := r.processEventMatchesForTarget(ctx, lookbackTx, tenantId, retroCandidates, sqlcv1.V1EventTypeUSER, &targetMatchID)

	if err != nil {
		return nil, fmt.Errorf("failed to process retroactive event matches: %w", err)
	}

	if len(retroMatchResults.SatisfiedDurableEventLogEntries) > 1 {
		return nil, fmt.Errorf("expected at most one satisfied durable wait from targeted lookback, got %d", len(retroMatchResults.SatisfiedDurableEventLogEntries))
	}

	if len(retroMatchResults.SatisfiedDurableEventLogEntries) == 1 {
		entry := retroMatchResults.SatisfiedDurableEventLogEntries[0]
		if entry.DurableTaskExternalId != task.ExternalID || entry.NodeId != initialWaitForResult.NodeId || entry.BranchId != initialWaitForResult.BranchId {
			return nil, fmt.Errorf("targeted lookback satisfied an unexpected durable wait")
		}

		if err := lookbackOptTx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("failed to commit lookback transaction: %w", err)
		}

		return &IngestWaitForResult{
			IsSatisfied:     true,
			ResultPayload:   entry.Data,
			InvocationCount: entry.InvocationCount,
			NodeId:          initialWaitForResult.NodeId,
			BranchId:        initialWaitForResult.BranchId,
			AlreadyExisted:  initialWaitForResult.AlreadyExisted,
			SatisfiedOrder:  entry.SatisfiedOrder,
		}, nil
	}

	if err := lookbackOptTx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit lookback transaction: %w", err)
	}

	return initialWaitForResult, nil
}

func (r *durableEventsRepository) handleWaitFor(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, branchId, nodeId int64, waitForConditions []CreateExternalSignalConditionOpt, task *sqlcv1.FlattenExternalIdsRow) error {
	if waitForConditions == nil {
		return nil
	}

	if len(waitForConditions) == 0 {
		return nil
	}

	taskExternalId := task.ExternalID
	signalKey := getDurableTaskSignalKey(taskExternalId, nodeId)

	createMatchOpts := []ExternalCreateSignalMatchOpts{{
		Conditions:                   waitForConditions,
		SignalTaskId:                 task.ID,
		SignalTaskInsertedAt:         task.InsertedAt,
		SignalTaskExternalId:         task.ExternalID,
		SignalExternalId:             taskExternalId,
		SignalKey:                    signalKey,
		DurableEventLogEntryNodeId:   &nodeId,
		DurableEventLogEntryBranchId: &branchId,
	}}

	return r.registerSignalMatchConditions(ctx, tx, tenantId, createMatchOpts)
}

func (r *durableEventsRepository) resetSatisfiedOrdersForNewBranch(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, nodeId, branchId int64, task *sqlcv1.FlattenExternalIdsRow, nextBranchIdToBranchPoint map[int64]*sqlcv1.V1DurableEventLogBranchPoint) (int64, error) {
	entries, err := r.queries.ListDurableEventLogEntriesBeforeNode(ctx, tx, sqlcv1.ListDurableEventLogEntriesBeforeNodeParams{
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
		Tenantid:              tenantId,
		Nodeid:                nodeId,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to list durable event log entries before branch point: %w", err)
	}

	params := sqlcv1.ResetSatisfiedOrdersForNewBranchParams{
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
	}

	for _, entry := range entries {
		if entry.BranchID != resolveBranchForNode(entry.NodeID, branchId, nextBranchIdToBranchPoint) {
			continue
		}

		params.Keptnodeids = append(params.Keptnodeids, entry.NodeID)
		params.Keptbranchids = append(params.Keptbranchids, entry.BranchID)
	}

	return r.queries.ResetSatisfiedOrdersForNewBranch(ctx, tx, params)
}

func (r *durableEventsRepository) CompleteMemoEntry(ctx context.Context, opts CompleteMemoEntryOpts) error {
	task, err := r.GetTaskByExternalId(ctx, opts.TenantId, opts.TaskExternalId, false)
	if err != nil {
		return fmt.Errorf("failed to get task by external id: %w", err)
	}

	db := r.pool.ForTenant(opts.TenantId)

	entry, err := r.queries.GetDurableEventLogEntry(ctx, db, sqlcv1.GetDurableEventLogEntryParams{
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
		Nodeid:                opts.NodeId,
		Branchid:              opts.BranchId,
	})
	if err != nil {
		return fmt.Errorf("failed to get durable event log entry at branch %d node %d: %w", opts.BranchId, opts.NodeId, err)
	}

	if entry.IsSatisfied {
		return nil
	}

	_, err = r.queries.MarkDurableEventLogEntrySatisfied(ctx, db, sqlcv1.MarkDurableEventLogEntrySatisfiedParams{
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
		Nodeid:                opts.NodeId,
		Branchid:              opts.BranchId,
	})

	if err != nil {
		return fmt.Errorf("failed to mark memo entry as satisfied: %w", err)
	}

	if len(opts.Payload) > 0 {
		err = r.payloadStore.Store(ctx, db, PayloadRef[DurableEventLogEntryResultDataShape]{
			Id:         entry.ID,
			InsertedAt: entry.InsertedAt,
			ExternalId: entry.ResultPayloadExternalID,
			TenantId:   opts.TenantId,
		}.StoreOpts(NewPayload[DurableEventLogEntryResultDataShape](opts.Payload)))

		if err != nil {
			return fmt.Errorf("failed to store memo result payload: %w", err)
		}
	}

	return nil
}

func (r *durableEventsRepository) HandleBranch(ctx context.Context, tenantId uuid.UUID, nodeId, branchId int64, task *sqlcv1.FlattenExternalIdsRow) (*HandleBranchResult, error) {
	return r.handleBranch(ctx, tenantId, nodeId, branchId, task, nil, false)
}

func (r *durableEventsRepository) handleBranch(ctx context.Context, tenantId uuid.UUID, nodeId, branchId int64, task *sqlcv1.FlattenExternalIdsRow, replayChildExternalIds []uuid.UUID, onlyIfTaskCanBeReplayed bool) (*HandleBranchResult, error) {
	optTx, err := r.PrepareOptimisticTx(ctx, tenantId)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare tx: %w", err)
	}
	defer optTx.Rollback()

	tx := optTx.tx

	logFile, nextBranchIdToBranchPoint, err := r.getAndLockLogFile(ctx, tx, tenantId, task.ID, task.InsertedAt)

	if err != nil {
		return nil, fmt.Errorf("failed to lock log file: %w", err)
	}

	if onlyIfTaskCanBeReplayed {
		// the tasks controller drops the replay of a task that fails this check, so the invocation
		// that is already running would keep appending entries to the new branch, and its next
		// restore would re-create the earlier nodes with later satisfied orders than those entries
		tasksThatCannotBeReplayed, err := r.queries.PreflightCheckTasksForReplay(ctx, tx, sqlcv1.PreflightCheckTasksForReplayParams{
			Tenantid:        tenantId,
			Taskids:         []int64{task.ID},
			Taskinsertedats: []pgtype.Timestamptz{task.InsertedAt},
			Mininsertedat:   task.InsertedAt,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to check whether the durable task can be replayed: %w", err)
		}

		if len(tasksThatCannotBeReplayed) > 0 {
			return &HandleBranchResult{
				NodeId:               nodeId,
				BranchId:             logFile.LatestBranchID,
				EventLogFile:         logFile,
				TaskCannotBeReplayed: true,
			}, nil
		}
	}

	newBranchId := logFile.LatestBranchID + 1
	zero := int64(0)

	latestSatisfiedOrder, err := r.resetSatisfiedOrdersForNewBranch(ctx, tx, tenantId, nodeId, branchId, task, nextBranchIdToBranchPoint)
	if err != nil {
		return nil, err
	}

	logFile, err = r.queries.UpdateLogFile(ctx, tx, sqlcv1.UpdateLogFileParams{
		BranchId:             sqlchelpers.ToBigInt(&newBranchId),
		NodeId:               sqlchelpers.ToBigInt(&zero),
		LatestSatisfiedOrder: sqlchelpers.ToBigInt(&latestSatisfiedOrder),

		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to update log file for branch: %w", err)
	}

	err = r.queries.CreateDurableEventLogBranchPoint(ctx, tx, sqlcv1.CreateDurableEventLogBranchPointParams{
		Tenantid:               tenantId,
		Firstnodeidinnewbranch: nodeId,
		Parentbranchid:         branchId,
		Nextbranchid:           newBranchId,
		Durabletaskid:          task.ID,
		Durabletaskinsertedat:  task.InsertedAt,
		ReplayChildExternalIds: replayChildExternalIds,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to create log branch point for fork: %w", err)
	}

	if err := optTx.Commit(ctx); err != nil {
		return nil, err
	}

	return &HandleBranchResult{
		NodeId:       nodeId,
		BranchId:     newBranchId,
		EventLogFile: logFile,
	}, nil
}

func (r *durableEventsRepository) HandleBranchForDAGReplay(ctx context.Context, tenantId uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, forcedChildExternalIds []uuid.UUID) (*HandleBranchResult, error) {
	db := r.pool.ForTenant(tenantId)

	logFiles, err := r.queries.GetDurableTaskLogFiles(ctx, db, sqlcv1.GetDurableTaskLogFilesParams{
		Durabletaskids:           []int64{task.ID},
		Durabletaskinsertedats:   []pgtype.Timestamptz{task.InsertedAt},
		Tenantids:                []uuid.UUID{tenantId},
		Mindurabletaskinsertedat: task.InsertedAt,
		Maxdurabletaskinsertedat: task.InsertedAt,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to get log file for replay branch: %w", err)
	}
	if len(logFiles) == 0 {
		return nil, nil
	}

	return r.handleBranch(ctx, tenantId, 0, logFiles[0].LatestBranchID, task, forcedChildExternalIds, true)
}

func (r *durableEventsRepository) GetDurableTaskInvocationCounts(ctx context.Context, tenantId uuid.UUID, tasks []IdInsertedAt) (map[IdInsertedAt]*int32, error) {
	db := r.pool.ForTenant(tenantId)

	if len(tasks) == 0 {
		return nil, nil
	}

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	tenantIds := make([]uuid.UUID, len(tasks))

	for i, t := range tasks {
		taskIds[i] = t.ID
		taskInsertedAts[i] = sqlchelpers.TimestamptzFromUnixMicros(t.InsertedAtUnixMicros)
		tenantIds[i] = tenantId
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	logFiles, err := r.queries.GetDurableTaskLogFiles(ctx, db, sqlcv1.GetDurableTaskLogFilesParams{
		Durabletaskids:           taskIds,
		Durabletaskinsertedats:   taskInsertedAts,
		Tenantids:                tenantIds,
		Mindurabletaskinsertedat: taskInsertedAtBounds.Min,
		Maxdurabletaskinsertedat: taskInsertedAtBounds.Max,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to get log files: %w", err)
	}

	result := make(map[IdInsertedAt]*int32, len(tasks))

	for _, logFile := range logFiles {
		key := IdInsertedAt{
			ID:                   logFile.DurableTaskID,
			InsertedAtUnixMicros: logFile.DurableTaskInsertedAt.Time.UnixMicro(),
		}

		result[key] = &logFile.LatestInvocationCount
	}

	return result, nil
}

func (r *durableEventsRepository) ListDurableEventLog(ctx context.Context, tenantId uuid.UUID, taskInsertedAt pgtype.Timestamptz, taskId, limit, offset int64) ([]*sqlcv1.ListDurableEventLogForTaskRow, error) {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-durable-event-log-olap")
	defer span.End()

	return r.queries.ListDurableEventLogForTask(ctx, db, sqlcv1.ListDurableEventLogForTaskParams{
		Durabletaskid:         taskId,
		Durabletaskinsertedat: taskInsertedAt,
		Tenantid:              tenantId,
		Eventlogoffset:        offset,
		Eventloglimit:         limit,
	})
}

// operatorStepChildrenSkipCompletionMatch reports whether the tenant's operator step children may
// be spawned without a completion match. Until every engine pod satisfies entries directly, a pod
// that still resolves completions through matching would otherwise never finish such a step, so
// the match is kept unless SERVER_CHILD_RUN_DIRECT_SPAWN is on or the tenant is entitled, and kept
// on a lookup error.
//
// Every caller is inside a transaction, so the entitlement is read on tx rather than on a second
// pooled connection.
func (r *sharedRepository) operatorStepChildrenSkipCompletionMatch(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID) bool {
	if r.childRunDirectSpawn {
		return true
	}

	if r.entitlements == nil {
		return false
	}

	entitled, err := r.entitlements.hasEntitlementTx(ctx, tx, tenantId, EntitlementOperatorStepDirectCompletion)

	if err != nil {
		r.l.Error().Ctx(ctx).Err(err).Msgf("could not read the operator step direct completion entitlement for tenant %s, keeping the completion match", tenantId)
		return false
	}

	return entitled
}

// OperatorStepChildCompletion is a DAG operator step child that reached a terminal state in the
// transaction that released it.
type OperatorStepChildCompletion struct {
	ReleasedTask *sqlcv1.ReleaseTasksRow
	OutputEvent  *TaskOutputEvent
}

// poorly named: besides operator step children (which share the orchestrator's run id), this covers
// a single-task child run and the orchestrator of an operator DAG child (which own their run id)
func IsOperatorStepChild(task *sqlcv1.ReleaseTasksRow) bool {
	return task.ParentTaskID.Valid &&
		task.ParentTaskInsertedAt.Valid &&
		task.ParentTaskExternalID != nil &&
		(*task.ParentTaskExternalID == task.WorkflowRunID || task.ExternalID == task.WorkflowRunID)
}

func isOperatorStepChild(parentTaskId pgtype.Int8, parentTaskInsertedAt pgtype.Timestamptz, parentTaskExternalId *uuid.UUID, workflowRunId uuid.UUID) bool {
	return parentTaskId.Valid &&
		parentTaskInsertedAt.Valid &&
		parentTaskExternalId != nil &&
		*parentTaskExternalId == workflowRunId
}

// with SERVER_CHILD_RUN_DIRECT_SPAWN and the entitlement flag off, children report through their completion match like they did before direct completion existed.
// there's a race condition around the flag being changed where a child that was spawned while the flag was on has no match
// (the flag was rolled back, or this process still has the old value cached after it was enabled), so we need to check if each
// child has a completion match and complete the ones without one directly, otherwise their orchestrator would never hear from them.
func (r *sharedRepository) operatorStepChildrenCompletingDirectly(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, completions []OperatorStepChildCompletion) ([]OperatorStepChildCompletion, error) {
	if len(completions) == 0 {
		return completions, nil
	}

	stepChildrenSkipMatch := r.operatorStepChildrenSkipCompletionMatch(ctx, tx, tenantId)
	childExternalIds := make([]string, 0, len(completions))

	// other children may have a match even with the flag on: they were spawned by an instance with the flag off
	for _, completion := range completions {
		task := completion.ReleasedTask

		if !stepChildrenSkipMatch || !isOperatorStepChild(task.ParentTaskID, task.ParentTaskInsertedAt, task.ParentTaskExternalID, task.WorkflowRunID) {
			childExternalIds = append(childExternalIds, task.ExternalID.String())
		}
	}

	if len(childExternalIds) == 0 {
		return completions, nil
	}

	completionConditions, err := r.queries.ListMatchConditionsForEventWithHint(ctx, tx, sqlcv1.ListMatchConditionsForEventWithHintParams{
		Tenantid:  tenantId,
		Eventtype: sqlcv1.V1EventTypeINTERNAL,
		Eventkeys: enumerables.Map(childExternalIds, func(string) string {
			return string(sqlcv1.V1TaskEventTypeCOMPLETED)
		}),
		Eventresourcehints: childExternalIds,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list completion matches for operator step children: %w", err)
	}

	childExternalIdsWithCompletionMatch := enumerables.ToSet(completionConditions, func(condition *sqlcv1.ListMatchConditionsForEventRow) string {
		return condition.EventResourceHint.String
	})

	return enumerables.Filter(completions, func(completion OperatorStepChildCompletion) bool {
		_, hasCompletionMatch := childExternalIdsWithCompletionMatch[completion.ReleasedTask.ExternalID.String()]
		return !hasCompletionMatch
	}), nil
}

// satisfyOperatorStepChildEntries marks the orchestrator's RUN log entries for the given step
// children satisfied in the same transaction that finalized the children, so operator steps never
// go through the match pipeline. Every unsatisfied entry naming the child is satisfied: a
// re-executed child keeps its task identity but gets a fresh entry on the new branch.
func (r *sharedRepository) satisfyOperatorStepChildEntries(ctx context.Context, tx sqlcv1.DBTX, payloadWrites sqlcv1.DBTX, tenantId uuid.UUID, completions []OperatorStepChildCompletion) ([]SatisfiedEntry, error) {
	if len(completions) == 0 {
		return nil, nil
	}

	ctx, span := telemetry.NewSpan(ctx, "satisfy-operator-step-child-entries")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "n_children", Value: len(completions)})

	lookupParams := sqlcv1.ListUnsatisfiedRunEntriesForChildTaskExternalIdsParams{
		Durabletaskids:         make([]int64, 0, len(completions)),
		Durabletaskinsertedats: make([]pgtype.Timestamptz, 0, len(completions)),
		Childtaskexternalids:   make([]uuid.UUID, 0, len(completions)),
	}

	completionByChildExternalId := make(map[uuid.UUID]OperatorStepChildCompletion, len(completions))

	for _, completion := range completions {
		task := completion.ReleasedTask

		completionByChildExternalId[task.ExternalID] = completion
		lookupParams.Durabletaskids = append(lookupParams.Durabletaskids, task.ParentTaskID.Int64)
		lookupParams.Durabletaskinsertedats = append(lookupParams.Durabletaskinsertedats, task.ParentTaskInsertedAt)
		lookupParams.Childtaskexternalids = append(lookupParams.Childtaskexternalids, task.ExternalID)
	}

	tenantIds := make([]uuid.UUID, len(lookupParams.Durabletaskids))
	for i := range tenantIds {
		tenantIds[i] = tenantId
	}

	parentTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(lookupParams.Durabletaskinsertedats)
	lookupParams.Mindurabletaskinsertedat = parentTaskInsertedAtBounds.Min
	lookupParams.Maxdurabletaskinsertedat = parentTaskInsertedAtBounds.Max

	// NOTE: need an explicit lock here to prevent segfault caused by Postgres bug, see this issue: https://github.com/hatchet-dev/hatchet/issues/5101
	_, err := r.queries.GetAndLockLogFilesWithBranchPoints(ctx, tx, sqlcv1.GetAndLockLogFilesWithBranchPointsParams{
		Durabletaskids:           lookupParams.Durabletaskids,
		Durabletaskinsertedats:   lookupParams.Durabletaskinsertedats,
		Tenantids:                tenantIds,
		Mindurabletaskinsertedat: lookupParams.Mindurabletaskinsertedat,
		Maxdurabletaskinsertedat: lookupParams.Maxdurabletaskinsertedat,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to lock durable event log files: %w", err)
	}

	unsatisfiedEntries, err := r.queries.ListUnsatisfiedRunEntriesForChildTaskExternalIds(ctx, tx, lookupParams)

	if err != nil {
		return nil, fmt.Errorf("failed to list unsatisfied run entries for operator step children: %w", err)
	}

	if len(unsatisfiedEntries) == 0 {
		return nil, nil
	}

	updateParams := sqlcv1.UpdateDurableEventLogEntriesSatisfiedParams{
		Durabletaskids:           make([]int64, 0, len(unsatisfiedEntries)),
		Durabletaskinsertedats:   make([]pgtype.Timestamptz, 0, len(unsatisfiedEntries)),
		Nodeids:                  make([]int64, 0, len(unsatisfiedEntries)),
		Branchids:                make([]int64, 0, len(unsatisfiedEntries)),
		Childtaskisfailures:      make([]bool, 0, len(unsatisfiedEntries)),
		Childtaskerrormessages:   make([]string, 0, len(unsatisfiedEntries)),
		Satisfiedkeys:            make([][]byte, 0, len(unsatisfiedEntries)),
		Mindurabletaskinsertedat: lookupParams.Mindurabletaskinsertedat,
		Maxdurabletaskinsertedat: lookupParams.Maxdurabletaskinsertedat,
	}

	for _, entry := range unsatisfiedEntries {
		completion := completionByChildExternalId[*entry.ChildTaskExternalID]
		isFailure, errorMessage := completion.OutputEvent.FailureForDurableEntry()

		updateParams.Durabletaskids = append(updateParams.Durabletaskids, entry.DurableTaskID)
		updateParams.Durabletaskinsertedats = append(updateParams.Durabletaskinsertedats, entry.DurableTaskInsertedAt)
		updateParams.Nodeids = append(updateParams.Nodeids, entry.NodeID)
		updateParams.Branchids = append(updateParams.Branchids, entry.BranchID)
		updateParams.Childtaskisfailures = append(updateParams.Childtaskisfailures, isFailure)
		updateParams.Childtaskerrormessages = append(updateParams.Childtaskerrormessages, errorMessage)
		updateParams.Satisfiedkeys = append(updateParams.Satisfiedkeys, nil)
	}

	satisfiedRows, err := r.queries.UpdateDurableEventLogEntriesSatisfied(ctx, tx, updateParams)

	if err != nil {
		return nil, fmt.Errorf("failed to satisfy run entries for operator step children: %w", err)
	}

	satisfiedEntries := make([]SatisfiedEntry, 0, len(satisfiedRows))
	payloadsToStore := make([]StorePayloadOpts, 0, len(satisfiedRows))

	for _, row := range satisfiedRows {
		if row.ChildTaskExternalID == nil {
			continue
		}

		completion, ok := completionByChildExternalId[*row.ChildTaskExternalID]

		if !ok {
			continue
		}

		task := completion.ReleasedTask
		isFailure, errorMessage := completion.OutputEvent.FailureForDurableEntry()
		output := completion.OutputEvent.Output

		if len(output) > 0 {
			payloadsToStore = append(payloadsToStore, PayloadRef[DurableEventLogEntryResultDataShape]{
				Id:         row.ID,
				InsertedAt: row.InsertedAt,
				ExternalId: row.ResultPayloadExternalID,
				TenantId:   tenantId,
			}.StoreOpts(NewPayload[DurableEventLogEntryResultDataShape](output)))
		}

		var errorMessagePtr *string
		if isFailure {
			errorMessagePtr = &errorMessage
		}

		satisfiedEntries = append(satisfiedEntries, SatisfiedEntry{
			DurableTaskExternalId: *task.ParentTaskExternalID,
			DurableTaskId:         row.DurableTaskID,
			DurableTaskInsertedAt: row.DurableTaskInsertedAt,
			NodeId:                row.NodeID,
			BranchId:              row.BranchID,
			Data:                  output,
			ChildTaskIsFailure:    isFailure,
			ChildTaskErrorMessage: errorMessagePtr,
			InvocationCount:       row.InvocationCount,
			SatisfiedOrder:        satisfiedOrderPtr(row.SatisfiedOrder),
		})
	}

	if len(payloadsToStore) > 0 {
		if err := r.payloadStore.Store(ctx, payloadWrites, payloadsToStore...); err != nil {
			return nil, fmt.Errorf("failed to store result payloads for operator step children: %w", err)
		}
	}

	return satisfiedEntries, nil
}

// ListDurableEventLogStagesOpts selects a durable task's log, the branch to read (nil means the
// latest one), and a page of stages counted from the start of that branch.
type ListDurableEventLogStagesOpts struct {
	TenantId       uuid.UUID
	TaskId         int64
	TaskInsertedAt pgtype.Timestamptz
	BranchId       *int64
	StageOffset    int64
	StageLimit     int64
}

// DurableEventLogStages is one page of a branch's stages. Nodes come one row per node, ordered by
// stage; TotalStages counts the whole branch so callers can page.
type DurableEventLogStages struct {
	LatestBranchId int64
	BranchId       int64
	TotalStages    int64
	BranchPoints   []*sqlcv1.ListDurableEventLogBranchPointsRow
	Nodes          []*sqlcv1.ListDurableEventLogStagesRow
}

// ErrUnknownDurableBranch is returned when the requested branch is not part of the log.
var ErrUnknownDurableBranch = errors.New("unknown durable event log branch")

func (r *durableEventsRepository) ListDurableEventLogStages(ctx context.Context, opts ListDurableEventLogStagesOpts) (*DurableEventLogStages, error) {
	db := r.pool.ForTenant(opts.TenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-durable-event-log-stages")
	defer span.End()

	files, err := r.queries.GetDurableTaskLogFiles(ctx, db, sqlcv1.GetDurableTaskLogFilesParams{
		Durabletaskids:           []int64{opts.TaskId},
		Durabletaskinsertedats:   []pgtype.Timestamptz{opts.TaskInsertedAt},
		Tenantids:                []uuid.UUID{opts.TenantId},
		Mindurabletaskinsertedat: opts.TaskInsertedAt,
		Maxdurabletaskinsertedat: opts.TaskInsertedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get durable event log file: %w", err)
	}

	// The log file is created when the task is first invoked, so a task still queued has an
	// empty log rather than a missing one.
	if len(files) == 0 {
		if opts.BranchId != nil {
			return nil, ErrUnknownDurableBranch
		}

		return &DurableEventLogStages{}, nil
	}

	result := &DurableEventLogStages{
		LatestBranchId: files[0].LatestBranchID,
		BranchId:       files[0].LatestBranchID,
	}

	if opts.BranchId != nil {
		result.BranchId = *opts.BranchId
	}

	result.BranchPoints, err = r.queries.ListDurableEventLogBranchPoints(ctx, db, sqlcv1.ListDurableEventLogBranchPointsParams{
		Durabletaskid:         opts.TaskId,
		Durabletaskinsertedat: opts.TaskInsertedAt,
		Tenantid:              opts.TenantId,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list durable event log branch points: %w", err)
	}

	path, err := durableBranchPath(result.BranchId, result.LatestBranchId, result.BranchPoints)
	if err != nil {
		return nil, err
	}

	params := sqlcv1.ListDurableEventLogStagesParams{
		Stageoffset:           opts.StageOffset,
		Stageend:              opts.StageOffset + opts.StageLimit,
		Durabletaskid:         opts.TaskId,
		Durabletaskinsertedat: opts.TaskInsertedAt,
		Tenantid:              opts.TenantId,
	}

	for _, seg := range path {
		params.Pathbranchids = append(params.Pathbranchids, seg.branchId)
		params.Pathfromnodeids = append(params.Pathfromnodeids, seg.fromNodeId)
		params.Pathtonodeids = append(params.Pathtonodeids, seg.toNodeId)
	}

	result.Nodes, err = r.queries.ListDurableEventLogStages(ctx, db, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list durable event log stages: %w", err)
	}

	if len(result.Nodes) > 0 {
		result.TotalStages = result.Nodes[0].TotalStages
		return result, nil
	}

	// The total rides on every row, so a page past the end has nowhere to carry it. Asking for
	// the first stage alone recovers it; only out-of-range requests pay for the second scan.
	if opts.StageOffset > 0 {
		params.Stageoffset = 0
		params.Stageend = 1

		first, err := r.queries.ListDurableEventLogStages(ctx, db, params)
		if err != nil {
			return nil, fmt.Errorf("failed to count durable event log stages: %w", err)
		}

		if len(first) > 0 {
			result.TotalStages = first[0].TotalStages
		}
	}

	return result, nil
}

type durableBranchSegment struct {
	branchId   int64
	fromNodeId int64
	// Exclusive. math.MaxInt64 stands in for "open-ended" so the SQL side can compare without
	// handling NULLs inside an UNNEST of a BIGINT[].
	toNodeId int64
}

// durableBranchPath returns the node range each ancestor contributes to branchId's log. It
// applies resolveBranchForNode's rule rather than "up to where the child forked", because that is
// the entry the engine reads on replay, and the two disagree when a branch forks earlier than its
// parent did.
func durableBranchPath(branchId, latestBranchId int64, branchPoints []*sqlcv1.ListDurableEventLogBranchPointsRow) ([]durableBranchSegment, error) {
	if branchId < 1 || branchId > latestBranchId {
		return nil, ErrUnknownDurableBranch
	}

	byNext := make(map[int64]*sqlcv1.ListDurableEventLogBranchPointsRow, len(branchPoints))
	for _, bp := range branchPoints {
		byNext[bp.NextBranchID] = bp
	}

	path := make([]durableBranchSegment, 0, 1)
	curr := branchId
	reachedRoot := false

	// Bounded by the number of branch points: a corrupted cycle must not hang the request.
	for range len(branchPoints) + 1 {
		bp, ok := byNext[curr]
		if !ok {
			path = append(path, durableBranchSegment{branchId: curr})
			reachedRoot = true
			break
		}

		path = append(path, durableBranchSegment{branchId: curr, fromNodeId: bp.FirstNodeIDInNewBranch})
		curr = bp.ParentBranchID
	}

	if !reachedRoot {
		return nil, fmt.Errorf("durable event log branch points form a cycle at branch %d", curr)
	}

	sort.Slice(path, func(i, j int) bool {
		if path[i].fromNodeId != path[j].fromNodeId {
			return path[i].fromNodeId < path[j].fromNodeId
		}
		return path[i].branchId < path[j].branchId
	})

	for i := range path {
		if i+1 < len(path) {
			path[i].toNodeId = path[i+1].fromNodeId
		} else {
			path[i].toNodeId = math.MaxInt64
		}
	}

	return path, nil
}
