// Deprecated: This package is part of the legacy v0 workflow definition system.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead. Migration guide: https://docs.hatchet.run/home/migration-guide-go
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	admincontracts "github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/client/types"
	"github.com/hatchet-dev/hatchet/pkg/config/client"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

type ChildWorkflowOpts struct {
	ParentId            string
	ParentTaskRunId     string
	ChildIndex          int
	ChildKey            *string
	DesiredWorkerId     *string
	AdditionalMetadata  *map[string]string
	Priority            *int32
	DesiredWorkerLabels map[string]*types.DesiredWorkerLabel
}

// NewChildWorkflowTriggerRequest builds the trigger request used to start a child workflow.
func NewChildWorkflowTriggerRequest(workflowName string, input interface{}, opts *ChildWorkflowOpts, sharedMeta map[string]string) (*v1contracts.TriggerWorkflowRequest, error) {
	if opts == nil {
		opts = &ChildWorkflowOpts{}
	}

	inputBytes, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("could not marshal input: %w", err)
	}

	if opts.ChildIndex < math.MinInt32 || opts.ChildIndex > math.MaxInt32 {
		return nil, fmt.Errorf("child index out of range")
	}
	childIndex := int32(opts.ChildIndex) // nolint:gosec

	request := &v1contracts.TriggerWorkflowRequest{
		Name:            workflowName,
		Input:           string(inputBytes),
		ChildIndex:      &childIndex,
		ChildKey:        opts.ChildKey,
		DesiredWorkerId: opts.DesiredWorkerId,
	}

	// Only set these optional proto fields when a real parent is available. Batch task
	// handlers share one context across every buffered member and have no single step run
	// id to act as "the" parent, so opts.ParentId/ParentTaskRunId are "" in that case;
	// leaving the fields unset (rather than sending an empty string, which the engine
	// rejects as an invalid UUID) makes the spawned child a parentless/independent run,
	// matching the Python SDK's behavior in the same scenario.
	if opts.ParentId != "" {
		request.ParentId = &opts.ParentId
	}
	if opts.ParentTaskRunId != "" {
		request.ParentTaskRunExternalId = &opts.ParentTaskRunId
	}

	additionalMetadata := mergeAdditionalMetadata(sharedMeta, opts.AdditionalMetadata)
	if additionalMetadata != nil {
		if err := WithRunMetadata(additionalMetadata)(request); err != nil {
			return nil, fmt.Errorf("could not apply run metadata: %w", err)
		}
	}

	if opts.Priority != nil {
		if err := WithPriority(*opts.Priority)(request); err != nil {
			return nil, fmt.Errorf("could not apply run priority: %w", err)
		}
	}

	if opts.DesiredWorkerLabels != nil {
		if err := WithDesiredWorkerLabels(opts.DesiredWorkerLabels)(request); err != nil {
			return nil, fmt.Errorf("could not apply desired worker labels: %w", err)
		}
	}

	return request, nil
}

func mergeAdditionalMetadata(sharedMeta map[string]string, opt *map[string]string) map[string]string {
	if sharedMeta == nil && opt == nil {
		return nil
	}

	additionalMeta := make(map[string]string)

	for key, value := range sharedMeta {
		additionalMeta[key] = value
	}

	if opt != nil {
		for key, value := range *opt {
			additionalMeta[key] = value
		}
	}

	return additionalMeta
}

type WorkflowRun struct {
	Name    string
	Input   interface{}
	Options []RunOptFunc
}

func taskStatusFromProto(s v1contracts.RunStatus) rest.V1TaskStatus {
	switch s {
	case v1contracts.RunStatus_COMPLETED:
		return enums.V1TaskStatusCOMPLETED
	case v1contracts.RunStatus_CANCELLED:
		return enums.V1TaskStatusCANCELLED
	case v1contracts.RunStatus_FAILED:
		return enums.V1TaskStatusFAILED
	case v1contracts.RunStatus_RUNNING:
		return enums.V1TaskStatusRUNNING
	default:
		return enums.V1TaskStatusQUEUED
	}
}

type TaskRunDetails struct {
	ExternalId uuid.UUID
	ReadableId string
	Status     rest.V1TaskStatus
	Output     json.RawMessage
	Error      *string
	IsEvicted  bool
}

type RunDetails struct {
	ExternalId         uuid.UUID
	Status             rest.V1TaskStatus
	Input              json.RawMessage
	AdditionalMetadata json.RawMessage
	TaskRuns           map[string]*TaskRunDetails
	Done               bool
}

type AdminClient interface {
	// Deprecated: PutWorkflow is part of the legacy v0 workflow definition system.
	// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead. Migration guide: https://docs.hatchet.run/home/migration-guide-go
	PutWorkflow(workflow *types.Workflow, opts ...PutOptFunc) error
	// Deprecated: PutWorkflowV1 is an internal method used by the new Go SDK.
	// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of calling this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
	PutWorkflowV1(workflow *v1contracts.CreateWorkflowVersionRequest, opts ...PutOptFunc) error

	// CreateDynamicDag registers a DAG of tasks that workers have already registered. Returns an error
	// if a workflow with its name already exists.
	CreateDynamicDag(ctx context.Context, workflow *v1contracts.CreateWorkflowVersionRequest) (*v1contracts.DynamicDag, error)

	// GetDynamicDag returns the dynamic DAG with the given workflow id.
	GetDynamicDag(ctx context.Context, workflowId string) (*v1contracts.DynamicDag, error)

	ScheduleWorkflow(workflowName string, opts ...ScheduleOptFunc) error

	// RunWorkflow triggers a workflow run and returns the run id
	RunWorkflow(workflowName string, input interface{}, opts ...RunOptFunc) (*Workflow, error)

	BulkRunWorkflow(workflows []*WorkflowRun) ([]string, error)
	BulkRunWorkflows(workflows []*WorkflowRun) ([]*Workflow, error)

	RunChildWorkflow(workflowName string, input interface{}, opts *ChildWorkflowOpts) (string, error)
	RunChildWorkflows(workflows []*RunChildWorkflowsOpts) ([]string, error)

	PutRateLimit(key string, opts *types.RateLimitOpts) error

	// PauseRateLimit returns the time the key is paused until, which is later than until if the key was already paused for longer
	PauseRateLimit(ctx context.Context, key string, until time.Time) (time.Time, error)

	GetRunDetails(ctx context.Context, externalId uuid.UUID) (*RunDetails, error)
}

type DedupeViolationErr struct {
	details string
}

func (d *DedupeViolationErr) Error() string {
	return fmt.Sprintf("DedupeViolationErr: %s", d.details)
}

type IdempotencyViolationErr struct {
	ExistingRunExternalId string
}

func (e *IdempotencyViolationErr) Error() string {
	return fmt.Sprintf("idempotency key collision: existing run %s", e.ExistingRunExternalId)
}

// BulkIdempotencyViolationErr is returned when one or more runs in a bulk trigger collide on idempotency keys.
type BulkIdempotencyViolationErr struct {
	SuccessfulRunExternalIds []string
	Collisions               []*IdempotencyViolationErr
}

func (e *BulkIdempotencyViolationErr) Error() string {
	return fmt.Sprintf("idempotency key collision in bulk trigger: %d successful, %d collision(s)", len(e.SuccessfulRunExternalIds), len(e.Collisions))
}

func parseBulkTriggerErr(err error) error {
	if status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("could not bulk trigger workflows: %w", err)
	}

	if st, ok := status.FromError(err); ok {
		for _, detail := range st.Details() {
			if bulkErr, ok := detail.(*v1contracts.BulkTriggerIdempotencyCollisionError); ok {
				collisions := make([]*IdempotencyViolationErr, len(bulkErr.Collisions))
				for i, c := range bulkErr.Collisions {
					collisions[i] = &IdempotencyViolationErr{ExistingRunExternalId: c.GetExistingRunExternalId()}
				}
				return &BulkIdempotencyViolationErr{
					SuccessfulRunExternalIds: bulkErr.GetSuccessfulWorkflowRunExternalIds(),
					Collisions:               collisions,
				}
			}
		}
	}

	return &DedupeViolationErr{details: fmt.Sprintf("could not bulk trigger workflows: %s", err.Error())}
}

type adminClientImpl struct {
	client   admincontracts.WorkflowServiceClient
	v1Client v1contracts.AdminServiceClient

	l *zerolog.Logger

	v validator.Validator

	ctx *contextLoader

	namespace string

	subscriber SubscribeClient

	sharedMeta map[string]string

	listenerMu sync.Mutex
	listener   *WorkflowRunsListener
}

func newAdmin(conn *grpc.ClientConn, opts *sharedClientOpts, subscriber SubscribeClient) AdminClient {
	return &adminClientImpl{
		client:     admincontracts.NewWorkflowServiceClient(conn),
		v1Client:   v1contracts.NewAdminServiceClient(conn),
		l:          opts.l,
		v:          opts.v,
		ctx:        opts.ctxLoader,
		namespace:  opts.namespace,
		subscriber: subscriber,
		sharedMeta: opts.sharedMeta,
	}
}

type putOpts struct {
}

type PutOptFunc func(*putOpts)

func defaultPutOpts() *putOpts {
	return &putOpts{}
}

// Deprecated: PutWorkflow is part of the legacy v0 workflow definition system.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (a *adminClientImpl) PutWorkflow(workflow *types.Workflow, fs ...PutOptFunc) error {
	opts := defaultPutOpts()

	for _, f := range fs {
		f(opts)
	}

	req, err := a.getPutRequest(workflow)

	if err != nil {
		return fmt.Errorf("could not get put opts: %w", err)
	}

	_, err = a.client.PutWorkflow(a.ctx.newContext(context.Background()), req)

	if err != nil {
		return fmt.Errorf("could not create workflow %s: %w", workflow.Name, err)
	}

	return nil
}

// Deprecated: PutWorkflowV1 is an internal method used by the new Go SDK.
// Use the new Go SDK at github.com/hatchet-dev/hatchet/sdks/go instead of calling this directly. Migration guide: https://docs.hatchet.run/home/migration-guide-go
func (a *adminClientImpl) PutWorkflowV1(workflow *v1contracts.CreateWorkflowVersionRequest, fs ...PutOptFunc) error {
	opts := defaultPutOpts()

	for _, f := range fs {
		f(opts)
	}

	_, err := a.v1Client.PutWorkflow(a.ctx.newContext(context.Background()), workflow)

	if err != nil {
		return fmt.Errorf("could not create workflow %s: %w", workflow.Name, err)
	}

	return nil
}

func (a *adminClientImpl) CreateDynamicDag(ctx context.Context, workflow *v1contracts.CreateWorkflowVersionRequest) (*v1contracts.DynamicDag, error) {
	response, err := a.v1Client.CreateDynamicDag(a.ctx.newContext(ctx), workflow)

	if err != nil {
		return nil, fmt.Errorf("could not create dynamic dag %s: %w", workflow.Name, err)
	}

	return response, nil
}

func (a *adminClientImpl) GetDynamicDag(ctx context.Context, workflowId string) (*v1contracts.DynamicDag, error) {
	response, err := a.v1Client.GetDynamicDag(a.ctx.newContext(ctx), &v1contracts.GetDynamicDagRequest{
		WorkflowId: workflowId,
	})

	if err != nil {
		return nil, fmt.Errorf("could not get dynamic dag %s: %w", workflowId, err)
	}

	return response, nil
}

type scheduleOpts struct {
	schedules []time.Time
	input     any
	priority  *int32
}

type ScheduleOptFunc func(*scheduleOpts)

func WithInput(input any) ScheduleOptFunc {
	return func(opts *scheduleOpts) {
		opts.input = input
	}
}

func WithSchedules(schedules ...time.Time) ScheduleOptFunc {
	return func(opts *scheduleOpts) {
		opts.schedules = schedules
	}
}

func defaultScheduleOpts() *scheduleOpts {
	return &scheduleOpts{}
}

func (a *adminClientImpl) ScheduleWorkflow(workflowName string, fs ...ScheduleOptFunc) error {
	opts := defaultScheduleOpts()

	for _, f := range fs {
		f(opts)
	}

	if len(opts.schedules) == 0 {
		return fmt.Errorf("ScheduleWorkflow error: schedules are required")
	}

	pbSchedules := make([]*timestamppb.Timestamp, len(opts.schedules))

	for i, scheduled := range opts.schedules {
		pbSchedules[i] = timestamppb.New(scheduled)
	}

	inputBytes, err := json.Marshal(opts.input)

	if err != nil {
		return err
	}

	workflowName = client.ApplyNamespace(workflowName, &a.namespace)

	_, err = a.client.ScheduleWorkflow(a.ctx.newContext(context.Background()), &admincontracts.ScheduleWorkflowRequest{
		Name:      workflowName,
		Schedules: pbSchedules,
		Input:     string(inputBytes),
		Priority:  opts.priority,
	})

	if err != nil {
		return fmt.Errorf("could not schedule workflow: %w", err)
	}

	return nil
}

type RunOptFunc func(*v1contracts.TriggerWorkflowRequest) error

func WithRunMetadata(metadata interface{}) RunOptFunc {
	return func(r *v1contracts.TriggerWorkflowRequest) error {
		metadataBytes, err := json.Marshal(metadata)
		if err != nil {
			return err
		}

		metadataString := string(metadataBytes)

		r.AdditionalMetadata = &metadataString

		return nil
	}
}

func WithPriority(priority int32) RunOptFunc {
	return func(r *v1contracts.TriggerWorkflowRequest) error {
		r.Priority = &priority

		return nil
	}
}

func WithDesiredWorkerLabels(labels map[string]*types.DesiredWorkerLabel) RunOptFunc {
	return func(r *admincontracts.TriggerWorkflowRequest) error {
		r.DesiredWorkerLabels = desiredWorkerLabelsToProto(labels)

		return nil
	}
}

func desiredWorkerLabelsToProto(labels map[string]*types.DesiredWorkerLabel) map[string]*admincontracts.DesiredWorkerLabels {
	if labels == nil {
		return nil
	}

	result := make(map[string]*admincontracts.DesiredWorkerLabels, len(labels))

	for key, label := range labels {
		proto := &admincontracts.DesiredWorkerLabels{
			Required: &label.Required,
			Weight:   &label.Weight,
		}

		if label.Comparator != nil {
			comparator := admincontracts.WorkerLabelComparator(*label.Comparator)
			proto.Comparator = &comparator
		}

		switch v := label.Value.(type) {
		case string:
			proto.StrValue = &v
		case int:
			intVal := int32(v) // nolint: gosec
			proto.IntValue = &intVal
		case int32:
			proto.IntValue = &v
		}

		result[key] = proto
	}

	return result
}

// func WithSticky(sticky bool) RunOptFunc {
// 	return func(r *admincontracts.TriggerWorkflowRequest) error {
// 		r.Sticky = &sticky

// 		return nil
// 	}
// }

func (a *adminClientImpl) RunWorkflow(workflowName string, input interface{}, options ...RunOptFunc) (*Workflow, error) {
	inputBytes, err := json.Marshal(input)

	if err != nil {
		return nil, fmt.Errorf("could not marshal input: %w", err)
	}

	workflowName = client.ApplyNamespace(workflowName, &a.namespace)

	request := &v1contracts.TriggerWorkflowRequest{
		Name:  workflowName,
		Input: string(inputBytes),
	}

	for _, optionFunc := range options {
		err = optionFunc(request)
		if err != nil {
			return nil, fmt.Errorf("could not apply run option: %w", err)
		}
	}

	res, err := a.client.TriggerWorkflow(a.ctx.newContext(context.Background()), request)

	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			if st, ok := status.FromError(err); ok {
				for _, detail := range st.Details() {
					if idempotencyErr, ok := detail.(*v1contracts.IdempotencyCollisionError); ok {
						return nil, &IdempotencyViolationErr{
							ExistingRunExternalId: idempotencyErr.GetExistingRunExternalId(),
						}
					}
				}
			}
			return nil, &DedupeViolationErr{
				details: fmt.Sprintf("could not trigger workflow: %s", err.Error()),
			}
		}

		return nil, fmt.Errorf("could not trigger workflow: %w", err)
	}

	listener, err := a.saveOrLoadListener()

	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to workflow run events: %w", err)
	}

	return &Workflow{
		workflowRunId: res.WorkflowRunId,
		listener:      listener,
	}, nil
}

func (a *adminClientImpl) BulkRunWorkflow(workflows []*WorkflowRun) ([]string, error) {
	runs, err := a.BulkRunWorkflows(workflows)

	ids := make([]string, len(runs))
	for i, run := range runs {
		ids[i] = run.RunId()
	}

	return ids, err
}

func (a *adminClientImpl) BulkRunWorkflows(workflows []*WorkflowRun) ([]*Workflow, error) {
	triggerWorkflowRequests := make([]*v1contracts.TriggerWorkflowRequest, len(workflows))

	for i, workflow := range workflows {
		inputBytes, err := json.Marshal(workflow.Input)
		if err != nil {
			return nil, fmt.Errorf("could not marshal input: %w", err)
		}

		workflowName := client.ApplyNamespace(workflow.Name, &a.namespace)
		triggerWorkflowRequests[i] = &v1contracts.TriggerWorkflowRequest{
			Name:  workflowName,
			Input: string(inputBytes),
		}

		for _, optionFunc := range workflow.Options {
			err = optionFunc(triggerWorkflowRequests[i])
			if err != nil {
				return nil, fmt.Errorf("could not apply run option: %w", err)
			}
		}
	}

	runIds, triggerErr := a.bulkTriggerChunked(triggerWorkflowRequests)

	listener, err := a.saveOrLoadListener()

	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to workflow run events: %w", err)
	}

	runs := make([]*Workflow, len(runIds))
	for i, id := range runIds {
		runs[i] = NewWorkflow(id, listener)
	}

	return runs, triggerErr
}

const (
	// bulkTriggerMaxChunkBytes stays below the engine's default 4MB gRPC message limit,
	// with headroom for per-request framing overhead.
	bulkTriggerMaxChunkBytes = 3 * 1024 * 1024
	bulkTriggerMaxChunkSize  = 1000
)

// nextChunkEnd returns the exclusive end index of the chunk starting at start, packing
// requests until the byte or count limit is hit. A single oversized request forms its own chunk.
func nextChunkEnd(requests []*v1contracts.TriggerWorkflowRequest, start int) int {
	end := start
	chunkBytes := 0
	for end < len(requests) && end-start < bulkTriggerMaxChunkSize {
		size := proto.Size(requests[end])
		if end > start && chunkBytes+size > bulkTriggerMaxChunkBytes {
			break
		}
		chunkBytes += size
		end++
	}
	return end
}

// bulkTriggerChunked splits the requests into chunks that fit within the engine's gRPC
// message limit and triggers every chunk, even if an earlier chunk fails. Run IDs of
// successfully triggered chunks are returned in request order alongside any errors;
// idempotency collisions across chunks are aggregated into a single BulkIdempotencyViolationErr.
func (a *adminClientImpl) bulkTriggerChunked(requests []*v1contracts.TriggerWorkflowRequest) ([]string, error) {
	runIds := make([]string, 0, len(requests))
	var errs []error
	var successfulIds []string
	var collisions []*IdempotencyViolationErr

	start := 0
	for start < len(requests) {
		end := nextChunkEnd(requests, start)

		res, err := a.client.BulkTriggerWorkflow(a.ctx.newContext(context.Background()), &admincontracts.BulkTriggerWorkflowRequest{
			Workflows: requests[start:end],
		})

		if err != nil {
			err = parseBulkTriggerErr(err)

			var bulkErr *BulkIdempotencyViolationErr
			if errors.As(err, &bulkErr) {
				successfulIds = append(successfulIds, bulkErr.SuccessfulRunExternalIds...)
				collisions = append(collisions, bulkErr.Collisions...)
			} else {
				errs = append(errs, err)
			}
		} else {
			runIds = append(runIds, res.WorkflowRunIds...)
		}

		start = end
	}

	if len(collisions) > 0 {
		errs = append(errs, &BulkIdempotencyViolationErr{
			SuccessfulRunExternalIds: successfulIds,
			Collisions:               collisions,
		})
	}

	if len(errs) == 1 {
		return runIds, errs[0]
	}

	return runIds, errors.Join(errs...)
}

func (a *adminClientImpl) RunChildWorkflow(workflowName string, input interface{}, opts *ChildWorkflowOpts) (string, error) {
	workflowName = client.ApplyNamespace(workflowName, &a.namespace)

	request, err := NewChildWorkflowTriggerRequest(workflowName, input, opts, a.sharedMeta)
	if err != nil {
		return "", err
	}

	res, err := a.client.TriggerWorkflow(a.ctx.newContext(context.Background()), request)

	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			if st, ok := status.FromError(err); ok {
				for _, detail := range st.Details() {
					if idempotencyErr, ok := detail.(*v1contracts.IdempotencyCollisionError); ok {
						return "", &IdempotencyViolationErr{
							ExistingRunExternalId: idempotencyErr.GetExistingRunExternalId(),
						}
					}
				}
			}
			return "", &DedupeViolationErr{
				details: fmt.Sprintf("could not trigger child workflow: %s", err.Error()),
			}
		}

		return "", fmt.Errorf("could not trigger child workflow: %w", err)
	}

	return res.WorkflowRunId, nil

}

type RunChildWorkflowsOpts struct {
	WorkflowName string
	Input        interface{}
	Opts         *ChildWorkflowOpts
}

func (a *adminClientImpl) RunChildWorkflows(workflows []*RunChildWorkflowsOpts) ([]string, error) {

	triggerWorkflowRequests := make([]*v1contracts.TriggerWorkflowRequest, len(workflows))

	for i, workflow := range workflows {
		workflowName := client.ApplyNamespace(workflow.WorkflowName, &a.namespace)

		request, err := NewChildWorkflowTriggerRequest(workflowName, workflow.Input, workflow.Opts, a.sharedMeta)
		if err != nil {
			return nil, err
		}

		triggerWorkflowRequests[i] = request

	}

	return a.bulkTriggerChunked(triggerWorkflowRequests)
}

func (a *adminClientImpl) PutRateLimit(key string, opts *types.RateLimitOpts) error {
	if err := a.v.Validate(opts); err != nil {
		return fmt.Errorf("could not validate rate limit opts: %w", err)
	}

	putParams := &admincontracts.PutRateLimitRequest{
		Key:   key,
		Limit: int32(opts.Max), // nolint: gosec
	}

	switch opts.Duration {
	case types.Second:
		putParams.Duration = admincontracts.RateLimitDuration_SECOND
	case types.Minute:
		putParams.Duration = admincontracts.RateLimitDuration_MINUTE
	case types.Hour:
		putParams.Duration = admincontracts.RateLimitDuration_HOUR
	case types.Day:
		putParams.Duration = admincontracts.RateLimitDuration_DAY
	case types.Week:
		putParams.Duration = admincontracts.RateLimitDuration_WEEK
	case types.Month:
		putParams.Duration = admincontracts.RateLimitDuration_MONTH
	case types.Year:
		putParams.Duration = admincontracts.RateLimitDuration_YEAR
	default:
		putParams.Duration = admincontracts.RateLimitDuration_SECOND
	}

	_, err := a.client.PutRateLimit(a.ctx.newContext(context.Background()), putParams)

	if err != nil {
		return fmt.Errorf("could not upsert rate limit: %w", err)
	}

	return nil
}

func (a *adminClientImpl) PauseRateLimit(ctx context.Context, key string, until time.Time) (time.Time, error) {
	resp, err := a.client.PauseRateLimit(a.ctx.newContext(ctx), &admincontracts.PauseRateLimitRequest{
		Key:         key,
		PausedUntil: timestamppb.New(until),
	})

	if err != nil {
		return time.Time{}, fmt.Errorf("could not pause rate limit: %w", err)
	}

	return resp.PausedUntil.AsTime(), nil
}

func (a *adminClientImpl) GetRunDetails(ctx context.Context, externalId uuid.UUID) (*RunDetails, error) {
	resp, err := a.v1Client.GetRunDetails(a.ctx.newContext(ctx), &v1contracts.GetRunDetailsRequest{
		ExternalId: externalId.String(),
	})
	if err != nil {
		return nil, fmt.Errorf("could not get run details: %w", err)
	}

	taskRuns := make(map[string]*TaskRunDetails, len(resp.GetTaskRuns()))
	for readableId, detail := range resp.GetTaskRuns() {
		var errStr *string
		if detail.Error != nil {
			errStr = detail.Error
		}

		externalId, err := uuid.Parse(detail.ExternalId)

		if err != nil {
			return nil, fmt.Errorf("could not parse task run external id: %w", err)
		}

		taskRuns[readableId] = &TaskRunDetails{
			ExternalId: externalId,
			ReadableId: detail.GetReadableId(),
			Status:     taskStatusFromProto(detail.GetStatus()),
			Output:     detail.GetOutput(),
			Error:      errStr,
			IsEvicted:  detail.GetIsEvicted(),
		}
	}

	return &RunDetails{
		ExternalId:         externalId,
		Status:             taskStatusFromProto(resp.GetStatus()),
		Input:              resp.GetInput(),
		AdditionalMetadata: resp.GetAdditionalMetadata(),
		TaskRuns:           taskRuns,
		Done:               resp.GetDone(),
	}, nil
}

func (a *adminClientImpl) getPutRequest(workflow *types.Workflow) (*admincontracts.PutWorkflowRequest, error) {
	opts := &admincontracts.CreateWorkflowVersionOpts{
		Name:          workflow.Name,
		Version:       workflow.Version,
		Description:   workflow.Description,
		EventTriggers: workflow.Triggers.Events,
		CronTriggers:  workflow.Triggers.Cron,
	}

	if workflow.StickyStrategy != nil {
		s := admincontracts.StickyStrategy(*workflow.StickyStrategy)
		opts.Sticky = &s
	}

	if workflow.Concurrency != nil {
		opts.Concurrency = &admincontracts.WorkflowConcurrencyOpts{
			Action:     workflow.Concurrency.ActionID,
			Expression: workflow.Concurrency.Expression,
		}

		var limitStrat admincontracts.ConcurrencyLimitStrategy

		switch workflow.Concurrency.LimitStrategy {
		case types.CancelInProgress:
			limitStrat = admincontracts.ConcurrencyLimitStrategy_CANCEL_IN_PROGRESS
		case types.GroupRoundRobin:
			limitStrat = admincontracts.ConcurrencyLimitStrategy_GROUP_ROUND_ROBIN
		case types.CancelNewest:
			limitStrat = admincontracts.ConcurrencyLimitStrategy_CANCEL_NEWEST
		default:
			limitStrat = admincontracts.ConcurrencyLimitStrategy_CANCEL_IN_PROGRESS
		}

		opts.Concurrency.LimitStrategy = &limitStrat

		if workflow.Concurrency.MaxRuns != 0 {
			maxRuns := workflow.Concurrency.MaxRuns
			opts.Concurrency.MaxRuns = &maxRuns
		}
	}

	if workflow.ScheduleTimeout != "" {
		opts.ScheduleTimeout = &workflow.ScheduleTimeout
	}

	if workflow.OnFailureJob != nil {
		onFailureJob, err := a.getJobOpts("on-failure", workflow.OnFailureJob)

		if err != nil {
			return nil, fmt.Errorf("could not get on failure job opts: %w", err)
		}

		opts.OnFailureJob = onFailureJob
	}

	jobOpts := make([]*admincontracts.CreateWorkflowJobOpts, 0)

	for jobName, job := range workflow.Jobs {
		jobCp := job

		res, err := a.getJobOpts(jobName, &jobCp)

		if err != nil {
			return nil, fmt.Errorf("could not get job opts: %w", err)
		}

		jobOpts = append(jobOpts, res)
	}

	opts.ScheduledTriggers = make([]*timestamppb.Timestamp, len(workflow.Triggers.Schedules))

	for i, scheduled := range workflow.Triggers.Schedules {
		opts.ScheduledTriggers[i] = timestamppb.New(scheduled)
	}

	opts.Jobs = jobOpts

	return &admincontracts.PutWorkflowRequest{
		Opts: opts,
	}, nil
}

func (a *adminClientImpl) getJobOpts(jobName string, job *types.WorkflowJob) (*admincontracts.CreateWorkflowJobOpts, error) {
	jobOpt := &admincontracts.CreateWorkflowJobOpts{
		Name:        jobName,
		Description: job.Description,
	}

	stepOpts := make([]*admincontracts.CreateWorkflowStepOpts, len(job.Steps))

	for i, step := range job.Steps {
		inputBytes, err := json.Marshal(step.With)

		if err != nil {
			return nil, fmt.Errorf("could not marshal step inputs: %w", err)
		}

		userDataBytes, err := json.Marshal(step.UserData)

		if err != nil {
			return nil, fmt.Errorf("could not marshal step user data: %w", err)
		}

		stepOpt := &admincontracts.CreateWorkflowStepOpts{
			ReadableId:        step.ID,
			Action:            step.ActionID,
			Timeout:           step.Timeout,
			Inputs:            string(inputBytes),
			UserData:          string(userDataBytes),
			Parents:           step.Parents,
			Retries:           int32(step.Retries), // nolint: gosec
			BackoffFactor:     step.RetryBackoffFactor,
			BackoffMaxSeconds: step.RetryMaxBackoffSeconds,
		}

		for _, rateLimit := range step.RateLimits {
			opt := &admincontracts.CreateStepRateLimit{
				Key:             rateLimit.Key,
				KeyExpr:         rateLimit.KeyExpr,
				UnitsExpr:       rateLimit.UnitsExpr,
				LimitValuesExpr: rateLimit.LimitValueExpr,
			}

			if rateLimit.Units != nil {
				units := int32(*rateLimit.Units) // nolint: gosec
				opt.Units = &units
			}

			if rateLimit.Duration != nil {
				var duration admincontracts.RateLimitDuration

				switch *rateLimit.Duration {
				case types.Year:
					duration = admincontracts.RateLimitDuration_YEAR
				case types.Month:
					duration = admincontracts.RateLimitDuration_MONTH
				case types.Day:
					duration = admincontracts.RateLimitDuration_DAY
				case types.Hour:
					duration = admincontracts.RateLimitDuration_HOUR
				case types.Minute:
					duration = admincontracts.RateLimitDuration_MINUTE
				case types.Second:
					duration = admincontracts.RateLimitDuration_SECOND
				default:
					duration = admincontracts.RateLimitDuration_MINUTE
				}

				opt.Duration = &duration
			}

			stepOpt.RateLimits = append(stepOpt.RateLimits, opt)
		}

		if step.DesiredLabels != nil {
			stepOpt.WorkerLabels = make(map[string]*admincontracts.DesiredWorkerLabels, len(step.DesiredLabels))
			for key, desiredLabel := range step.DesiredLabels {
				stepOpt.WorkerLabels[key] = &admincontracts.DesiredWorkerLabels{
					Required: &desiredLabel.Required,
					Weight:   &desiredLabel.Weight,
				}

				switch value := desiredLabel.Value.(type) {
				case string:
					strValue := value
					stepOpt.WorkerLabels[key].StrValue = &strValue
				case int:
					intValue := int32(value) // nolint: gosec
					stepOpt.WorkerLabels[key].IntValue = &intValue
				case int32:
					stepOpt.WorkerLabels[key].IntValue = &value
				case int64:
					intValue := int32(value) // nolint: gosec
					stepOpt.WorkerLabels[key].IntValue = &intValue
				default:
					// For any other type, convert to string
					strValue := fmt.Sprintf("%v", value)
					stepOpt.WorkerLabels[key].StrValue = &strValue
				}

				if desiredLabel.Comparator != nil {
					c := admincontracts.WorkerLabelComparator(*desiredLabel.Comparator)
					stepOpt.WorkerLabels[key].Comparator = &c
				}
			}
		}

		stepOpts[i] = stepOpt
	}

	jobOpt.Steps = stepOpts

	return jobOpt, nil
}

func (h *adminClientImpl) saveOrLoadListener() (*WorkflowRunsListener, error) {
	h.listenerMu.Lock()
	defer h.listenerMu.Unlock()

	if h.listener != nil {
		return h.listener, nil
	}

	listener, err := h.subscriber.SubscribeToWorkflowRunEvents(context.Background())

	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to workflow run events: %w", err)
	}

	h.listener = listener

	return listener, nil
}
