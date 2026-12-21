package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/client"
	"github.com/hatchet-dev/hatchet/pkg/client/create"
	"github.com/hatchet-dev/hatchet/pkg/client/types"
	clientconfig "github.com/hatchet-dev/hatchet/pkg/config/client"
	"github.com/hatchet-dev/hatchet/pkg/worker/condition"
)

type HatchetWorkerContext interface {
	context.Context

	SetContext(ctx context.Context)

	GetContext() context.Context

	ID() string

	GetLabels() map[string]interface{}

	UpsertLabels(labels map[string]interface{}) error

	HasWorkflow(workflowName string) bool
}

type HatchetContext interface {
	context.Context

	// SetContext replaces the underlying context.Context, for example to attach a deadline.
	SetContext(ctx context.Context)

	// GetContext returns the underlying context.Context.
	GetContext() context.Context

	// Worker returns the worker executing the task, which exposes its ID, labels, and
	// registered workflows.
	Worker() HatchetWorkerContext

	// StepOutput decodes the output of the named upstream step into target, which must
	// be a pointer. Prefer ParentOutput, which takes a task reference instead of a name.
	StepOutput(step string, target interface{}) error

	// TriggerDataKeys lists the keys available to TriggerData.
	TriggerDataKeys() []string

	// TriggerData decodes the payload of a matched trigger condition (such as a wait-for
	// event) into target, which must be a pointer.
	TriggerData(key string, target interface{}) error

	// StepRunErrors returns the errors of upstream task runs, keyed by task name.
	// Intended for use in an on-failure task.
	StepRunErrors() map[string]string

	// TriggeredByEvent reports whether the current run was triggered by an event.
	TriggeredByEvent() bool

	// WorkflowInput decodes the workflow input into target, which must be a pointer.
	// Prefer the typed input argument passed to the task function.
	WorkflowInput(target interface{}) error

	// BatchInputInto decodes the buffered items of a batch task's START_BATCH action into
	// target, which must be a pointer. The decoded value is a map keyed by each buffered
	// item's task run external id.
	BatchInputInto(target interface{}) error

	// UserData decodes the user data attached to the step into target, which must be a
	// pointer.
	UserData(target interface{}) error

	// AdditionalMetadata returns the additional metadata sent with the current run.
	AdditionalMetadata() map[string]string

	// StepName returns the name of the currently running task.
	StepName() string

	// StepRunId returns the ID of the current task run.
	StepRunId() string

	// StepId returns the ID of the step (the task declaration, not the run).
	StepId() string

	// WorkflowRunId returns the ID of the current workflow run.
	WorkflowRunId() string

	// WorkflowId returns the ID of the workflow this task belongs to, or nil if unknown.
	WorkflowId() *string

	// WorkflowVersionId returns the ID of the workflow version this task belongs to, or
	// nil if unknown.
	WorkflowVersionId() *string

	// Log sends a log line to the Hatchet API for the current task run.
	Log(message string)

	// StreamEvent sends a raw stream event for the current task run, which separate
	// consumers can subscribe to.
	StreamEvent(message []byte)

	// PutStream sends a stream event for the current task run, which separate consumers
	// can subscribe to.
	PutStream(message string)

	// SpawnWorkflow triggers a child workflow run from within the current task. Prefer
	// passing this context to a workflow's Run method, which spawns a child run
	// automatically.
	SpawnWorkflow(workflowName string, input any, opts *SpawnWorkflowOpts) (*client.Workflow, error)

	// SpawnWorkflows triggers multiple child workflow runs from within the current task.
	SpawnWorkflows(childWorkflows []*SpawnWorkflowsOpts) ([]*client.Workflow, error)

	// ReleaseSlot manually releases the worker slot held by the current task run to free
	// up capacity. Advanced feature; use with caution.
	ReleaseSlot() error

	// RefreshTimeout extends the execution timeout of the current task run by the given
	// duration string, such as "5m".
	RefreshTimeout(incrementTimeoutBy string) error

	// PauseRateLimit keeps queued runs that use the rate limit key from starting until the given time.
	// It returns the time the key is paused until.
	PauseRateLimit(key string, until time.Time) (time.Time, error)

	// RetryCount returns the number of times the current task run has been retried.
	RetryCount() int

	// ParentOutput decodes the output of a parent task into output, which must be a
	// pointer. Pass the task reference returned by NewTask, or a standalone task to
	// refer to its task in a dynamic DAG.
	ParentOutput(parent create.NamedTask, output interface{}) error

	// WasSkipped reports whether the given parent task was skipped. A standalone task
	// refers to its task in a dynamic DAG.
	WasSkipped(parent create.NamedTask) bool

	// TenantId returns the ID of the tenant the run is executing in.
	TenantId() string

	// WorkerId returns the ID of the worker executing the task.
	WorkerId() string

	// ActionId returns the action ID of the currently running task.
	ActionId() string

	// DurableTaskInvocationCount returns the invocation count for durable task replay tracking.
	// Returns 0 if not set (non-durable tasks).
	DurableTaskInvocationCount() int32

	client() client.Client

	action() *client.Action

	// CurChildIndex returns the index that will be assigned to the next spawned child
	// workflow. For internal use by the SDK's child workflow bookkeeping.
	CurChildIndex() int
	// IncChildIndex increments the child workflow index. For internal use by the SDK's
	// child workflow bookkeeping.
	IncChildIndex()

	// Priority returns the priority the current run was triggered with.
	Priority() int32

	// FilterPayload returns the payload of the event filter that matched, if the run was
	// triggered through a filter.
	FilterPayload() map[string]interface{}

	// ParentWorkflowRunId returns the workflow run ID of the parent run, if this run was
	// spawned as a child workflow.
	ParentWorkflowRunId() *string

	// ChildIndex returns the index of this run among its parent's child workflow runs,
	// if applicable.
	ChildIndex() *int32

	// ChildKey returns the deduplication key this run was spawned with, if applicable.
	ChildKey() *string

	// TriggeringEventId returns the ID of the event that triggered this run, if it was
	// triggered by an event.
	TriggeringEventId() *string

	// TriggeringEventKey returns the key of the event that triggered this run, if it was
	// triggered by an event.
	TriggeringEventKey() *string
}

// DurableEvictionHook observes waiting state transitions for a durable run so an
// eviction manager can decide when to evict a waiting run. Implementations must be
// safe for concurrent use. Kinds used by the SDK: "wait_for", "sleep", "wait_for_event",
// "spawn_child".
type DurableEvictionHook interface {
	// MarkWaiting signals that the run identified by key has entered a waiting state.
	// waitKind describes what the run is waiting on; resourceID is an opaque identifier
	// (e.g. signal key, event key, child workflow name) useful for logging.
	MarkWaiting(key, waitKind, resourceID string)

	// MarkActive signals that the run identified by key has exited a waiting state.
	// It is reference-counted against MarkWaiting calls with the same key.
	MarkActive(key string)
}

// SetContextDurableHooks attaches eviction and durable-task infrastructure to ctx.
// Pass nil hook and nil listener to clear. Intended for internal SDK use only.
func SetContextDurableHooks(ctx HatchetContext, hook DurableEvictionHook, listener *client.DurableTaskListener, supportsEviction bool) {
	type durableSetter interface {
		SetDurableEvictionHook(hook DurableEvictionHook)
		SetDurableTaskListener(listener *client.DurableTaskListener, supportsEviction bool)
	}
	if s, ok := ctx.(durableSetter); ok {
		s.SetDurableEvictionHook(hook)
		s.SetDurableTaskListener(listener, supportsEviction)
	}
}

// PayloadDecoder decodes a payload a task reads (a parent task's output or the payload of a durable wait) into
// target, which must be a pointer. The Go SDK uses it to decrypt encrypted payloads.
type PayloadDecoder func(payload any, target any) error

// SetContextPayloadDecoder sets the decoder ParentOutput, StepOutput, and durable wait results use instead of
// plain JSON decoding. Intended for internal SDK use only.
func SetContextPayloadDecoder(ctx HatchetContext, decodePayload PayloadDecoder) {
	if h, ok := ctx.(interface{ setPayloadDecoder(PayloadDecoder) }); ok {
		h.setPayloadDecoder(decodePayload)
	}
}

// Deprecated: TriggeredBy is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type TriggeredBy string

// Deprecated: These constants are part of the legacy v0 workflow definition system.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead. Migration guide: https://docs.hatchet.run/home/migration-guide-go
const (
	TriggeredByEvent    TriggeredBy = "event"
	TriggeredByCron     TriggeredBy = "cron"
	TriggeredBySchedule TriggeredBy = "schedule"
)

// Deprecated: JobRunLookupData is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type JobRunLookupData struct {
	Input       map[string]interface{} `json:"input"`
	TriggeredBy TriggeredBy            `json:"triggered_by"`
	Steps       map[string]StepData    `json:"steps,omitempty"`
}

// Deprecated: StepRunData is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type StepRunData struct {
	Input              map[string]interface{}            `json:"input"`
	TriggeredBy        TriggeredBy                       `json:"triggered_by"`
	Parents            map[string]StepData               `json:"parents"`
	Triggers           map[string]map[string]interface{} `json:"triggers,omitempty"`
	AdditionalMetadata map[string]string                 `json:"additional_metadata"`
	UserData           map[string]interface{}            `json:"user_data"`
	StepRunErrors      map[string]string                 `json:"step_run_errors,omitempty"`
}

// Deprecated: StepData is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type StepData map[string]interface{}

type hatchetContext struct {
	context.Context

	w *hatchetWorkerContext

	a        *client.Action
	stepData *StepRunData
	c        client.Client
	l        *zerolog.Logger

	i       int
	indexMu sync.Mutex

	streamEventIndex   int64
	streamEventIndexMu sync.Mutex

	evictionHook   DurableEvictionHook
	evictionHookMu sync.RWMutex

	durableTaskListener      *client.DurableTaskListener
	durableEvictionSupported bool
	durableTaskListenerMu    sync.RWMutex

	decodePayload PayloadDecoder
}

type hatchetWorkerContext struct {
	context.Context
	id     *string
	worker *Worker
}

func newHatchetContext(
	ctx context.Context,
	action *client.Action,
	client client.Client,
	l *zerolog.Logger,
	w *Worker,
) (HatchetContext, error) {
	c := &hatchetContext{
		Context: ctx,
		a:       action,
		c:       client,
		l:       l,
		w: &hatchetWorkerContext{
			Context: ctx,
			id:      w.id,
			worker:  w,
		},
	}

	if action.GetGroupKeyRunId != "" {
		err := c.populateStepDataForGroupKeyRun()

		if err != nil {
			return nil, err
		}
	} else {
		err := c.populateStepData()

		if err != nil {
			return nil, err
		}
	}

	return c, nil
}

func (h *hatchetContext) client() client.Client {
	return h.c
}

func (h *hatchetContext) action() *client.Action {
	return h.a
}

func (h *hatchetContext) TenantId() string {
	return h.a.TenantId
}

func (h *hatchetContext) WorkerId() string {
	return h.a.WorkerId
}

func (h *hatchetContext) ActionId() string {
	return h.a.ActionId
}

func (h *hatchetContext) Worker() HatchetWorkerContext {
	return h.w
}

func (h *hatchetContext) SetContext(ctx context.Context) {
	h.Context = ctx
}

func (h *hatchetContext) GetContext() context.Context {
	return h.Context
}

func (h *hatchetContext) setPayloadDecoder(decodePayload PayloadDecoder) {
	h.decodePayload = decodePayload
}

func (h *hatchetContext) decodePayloadInto(payload map[string]interface{}, target interface{}) error {
	if h.decodePayload == nil {
		return toTarget(payload, target)
	}

	return h.decodePayload(payload, target)
}

func (h *hatchetContext) StepOutput(step string, target interface{}) error {
	if val, ok := h.stepData.Parents[step]; ok {
		return h.decodePayloadInto(val, target)
	}

	return fmt.Errorf("step %s not found in action payload", step)
}

func (h *hatchetContext) TriggerDataKeys() []string {
	keys := make([]string, 0, len(h.stepData.Triggers))

	for k := range h.stepData.Triggers {
		keys = append(keys, k)
	}

	return keys
}

func (h *hatchetContext) TriggerData(key string, target interface{}) error {
	if val, ok := h.stepData.Triggers[key]; ok {
		return toTarget(val, target)
	}

	return fmt.Errorf("trigger %s not found in action payload", key)
}

// parentTaskName returns the name a parent's output is stored under. A standalone task's GetName is
// its workflow name, which includes the client's namespace, so it reports its task name separately.
func parentTaskName(parent create.NamedTask) string {
	if standaloneTask, ok := parent.(interface{ GetTaskName() string }); ok {
		return standaloneTask.GetTaskName()
	}

	return parent.GetName()
}

func (h *hatchetContext) ParentOutput(parent create.NamedTask, output interface{}) error {
	stepName := parentTaskName(parent)

	if val, ok := h.stepData.Parents[stepName]; ok {
		return h.decodePayloadInto(val, output)
	}

	return fmt.Errorf("parent %s not found in action payload", stepName)
}

func (h *hatchetContext) WasSkipped(parent create.NamedTask) bool {
	stepName := parentTaskName(parent)

	if val, ok := h.stepData.Parents[stepName]; ok {
		if skipped, ok := val["skipped"]; ok {
			if skippedBool, ok := skipped.(bool); ok {
				return skippedBool
			}
		}
	}

	return false
}

// Deprecated: TriggeredByEvent is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) TriggeredByEvent() bool {
	return h.stepData.TriggeredBy == TriggeredByEvent
}

// Deprecated: WorkflowInput is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) WorkflowInput(target interface{}) error {
	return toTarget(h.stepData.Input, target)
}

// BatchInputInto decodes the buffered items of a batch task's START_BATCH action into
// target, which must be a pointer. The decoded value is a map keyed by each buffered
// item's task run external id.
func (h *hatchetContext) BatchInputInto(target interface{}) error {
	inputMap := make(map[string]interface{}, len(h.a.BatchItems))

	for id, item := range h.a.BatchItems {
		inputMap[id] = item.Payload.Input
	}

	return toTarget(inputMap, target)
}

// Deprecated: StepRunErrors is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) StepRunErrors() map[string]string {
	errors := h.stepData.StepRunErrors

	if len(errors) == 0 {
		h.l.Error().Msg("No step run errors found. `ctx.StepRunErrors` is intended to be run in an on-failure step, and will only work on engine versions more recent than v0.53.10")
	}

	return errors
}

// Deprecated: UserData is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) UserData(target interface{}) error {
	return toTarget(h.stepData.UserData, target)
}

// Deprecated: FilterPayload is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) FilterPayload() map[string]interface{} {
	payload := h.stepData.Triggers["filter_payload"]

	return payload
}

// Deprecated: AdditionalMetadata is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) AdditionalMetadata() map[string]string {
	return h.stepData.AdditionalMetadata
}

// Deprecated: StepName is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) StepName() string {
	return h.a.StepName
}

// Deprecated: StepRunId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) StepRunId() string {
	return h.a.StepRunId
}

// Deprecated: StepId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) StepId() string {
	return h.a.StepId
}

func (h *hatchetContext) DurableTaskInvocationCount() int32 {
	if h.a.DurableTaskInvocationCount != nil {
		return *h.a.DurableTaskInvocationCount
	}
	return 0
}

func (h *hatchetContext) SetDurableEvictionHook(hook DurableEvictionHook) {
	h.evictionHookMu.Lock()
	defer h.evictionHookMu.Unlock()
	h.evictionHook = hook
}

func (h *hatchetContext) DurableEvictionHook() DurableEvictionHook {
	h.evictionHookMu.RLock()
	defer h.evictionHookMu.RUnlock()
	return h.evictionHook
}

func (h *hatchetContext) SetDurableTaskListener(listener *client.DurableTaskListener, supportsEviction bool) {
	h.durableTaskListenerMu.Lock()
	defer h.durableTaskListenerMu.Unlock()
	h.durableTaskListener = listener
	h.durableEvictionSupported = supportsEviction
}

func (h *hatchetContext) DurableTaskListener() *client.DurableTaskListener {
	h.durableTaskListenerMu.RLock()
	defer h.durableTaskListenerMu.RUnlock()
	return h.durableTaskListener
}

func (h *hatchetContext) DurableEvictionSupported() bool {
	h.durableTaskListenerMu.RLock()
	defer h.durableTaskListenerMu.RUnlock()
	return h.durableEvictionSupported
}

// Deprecated: WorkflowRunId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) WorkflowRunId() string {
	return h.a.WorkflowRunId
}

// Deprecated: WorkflowId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) WorkflowId() *string {
	return h.a.WorkflowId
}

// Deprecated: WorkflowVersionId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) WorkflowVersionId() *string {
	return h.a.WorkflowVersionId
}

// Deprecated: Log is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) Log(message string) {
	infoLevel := "INFO"

	runes := []rune(message)

	if len(runes) > 10_000 {
		h.l.Warn().Msg("log message is too long, truncating to the first 10,000 characters")
		message = string(runes[:10_000])
	}

	stepRunId := h.a.StepRunId
	retryCount := h.a.RetryCount
	createdAt := timestamppb.Now()

	go func() {
		const maxRetries = 3
		baseDelay := 100 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		var err error

		for attempt := range maxRetries + 1 {
			if attempt > 0 {
				delay := baseDelay * time.Duration(1<<(attempt-1))

				select {
				case <-ctx.Done():
					h.l.Warn().Err(err).Msg("log delivery timed out, abandoning")
					return
				case <-time.After(delay):
				}
			}

			err = h.c.Event().PutLogWithTimestamp(ctx, stepRunId, message, &infoLevel, &retryCount, createdAt)
			if err == nil {
				return
			}

			h.l.Warn().Err(err).Msgf("failed to put log (attempt %d/%d)", attempt+1, maxRetries+1)
		}

		h.l.Err(err).Msg("could not put log after all retries")
	}()
}

// Deprecated: ReleaseSlot is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) ReleaseSlot() error {
	err := h.c.Dispatcher().ReleaseSlot(h, h.a.StepRunId)

	if err != nil {
		return fmt.Errorf("failed to release slot: %w", err)
	}

	return nil
}

// Deprecated: RefreshTimeout is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) RefreshTimeout(incrementTimeoutBy string) error {
	err := h.c.Dispatcher().RefreshTimeout(h, h.a.StepRunId, incrementTimeoutBy)

	if err != nil {
		return fmt.Errorf("failed to refresh timeout: %w", err)
	}

	return nil
}

func (h *hatchetContext) PauseRateLimit(key string, until time.Time) (time.Time, error) {
	pausedUntil, err := h.c.Admin().PauseRateLimit(h, key, until)

	if err != nil {
		return time.Time{}, fmt.Errorf("failed to pause rate limit: %w", err)
	}

	return pausedUntil, nil
}

// Deprecated: StreamEvent is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) StreamEvent(message []byte) {
	h.streamEventIndexMu.Lock()
	currentIndex := h.streamEventIndex
	h.streamEventIndex++
	h.streamEventIndexMu.Unlock()

	err := h.c.Event().PutStreamEvent(h, h.a.StepRunId, message, client.WithStreamEventIndex(currentIndex))

	if err != nil {
		h.l.Err(err).Msg("could not put stream event")
	}
}

// Deprecated: PutStream is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) PutStream(message string) {
	h.StreamEvent([]byte(message))
}

// Deprecated: RetryCount is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) RetryCount() int {
	return int(h.a.RetryCount)
}

// Deprecated: CurChildIndex is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) CurChildIndex() int {
	h.indexMu.Lock()
	defer h.indexMu.Unlock()

	return h.i
}

// Deprecated: NextChildIndex is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) NextChildIndex() int {
	h.indexMu.Lock()
	defer h.indexMu.Unlock()

	childIndex := h.i
	h.i++
	return childIndex
}

// Deprecated: IncChildIndex is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) IncChildIndex() {
	h.indexMu.Lock()
	h.i++
	h.indexMu.Unlock()
}

// Deprecated: SpawnWorkflowOpts is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type SpawnWorkflowOpts struct {
	Key                 *string
	Sticky              *bool
	AdditionalMetadata  *map[string]string
	Priority            *int32
	DesiredWorkerLabels map[string]*types.DesiredWorkerLabel
}

func (h *hatchetContext) saveOrLoadListener() (*client.WorkflowRunsListener, error) {
	return h.client().Subscribe().SubscribeToWorkflowRunEvents(h)
}

// injectTraceparent serializes the current span's W3C traceparent from ctx
// into the AdditionalMetadata map so child workflows inherit the trace.
func injectTraceparent(ctx context.Context, meta *map[string]string) *map[string]string {
	propagator := propagation.TraceContext{}
	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)

	tp, ok := carrier["traceparent"]
	if !ok || tp == "" {
		return meta
	}

	if meta == nil {
		m := map[string]string{"traceparent": tp}
		return &m
	}

	(*meta)["traceparent"] = tp
	return meta
}

// Deprecated: SpawnWorkflow is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) SpawnWorkflow(workflowName string, input any, opts *SpawnWorkflowOpts) (*client.Workflow, error) {
	if opts == nil {
		opts = &SpawnWorkflowOpts{}
	}

	// Only inject traceparent if the caller hasn't already set one (e.g. the
	// new Go SDK's RunNoWait injects a traceparent pointing to its own
	// hatchet.run_workflow span, which must not be overwritten).
	if opts.AdditionalMetadata == nil || (*opts.AdditionalMetadata)["traceparent"] == "" {
		opts.AdditionalMetadata = injectTraceparent(h.GetContext(), opts.AdditionalMetadata)
	}

	var desiredWorker *string

	if opts.Sticky != nil {
		if _, exists := h.w.worker.registered_workflows[workflowName]; !exists {
			return nil, fmt.Errorf("cannot run with sticky: workflow %s is not registered on this worker", workflowName)
		}

		desiredWorker = h.w.id
	}

	listener, err := h.saveOrLoadListener()

	if err != nil {
		return nil, err
	}

	if ns := h.client().Namespace(); ns != "" && !strings.HasPrefix(workflowName, ns) {
		workflowName = fmt.Sprintf("%s%s", ns, workflowName)
	}

	h.indexMu.Lock()
	childIndex := h.i
	h.i++
	h.indexMu.Unlock()

	workflowRunId, err := h.client().Admin().RunChildWorkflow(
		workflowName,
		input,
		&client.ChildWorkflowOpts{
			ParentId:            h.WorkflowRunId(),
			ParentTaskRunId:     h.StepRunId(),
			ChildIndex:          childIndex,
			ChildKey:            opts.Key,
			DesiredWorkerId:     desiredWorker,
			AdditionalMetadata:  opts.AdditionalMetadata,
			Priority:            opts.Priority,
			DesiredWorkerLabels: opts.DesiredWorkerLabels,
		},
	)

	if err != nil {
		return nil, fmt.Errorf("failed to spawn workflow: %w", err)
	}

	return client.NewWorkflow(workflowRunId, listener), nil
}

// Deprecated: SpawnWorkflowsOpts is an internal type used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
type SpawnWorkflowsOpts struct {
	WorkflowName        string
	Input               any
	Key                 *string
	Sticky              *bool
	Priority            *int32
	AdditionalMetadata  *map[string]string
	DesiredWorkerLabels map[string]*types.DesiredWorkerLabel
}

// Deprecated: SpawnWorkflows is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) SpawnWorkflows(childWorkflows []*SpawnWorkflowsOpts) ([]*client.Workflow, error) {

	triggerWorkflows := make([]*client.RunChildWorkflowsOpts, len(childWorkflows))
	listener, err := h.saveOrLoadListener()

	for i, c := range childWorkflows {
		if c.AdditionalMetadata == nil || (*c.AdditionalMetadata)["traceparent"] == "" {
			c.AdditionalMetadata = injectTraceparent(h.GetContext(), c.AdditionalMetadata)
		}

		var desiredWorker *string

		if c.Sticky != nil {
			if _, exists := h.w.worker.registered_workflows[c.WorkflowName]; !exists {
				return nil, fmt.Errorf("cannot run with sticky: workflow %s is not registered on this worker", c.WorkflowName)
			}

			desiredWorker = h.w.id
		}

		if err != nil {
			return nil, err
		}
		workflowName := c.WorkflowName

		if ns := h.client().Namespace(); ns != "" && !strings.HasPrefix(c.WorkflowName, ns) {
			workflowName = fmt.Sprintf("%s%s", ns, workflowName)
		}

		h.indexMu.Lock()
		childIndex := h.i
		h.i++
		h.indexMu.Unlock()

		triggerWorkflows[i] = &client.RunChildWorkflowsOpts{
			WorkflowName: workflowName,
			Input:        c.Input,
			Opts: &client.ChildWorkflowOpts{
				ParentId:            h.WorkflowRunId(),
				ParentTaskRunId:     h.StepRunId(),
				ChildIndex:          childIndex,
				ChildKey:            c.Key,
				DesiredWorkerId:     desiredWorker,
				AdditionalMetadata:  c.AdditionalMetadata,
				Priority:            c.Priority,
				DesiredWorkerLabels: c.DesiredWorkerLabels,
			},
		}
	}

	workflowRunIds, err := h.client().Admin().RunChildWorkflows(
		triggerWorkflows,
	)

	createdWorkflows := make([]*client.Workflow, len(workflowRunIds))

	for i, workflowRunId := range workflowRunIds {
		createdWorkflows[i] = client.NewWorkflow(workflowRunId, listener)
	}

	if err != nil {
		return createdWorkflows, fmt.Errorf("failed to spawn workflow: %w", err)
	}

	return createdWorkflows, nil
}

// Deprecated: ChildIndex is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) ChildIndex() *int32 {
	return h.a.ChildIndex
}

// Deprecated: ChildKey is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) ChildKey() *string {
	return h.a.ChildKey
}

func (h *hatchetContext) TriggeringEventId() *string {
	return h.a.TriggeringEventExternalId
}

func (h *hatchetContext) TriggeringEventKey() *string {
	return h.a.TriggeringEventKey
}

// Deprecated: ParentWorkflowRunId is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) ParentWorkflowRunId() *string {
	return h.a.ParentWorkflowRunId
}

// Deprecated: Priority is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) Priority() int32 {
	return h.a.Priority
}

func (h *hatchetContext) populateStepDataForGroupKeyRun() error {
	if h.stepData != nil {
		return nil
	}

	inputData := map[string]interface{}{}

	err := json.Unmarshal(h.a.ActionPayload, &inputData)

	if err != nil {
		return err
	}

	h.stepData = &StepRunData{
		Input: inputData,
	}

	return nil
}

func (h *hatchetContext) populateStepData() error {
	if h.stepData != nil {
		return nil
	}

	h.stepData = &StepRunData{}

	jsonBytes := h.a.ActionPayload

	if len(jsonBytes) == 0 {
		jsonBytes = []byte("{}")
	}

	err := json.Unmarshal(jsonBytes, h.stepData)

	if err != nil {
		return err
	}

	h.stepData.AdditionalMetadata = h.a.AdditionalMetadata

	return nil
}

func toTarget(data interface{}, target interface{}) error {
	dataBytes, err := json.Marshal(data)

	if err != nil {
		return err
	}

	err = json.Unmarshal(dataBytes, target)

	if err != nil {
		return err
	}

	return nil
}

// Deprecated: SetContext is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) SetContext(ctx context.Context) {
	wc.Context = ctx
}

// Deprecated: GetContext is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) GetContext() context.Context {
	return wc.Context
}

// Deprecated: ID is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) ID() string {
	if wc.id == nil {
		return ""
	}

	return *wc.id
}

// Deprecated: GetLabels is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) GetLabels() map[string]interface{} {
	return wc.worker.labels
}

// Deprecated: UpsertLabels is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) UpsertLabels(labels map[string]interface{}) error {

	if wc.id == nil {
		return fmt.Errorf("worker id is nil, cannot upsert labels (are on web worker?)")
	}

	err := wc.worker.client.Dispatcher().UpsertWorkerLabels(wc.Context, *wc.id, labels)

	if err != nil {
		return fmt.Errorf("failed to upsert labels: %w", err)
	}

	wc.worker.labels = labels
	return nil
}

// Deprecated: HasWorkflow is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (wc *hatchetWorkerContext) HasWorkflow(workflowName string) bool {
	return wc.worker.registered_workflows[workflowName]
}

type SingleWaitResult struct {
	*WaitResult

	key string
}

func newSingleWaitResult(key string, wr *WaitResult) *SingleWaitResult {
	return &SingleWaitResult{
		WaitResult: wr,
		key:        key,
	}
}

// Unmarshal decodes the matched event or condition payload into in, which must
// be a pointer. hatchet.EventInto is a convenience wrapper around it.
func (w *SingleWaitResult) Unmarshal(in interface{}) error {
	return w.WaitResult.Unmarshal(w.key, in)
}

type WaitResult struct {
	allResults    map[string]map[string][]map[string]interface{}
	decodePayload PayloadDecoder
}

func newWaitResult(dataBytes []byte, decodePayload PayloadDecoder) (*WaitResult, error) {
	var allResults map[string]map[string][]map[string]interface{}

	err := json.Unmarshal(dataBytes, &allResults)

	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal wait result: %w", err)
	}

	return &WaitResult{
		allResults:    allResults,
		decodePayload: decodePayload,
	}, nil
}

type ErrMarshalKeyNotFound struct {
	Key string
}

func (e ErrMarshalKeyNotFound) Error() string {
	return fmt.Sprintf("key %s not found", e.Key)
}

// Keys returns the readable keys of the conditions that produced this result,
// such as user event keys and "sleep:<duration>" entries.
func (w *WaitResult) Keys() []string {
	keys := make([]string, 0, len(w.allResults))

	for _, v := range w.allResults {
		for k2 := range v {
			keys = append(keys, k2)
		}
	}

	return keys
}

// Unmarshal decodes the payload matched for the given condition key into in,
// which must be a pointer.
func (w *WaitResult) Unmarshal(key string, in interface{}) error {
	eNotFound := ErrMarshalKeyNotFound{
		Key: key,
	}

	if w.allResults == nil {
		return eNotFound
	}

	for _, v := range w.allResults {
		if _, exists := v[key]; exists && len(v[key]) > 0 {
			if w.decodePayload != nil {
				if err := w.decodePayload(v[key][0], in); err != nil {
					return fmt.Errorf("failed to unmarshal data: %w", err)
				}

				return nil
			}

			data, err := json.Marshal(v[key][0])

			if err != nil {
				return fmt.Errorf("failed to marshal data: %w", err)
			}

			err = json.Unmarshal(data, in)

			if err != nil {
				return fmt.Errorf("failed to unmarshal data: %w", err)
			}

			return nil
		}
	}

	return nil
}

// DurableHatchetContext extends HatchetContext with methods for durable tasks.
type DurableHatchetContext interface {
	HatchetContext

	// SleepFor pauses execution for the specified duration and returns after that time has elapsed.
	// Duration is "global" meaning it will wait in real time regardless of transient failures
	// like worker restarts.
	SleepFor(duration time.Duration) (*SingleWaitResult, error)

	// WaitForEvent pauses execution until the specified user event is received.
	// Options such as condition.WithEventScope and condition.WithConsiderEventsSince
	// can be used to scope the wait and match events pushed before the wait started.
	WaitForEvent(eventKey, expression string, opts ...condition.UserEventConditionOpt) (*SingleWaitResult, error)

	// WaitFor pauses execution until the specified conditions are met.
	// Conditions are "global" meaning they will wait in real time regardless of transient failures
	// like worker restarts.
	WaitFor(conditions condition.Condition) (*WaitResult, error)

	// Memo executes fn, JSON-serializes the result, and persists it via the engine's
	// durable event log. On replay, the cached payload is returned without re-executing
	// fn. Callers should json.Unmarshal the returned bytes into their concrete type.
	// If the engine does not support durable memoization, fn is executed and the result
	// is cached in process only (it will not survive replay).
	// The key must be unique within the task.
	Memo(key string, fn func() (any, error)) (json.RawMessage, error)

	// Now returns the current time, memoized via Memo so replays return the same value.
	Now() (time.Time, error)

	// InvocationCount returns the current invocation count for this durable task.
	// Increments each time the task is started (including after eviction/restore).
	InvocationCount() int32

	// SleepUntil sleeps until the specified absolute time. Combines Now() with SleepFor.
	SleepUntil(t time.Time) (*SingleWaitResult, error)
}

// durableHatchetContext implements the DurableHatchetContext interface.
type durableHatchetContext struct {
	*hatchetContext

	waitKeyCounterMu sync.Mutex
	waitKeyCounter   int

	invocationCount int32
	memoMu          sync.Mutex
	memoCache       map[string]json.RawMessage
}

// SleepFor implements the DurableHatchetContext.SleepFor method.
func (d *durableHatchetContext) SleepFor(duration time.Duration) (*SingleWaitResult, error) {
	c := condition.SleepCondition(duration)

	wr, err := d.waitFor(c, "sleep", c.Key())

	if err != nil {
		return nil, err
	}

	return newSingleWaitResult(c.Key(), wr), nil
}

// WaitForEvent implements the DurableHatchetContext.WaitForEvent method.
func (d *durableHatchetContext) WaitForEvent(eventKey, expression string, opts ...condition.UserEventConditionOpt) (*SingleWaitResult, error) {
	namespace := d.c.Namespace()
	eventKey = clientconfig.ApplyNamespace(eventKey, &namespace)
	wr, err := d.waitFor(condition.UserEventCondition(eventKey, expression, opts...), "wait_for_event", eventKey)

	if err != nil {
		return nil, err
	}

	return newSingleWaitResult(eventKey, wr), nil
}

// WaitFor implements the DurableHatchetContext.WaitFor method.
func (d *durableHatchetContext) WaitFor(conditions condition.Condition) (*WaitResult, error) {
	return d.waitFor(conditions, "wait_for", "")
}

func (d *durableHatchetContext) waitFor(conditions condition.Condition, waitKind, resourceID string) (*WaitResult, error) {
	tracer := otel.Tracer("github.com/hatchet-dev/hatchet/pkg/worker")
	_, span := tracer.Start(d.GetContext(), "hatchet.durable.wait_for",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("instrumentor", "hatchet"),
			attribute.String("hatchet.step_run_id", d.StepRunId()),
		),
	)
	defer span.End()

	// Increment wait key to ensure unique keys for multiple wait operations
	d.waitKeyCounterMu.Lock()
	d.waitKeyCounter++
	count := d.waitKeyCounter
	d.waitKeyCounterMu.Unlock()

	// TODO: MOVE SAVE OR LOAD DURABLE EVENT LISTENER TO THE CLIENT
	durableListener, err := d.saveOrLoadDurableEventListener()

	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// compose the durable event to listen for
	c := conditions.ToPB(v1.Action_CREATE)
	signalKey := fmt.Sprintf("signal-%d", count)

	if resourceID == "" {
		resourceID = signalKey
	}

	span.SetAttributes(attribute.String("hatchet.signal_key", signalKey))

	conditionsPB := &v1.DurableEventListenerConditions{
		SleepConditions:     c.SleepConditions,
		UserEventConditions: c.UserEventConditions,
	}

	if listener := d.DurableTaskListener(); listener != nil && d.DurableEvictionSupported() {
		if hook := d.DurableEvictionHook(); hook != nil {
			hook.MarkWaiting(d.StepRunId(), waitKind, resourceID)
			defer hook.MarkActive(d.StepRunId())
		}

		data, waitErr := listener.SendWaitForRequest(
			d.GetContext(),
			d.StepRunId(),
			d.invocationCount,
			conditionsPB,
			"",
		)
		if waitErr != nil {
			span.SetStatus(codes.Error, waitErr.Error())
			return nil, fmt.Errorf("failed to wait for durable event: %w", waitErr)
		}

		span.SetStatus(codes.Ok, "")
		return newWaitResult(data, d.decodePayload)
	}

	_, err = d.client().Dispatcher().RegisterDurableEvent(d, &v1.RegisterDurableEventRequest{
		TaskId:     d.StepRunId(),
		SignalKey:  signalKey,
		Conditions: conditionsPB,
	})

	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("failed to register durable event: %w", err)
	}

	resCh := make(chan []byte)

	err = durableListener.AddSignal(d.StepRunId(), signalKey, func(e client.DurableEvent) error {
		resCh <- e.Data

		return nil
	})

	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("failed to add signal: %w", err)
	}

	if hook := d.DurableEvictionHook(); hook != nil {
		hook.MarkWaiting(d.StepRunId(), waitKind, resourceID)
		defer hook.MarkActive(d.StepRunId())
	}

	var data []byte
	select {
	case data = <-resCh:
	case <-d.GetContext().Done():
		span.SetStatus(codes.Error, d.GetContext().Err().Error())
		return nil, d.GetContext().Err()
	}

	span.SetStatus(codes.Ok, "")
	return newWaitResult(data, d.decodePayload)
}

// Memo executes fn, JSON-serializes the result, and persists it via the engine's
// durable event log. On replay, the cached payload is returned without re-executing
// fn. Callers should json.Unmarshal the returned bytes into their concrete type.
//
// When the engine does not support durable memoization (or no listener is attached),
// the result is cached in process only and will be re-computed on a fresh task run.
func (d *durableHatchetContext) Memo(key string, fn func() (any, error)) (json.RawMessage, error) {
	d.memoMu.Lock()
	if d.memoCache == nil {
		d.memoCache = make(map[string]json.RawMessage)
	}
	if cached, ok := d.memoCache[key]; ok {
		d.memoMu.Unlock()
		return cached, nil
	}
	d.memoMu.Unlock()

	listener := d.DurableTaskListener()
	supportsEviction := d.DurableEvictionSupported()

	if listener != nil && supportsEviction {
		memoKey := []byte(key)
		ack, err := listener.SendMemoRequest(d.GetContext(), d.StepRunId(), d.invocationCount, memoKey)
		if err != nil {
			return nil, fmt.Errorf("failed to send memo request: %w", err)
		}

		if ack.MemoAlreadyExisted && len(ack.CachedPayload) > 0 {
			d.memoMu.Lock()
			d.memoCache[key] = ack.CachedPayload
			d.memoMu.Unlock()
			return ack.CachedPayload, nil
		}

		result, err := fn()
		if err != nil {
			return nil, err
		}
		payload, err := json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal memo result: %w", err)
		}

		if err := listener.SendMemoCompleted(d.GetContext(), ack.Ref, memoKey, payload); err != nil {
			return nil, fmt.Errorf("failed to send memo completion: %w", err)
		}

		d.memoMu.Lock()
		d.memoCache[key] = payload
		d.memoMu.Unlock()
		return payload, nil
	}

	// Engine does not support durable memoization; fall back to in-process cache.
	result, err := fn()
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal memo result: %w", err)
	}

	d.memoMu.Lock()
	d.memoCache[key] = payload
	d.memoMu.Unlock()
	return payload, nil
}

// Now returns the current time, memoized across replays via Memo.
func (d *durableHatchetContext) Now() (time.Time, error) {
	raw, err := d.Memo("__now__", func() (any, error) {
		return time.Now().UTC(), nil
	})
	if err != nil {
		return time.Time{}, err
	}
	var t time.Time
	if err := json.Unmarshal(raw, &t); err != nil {
		return time.Time{}, fmt.Errorf("failed to unmarshal memoized time: %w", err)
	}
	return t, nil
}

// InvocationCount returns the current invocation count for this durable task.
func (d *durableHatchetContext) InvocationCount() int32 {
	return d.invocationCount
}

// SetInvocationCount sets the invocation count (called by the runner when starting a durable task).
func (d *durableHatchetContext) SetInvocationCount(count int32) {
	d.invocationCount = count
}

// SleepUntil sleeps until the specified absolute time.
func (d *durableHatchetContext) SleepUntil(t time.Time) (*SingleWaitResult, error) {
	now, err := d.Now()
	if err != nil {
		return nil, err
	}
	duration := t.Sub(now)
	if duration <= 0 {
		return nil, nil
	}
	return d.SleepFor(duration)
}

func (d *durableHatchetContext) saveOrLoadDurableEventListener() (*client.DurableEventsListener, error) {
	return d.client().Subscribe().ListenForDurableEvents(context.Background())
}

// Deprecated: NewDurableHatchetContext is an internal function used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of calling this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func NewDurableHatchetContext(ctx HatchetContext) DurableHatchetContext {
	// Try to cast directly if it's already a DurableHatchetContext
	if durableCtx, ok := ctx.(DurableHatchetContext); ok {
		return durableCtx
	}

	var invCount int32 = 1
	if act := ctx.action(); act != nil && act.DurableTaskInvocationCount != nil {
		invCount = *act.DurableTaskInvocationCount
	}

	// If it's a hatchetContext, wrap it in a durableHatchetContext
	if hCtx, ok := ctx.(*hatchetContext); ok {
		return &durableHatchetContext{
			hatchetContext:  hCtx,
			waitKeyCounter:  0,
			invocationCount: invCount,
			memoCache:       make(map[string]json.RawMessage),
		}
	}

	// Create a new wrapper if it's some other implementation
	return &durableHatchetContext{
		hatchetContext: &hatchetContext{
			Context: ctx,
			a:       ctx.action(),
			c:       ctx.client(),
			w:       ctx.Worker().(*hatchetWorkerContext),
		},
		waitKeyCounter:  0,
		invocationCount: invCount,
		memoCache:       make(map[string]json.RawMessage),
	}
}

// Deprecated: RunChild is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of using this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (h *hatchetContext) RunChild(workflowName string, input any, opts *SpawnWorkflowOpts) (*client.WorkflowResult, error) {
	// Spawn the child workflow
	workflow, err := h.SpawnWorkflow(workflowName, input, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to spawn child workflow: %w", err)
	}

	// Wait for the result
	result, err := workflow.Result()
	if err != nil {
		return nil, fmt.Errorf("child workflow execution failed: %w", err)
	}

	return result, nil
}
