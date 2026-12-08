package ingestor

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
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (i *IngestorImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return i.repov2 != nil && i.repov2.Tenants().IsV2(ctx, tenant.ID)
}

// pushV2 ingests a user event for a tenant on engine version V2. The event and every task it
// triggers are appended to the log, projected and handed to the namespace's scheduler in one
// round trip; nothing is queued for a controller.
func (i *IngestorImpl) pushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PushEventRequest) (*contracts.Event, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-push-event")
	defer span.End()

	payload := []byte(req.Payload)

	if err := v1.ValidateJSONB(payload, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	// the event's and its tasks' log events carry the payload, which the log requires to be JSON
	if len(payload) == 0 {
		payload = []byte("{}")
	}

	var additionalMeta []byte

	if req.AdditionalMetadata != nil {
		additionalMeta = []byte(*req.AdditionalMetadata)

		if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}
	}

	namespace := repov2.DefaultNamespace

	eventID, err := uuid.NewV7()

	if err != nil {
		return nil, err
	}

	configs, err := i.repov2.Configs().ListForEventKey(ctx, tenant.ID, namespace, req.Key)

	if err != nil {
		return nil, fmt.Errorf("could not resolve event triggers: %w", err)
	}

	tasks := make([]repov2.CreateTaskOpts, 0, len(configs))

	for _, cfg := range configs {
		taskID, err := uuid.NewV7()

		if err != nil {
			return nil, err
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

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenant.ID},
		telemetry.AttributeKV{Key: "event.id", Value: eventID},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	event := &repov2.UserEvent{ID: eventID, Key: req.Key, Payload: payload, AdditionalMetadata: additionalMeta}

	if err := i.repov2.Views().CreateTasks(ctx, tenant.ID, namespace, event, tasks); err != nil {
		if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}

		return nil, err
	}

	return &contracts.Event{
		TenantId:           tenant.ID.String(),
		EventId:            eventID.String(),
		Key:                req.Key,
		Payload:            req.Payload,
		EventTimestamp:     timestamppb.New(time.Now()),
		AdditionalMetadata: req.AdditionalMetadata,
	}, nil
}

// bulkPushV2 is pushV2 for each event, in order.
func (i *IngestorImpl) bulkPushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	if len(req.Events) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("No events to ingest"))
	}

	if len(req.Events) > 1000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: too many events - %d is over maximum (1000)", len(req.Events)))
	}

	events := make([]*contracts.Event, 0, len(req.Events))

	for _, e := range req.Events {
		event, err := i.pushV2(ctx, tenant, e)

		if err != nil {
			return nil, err
		}

		events = append(events, event)
	}

	return &contracts.Events{Events: events}, nil
}

func (i *IngestorImpl) replaySingleEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) putStreamEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) putLogV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	return nil, errUnimplemented
}
