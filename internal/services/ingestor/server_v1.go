package ingestor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"

	"google.golang.org/protobuf/proto"
)

func (i *IngestorImpl) putStreamEventV1(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	tenantId := tenant.ID

	taskExternalId, err := uuid.Parse(req.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task external run id is not a valid uuid"))
	}

	// get single task
	task, err := i.repov1.Tasks().GetTaskByExternalId(ctx, tenantId, taskExternalId, false)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", taskExternalId))
		}

		return nil, err
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDTaskStreamEvent,
		true,
		false,
		tasktypes.StreamEventPayload{
			WorkflowRunId: task.WorkflowRunID,
			TaskRunId:     taskExternalId,
			CreatedAt:     req.CreatedAt.AsTime(),
			Payload:       req.Message,
			EventIndex:    req.EventIndex,
		},
	)

	if err != nil {
		return nil, err
	}

	// stream events are fanout-only: the tenant stream is their sole delivery path
	err = msgqueue.PubTenantMessage(ctx, i.l, nil, i.pubsub, nil, msg)

	if err != nil {
		return nil, err
	}

	return &contracts.PutStreamEventResponse{}, nil
}

func (i *IngestorImpl) putLogV1(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	tenantId := tenant.ID
	taskExternalId, err := uuid.Parse(req.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task external run id is not a valid uuid"))
	}

	if !i.isLogIngestionEnabled {
		return &contracts.PutLogResponse{}, nil
	}

	task, err := i.getLogTask(ctx, tenantId, taskExternalId)

	if err != nil {
		return nil, err
	}

	opts, err := i.newLogLine(task, req)

	if err != nil {
		return nil, err
	}

	err = i.repov1.Logs().PutLog(ctx, tenantId, opts)

	if err != nil {
		return nil, err
	}

	if i.o11yUsage != nil {
		i.o11yUsage.AddLogs(tenantId, int64(proto.Size(req)))
	}

	return &contracts.PutLogResponse{}, nil
}

// putLogsV1 stores the valid lines of a batch in one write. Invalid lines are counted and the
// first one is described in the response; a failed lookup or write fails the whole call, so the
// client can retry it.
func (i *IngestorImpl) putLogsV1(ctx context.Context, tenant *sqlcv1.Tenant, reqs []*contracts.PutLogRequest) (*contracts.BulkPutLogResponse, error) {
	tenantId := tenant.ID
	res := &contracts.BulkPutLogResponse{}

	reject := func(idx int, reason string) {
		if res.RejectedCount == 0 {
			res.RejectedReason = fmt.Sprintf("logs[%d]: %s", idx, reason)
		}

		res.RejectedCount++
	}

	// a nil task marks an external id that was not found
	tasks := make(map[uuid.UUID]*sqlcv1.FlattenExternalIdsRow)
	lines := make([]*v1.CreateLogLineOpts, 0, len(reqs))
	var size int64

	for idx, req := range reqs {
		taskExternalId, err := uuid.Parse(req.TaskRunExternalId)

		if err != nil {
			reject(idx, "task external run id is not a valid uuid")
			continue
		}

		task, seen := tasks[taskExternalId]

		if !seen {
			task, err = i.getLogTask(ctx, tenantId, taskExternalId)

			if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
				return nil, err
			}

			tasks[taskExternalId] = task
		}

		if task == nil {
			reject(idx, fmt.Sprintf("task run not found: %s", taskExternalId))
			continue
		}

		line, err := i.newLogLine(task, req)

		var invalid *connect.Error

		if errors.As(err, &invalid) {
			reject(idx, invalid.Message())
			continue
		}

		if err != nil {
			return nil, err
		}

		lines = append(lines, line)
		size += int64(proto.Size(req))
	}

	if len(lines) == 0 {
		return res, nil
	}

	if bulk, ok := i.repov1.Logs().(v1.BulkLogLineRepository); ok {
		if err := bulk.PutLogs(ctx, tenantId, lines); err != nil {
			return nil, err
		}
	} else {
		for _, line := range lines {
			if err := i.repov1.Logs().PutLog(ctx, tenantId, line); err != nil {
				return nil, err
			}
		}
	}

	i.analytics.CountN(ctx, analytics.Log, analytics.Create, int64(len(lines)), nil)

	if i.o11yUsage != nil {
		i.o11yUsage.AddLogs(tenantId, size)
	}

	return res, nil
}

func (i *IngestorImpl) getLogTask(ctx context.Context, tenantId, taskExternalId uuid.UUID) (*sqlcv1.FlattenExternalIdsRow, error) {
	task, err := i.repov1.Tasks().GetTaskByExternalId(ctx, tenantId, taskExternalId, false)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", taskExternalId))
		}

		return nil, err
	}

	return task, nil
}

// newLogLine validates a log line for its task. Every connect error it returns describes an
// invalid line; any other error is a failure to validate it.
func (i *IngestorImpl) newLogLine(task *sqlcv1.FlattenExternalIdsRow, req *contracts.PutLogRequest) (*v1.CreateLogLineOpts, error) {
	var createdAt *time.Time

	// AsTime reads a missing timestamp as the Unix epoch
	if req.CreatedAt != nil {
		t := req.CreatedAt.AsTime()
		createdAt = &t
	}

	var metadata []byte

	if req.Metadata != "" {
		// Validate that metadata is valid JSON
		var metadataMap map[string]interface{}
		if err := json.Unmarshal([]byte(req.Metadata), &metadataMap); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid metadata JSON: %v", err))
		}

		// Re-marshal to ensure consistent formatting
		var err error
		metadata, err = json.Marshal(metadataMap)
		if err != nil {
			return nil, fmt.Errorf("Failed to marshal metadata: %w", err)
		}
	}

	var retryCount int

	if req.TaskRetryCount != nil {
		retryCount = int(*req.TaskRetryCount)
	} else {
		retryCount = int(task.RetryCount)
	}

	opts := &v1.CreateLogLineOpts{
		TaskExternalId: task.ExternalID,
		TaskId:         task.ID,
		TaskInsertedAt: task.InsertedAt,
		CreatedAt:      createdAt,
		Message:        req.Message,
		Level:          req.Level,
		Metadata:       metadata,
		RetryCount:     retryCount,
		WorkflowId:     task.WorkflowID,
		StepId:         task.StepID,
	}

	if apiErrors, err := i.v.ValidateAPI(opts); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", apiErrors.String()))
	}

	if err := v1.ValidateJSONB(opts.Metadata, "additionalMetadata"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	// Postgres text cannot hold a null character, and one such line would fail its whole batch
	if strings.ContainsRune(opts.Message, 0) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("Invalid request: message contains a null character"))
	}

	return opts, nil
}
