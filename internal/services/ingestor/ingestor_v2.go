package ingestor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's REST ingestion (webhooks, SNS) is served by the v2 engine: the
// API process has no engine-wide switch, so the split is by tenant as the REST readers' is.
func (i *IngestorImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return i.repov2 != nil && i.repov2.Tenants().IsV2(ctx, tenant.ID)
}

// IngestorV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of IngestorImpl, and the methods it does not override are v1's.
type IngestorV2 struct {
	*IngestorImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc Ingestor) Ingestor {
	return &IngestorV2{svc.(*IngestorImpl)}
}

// pushV2 ingests a user event for a tenant on engine version V2. The event and every task it
// triggers are appended to the log and projected in one round trip; the batch's events are the
// scheduler's wake-up.
func (i *IngestorImpl) pushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PushEventRequest) (*contracts.Event, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-push-event")
	defer span.End()

	namespace := repov2.DefaultNamespace

	event, tasks, err := i.newV2Event(ctx, tenant.ID, namespace, req.Key, []byte(req.Payload), v2AdditionalMetadata(req), req.Scope, nil)

	if err != nil {
		return nil, err
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenant.ID},
		telemetry.AttributeKV{Key: "event.id", Value: event.ID},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	// a task whose idempotency key is held is not created and nothing says so, as v1 (the event is
	// recorded either way)
	if _, err := i.repov2.Views().CreateTasks(ctx, tenant.ID, namespace, []*repov2.UserEvent{event}, tasks); err != nil {
		return nil, v2WriteError(err)
	}

	return v2EventResponse(tenant.ID, event, req), nil
}

// bulkPushV2 is pushV2 for every event of the request, written as one batch: the events, then the
// tasks they triggered. The whole request is validated first; an invalid event fails it whole, as v1.
func (i *IngestorImpl) bulkPushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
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
		event, triggered, err := i.newV2Event(ctx, tenant.ID, namespace, e.Key, []byte(e.Payload), v2AdditionalMetadata(e), e.Scope, nil)

		if err != nil {
			return nil, err
		}

		events = append(events, event)
		tasks = append(tasks, triggered...)
		res = append(res, v2EventResponse(tenant.ID, event, e))
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenant.ID},
		telemetry.AttributeKV{Key: "v2.events", Value: len(events)},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	if _, err := i.repov2.Views().CreateTasks(ctx, tenant.ID, namespace, events, tasks); err != nil {
		return nil, v2WriteError(err)
	}

	return &contracts.Events{Events: res}, nil
}

// ingestEventV2 is IngestEvent for a tenant on v2 (the REST webhook and SNS paths): the event and
// the tasks it triggers go through the same push path as the gRPC Push, answered in the v1 event
// shape the callers render. scope is recorded on the event and evaluated by no filter (phase 1
// has none); priority is the version's (as Push).
func (i *IngestorImpl) ingestEventV2(ctx context.Context, tenant *sqlcv1.Tenant, key string, data, metadata []byte, scope, triggeringWebhookName *string) (*sqlcv1.Event, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-event")
	defer span.End()

	namespace := repov2.DefaultNamespace

	event, tasks, err := i.newV2Event(ctx, tenant.ID, namespace, key, data, metadata, scope, triggeringWebhookName)

	if err != nil {
		return nil, err
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenant.ID},
		telemetry.AttributeKV{Key: "event.id", Value: event.ID},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
	)

	if _, err := i.repov2.Views().CreateTasks(ctx, tenant.ID, namespace, []*repov2.UserEvent{event}, tasks); err != nil {
		return nil, v2WriteError(err)
	}

	now := pgtype.Timestamp{Time: time.Now().UTC(), Valid: true}

	return &sqlcv1.Event{ID: event.ID, CreatedAt: now, UpdatedAt: now, Key: key, TenantId: tenant.ID, Data: data, AdditionalMetadata: metadata}, nil
}

// v2AdditionalMetadata is the request's metadata; an empty string is no metadata, not an empty
// JSON document.
func v2AdditionalMetadata(req *contracts.PushEventRequest) []byte {
	if req.AdditionalMetadata != nil && *req.AdditionalMetadata != "" {
		return []byte(*req.AdditionalMetadata)
	}

	return nil
}

// newV2Event validates one event as v1 does and resolves the tasks its key triggers.
func (i *IngestorImpl) newV2Event(ctx context.Context, tenantID uuid.UUID, namespace, key string, payload, additionalMeta []byte, scope, triggeringWebhookName *string) (*repov2.UserEvent, []repov2.CreateTaskOpts, error) {
	if err := v1.ValidateJSONB(payload, "payload"); err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if len(additionalMeta) > 0 {
		if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}
	}

	eventID, err := uuid.NewV7()

	if err != nil {
		return nil, nil, err
	}

	configs, err := i.repov2.Configs().ListForEventKey(ctx, tenantID, namespace, key)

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

	return &repov2.UserEvent{ID: eventID, Key: key, Payload: payload, AdditionalMetadata: additionalMeta, TriggeringWebhookName: triggeringWebhookName, Scope: scope}, tasks, nil
}

func v2EventResponse(tenantID uuid.UUID, event *repov2.UserEvent, req *contracts.PushEventRequest) *contracts.Event {
	return &contracts.Event{
		TenantId:           tenantID.String(),
		EventId:            event.ID.String(),
		Key:                req.Key,
		Payload:            req.Payload,
		EventTimestamp:     timestamppb.New(time.Now()),
		AdditionalMetadata: req.AdditionalMetadata,
	}
}

func v2WriteError(err error) error {
	if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
		return connect.NewError(connect.CodeUnavailable, err)
	}

	if errors.Is(err, repov2.ErrIdempotencyKeyExpression) || errors.Is(err, repov2.ErrInvalidPriority) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	return err
}

func (i *IngestorImpl) replaySingleEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) putStreamEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	taskID, err := uuid.Parse(req.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task external run id is not a valid uuid"))
	}

	createdAt := time.Now()

	if req.CreatedAt != nil {
		createdAt = req.CreatedAt.AsTime()
	}

	if err := i.repov2.Views().PutStream(ctx, tenant.ID, taskID, req.EventIndex, createdAt, req.Message); err != nil {
		if errors.Is(err, repov2.ErrNoStreamTask) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", taskID))
		}

		return nil, err
	}

	return &contracts.PutStreamEventResponse{}, nil
}

func (i *IngestorImpl) putLogV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	return nil, errUnimplemented
}

func (i *IngestorV2) Push(ctx context.Context, req *contracts.PushEventRequest) (*contracts.Event, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return i.pushV2(ctx, tenant, req)
}

func (i *IngestorV2) BulkPush(ctx context.Context, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return i.bulkPushV2(ctx, tenant, req)
}

func (i *IngestorV2) ReplaySingleEvent(ctx context.Context, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return i.replaySingleEventV2(ctx, tenant, req)
}

func (i *IngestorV2) PutStreamEvent(ctx context.Context, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return i.putStreamEventV2(ctx, tenant, req)
}

func (i *IngestorV2) PutLog(ctx context.Context, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return i.putLogV2(ctx, tenant, req)
}
