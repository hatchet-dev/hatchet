package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// Push ingests a user event for a tenant on engine version V2. The event and every task it
// triggers are appended to the log and projected in one round trip; the batch's events are the
// scheduler's wake-up.
func (i *Ingestor) Push(ctx context.Context, tenantID uuid.UUID, req *contracts.PushEventRequest) (*contracts.Event, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-push-event")
	defer span.End()

	namespace := repov2.DefaultNamespace

	event, tasks, err := i.newEvent(ctx, tenantID, namespace, req)

	if err != nil {
		return nil, err
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenantID},
		telemetry.AttributeKV{Key: "event.id", Value: event.ID},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	// a task whose idempotency key is held is not created and nothing says so, as v1 (the event is
	// recorded either way)
	if _, err := i.repo.Views().CreateTasks(ctx, tenantID, namespace, []*repov2.UserEvent{event}, tasks); err != nil {
		return nil, writeError(err)
	}

	return eventResponse(tenantID, event, req), nil
}

// BulkPush is Push for every event of the request, written as one batch: the events, then the
// tasks they triggered. The whole request is validated first; an invalid event fails it whole, as v1.
func (i *Ingestor) BulkPush(ctx context.Context, tenantID uuid.UUID, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-bulk-push-event")
	defer span.End()

	if len(req.Events) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("No events to ingest"))
	}

	if len(req.Events) > 1000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: too many events - %d is over maximum (1000)", len(req.Events)))
	}

	namespace := repov2.DefaultNamespace
	events := make([]*repov2.UserEvent, 0, len(req.Events))
	tasks := make([]repov2.CreateTaskOpts, 0, len(req.Events))
	res := make([]*contracts.Event, 0, len(req.Events))

	for _, e := range req.Events {
		event, triggered, err := i.newEvent(ctx, tenantID, namespace, e)

		if err != nil {
			return nil, err
		}

		events = append(events, event)
		tasks = append(tasks, triggered...)
		res = append(res, eventResponse(tenantID, event, e))
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenantID},
		telemetry.AttributeKV{Key: "v2.events", Value: len(events)},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	if _, err := i.repo.Views().CreateTasks(ctx, tenantID, namespace, events, tasks); err != nil {
		return nil, writeError(err)
	}

	return &contracts.Events{Events: res}, nil
}

// newEvent validates one pushed event as v1 does and resolves the tasks its key triggers.
func (i *Ingestor) newEvent(ctx context.Context, tenantID uuid.UUID, namespace string, req *contracts.PushEventRequest) (*repov2.UserEvent, []repov2.CreateTaskOpts, error) {
	payload := []byte(req.Payload)

	if err := v1.ValidateJSONB(payload, "payload"); err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	var additionalMeta []byte

	// an empty metadata string is no metadata, not an empty JSON document
	if req.AdditionalMetadata != nil && *req.AdditionalMetadata != "" {
		additionalMeta = []byte(*req.AdditionalMetadata)

		if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}
	}

	eventID, err := uuid.NewV7()

	if err != nil {
		return nil, nil, err
	}

	configs, err := i.repo.Configs().ListForEventKey(ctx, tenantID, namespace, req.Key)

	if err != nil {
		return nil, nil, fmt.Errorf("could not resolve event triggers: %w", err)
	}

	tasks := make([]repov2.CreateTaskOpts, 0, len(configs))

	for _, cfg := range configs {
		taskID, err := uuid.NewV7()

		if err != nil {
			return nil, nil, err
		}

		tasks = append(tasks, repov2.CreateTaskOpts{
			ID:                 taskID,
			Config:             cfg,
			Input:              payload,
			RootTaskID:         taskID,
			TriggeringEventID:  &eventID,
			AdditionalMetadata: additionalMeta,
		})
	}

	return &repov2.UserEvent{ID: eventID, Key: req.Key, Payload: payload}, tasks, nil
}

func eventResponse(tenantID uuid.UUID, event *repov2.UserEvent, req *contracts.PushEventRequest) *contracts.Event {
	return &contracts.Event{
		TenantId:           tenantID.String(),
		EventId:            event.ID.String(),
		Key:                req.Key,
		Payload:            req.Payload,
		EventTimestamp:     timestamppb.New(time.Now()),
		AdditionalMetadata: req.AdditionalMetadata,
	}
}

func writeError(err error) error {
	if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
		return connect.NewError(connect.CodeUnavailable, err)
	}

	if errors.Is(err, repov2.ErrIdempotencyKeyExpression) || errors.Is(err, repov2.ErrInvalidPriority) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	return err
}
