package ingestor

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/datautils"
	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/constants"
	grpcmiddleware "github.com/hatchet-dev/hatchet/pkg/grpc/middleware"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (i *IngestorImpl) Push(ctx context.Context, req *contracts.PushEventRequest) (*contracts.Event, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	i.analytics.Count(ctx, analytics.Event, analytics.Create, analytics.Props(
		"has_priority", req.Priority != nil,
		"has_scope", req.Scope != nil,
		"has_additional_meta", req.AdditionalMetadata != nil,
	))

	var additionalMeta []byte

	if req.AdditionalMetadata != nil {
		additionalMeta = []byte(*req.AdditionalMetadata)
	}

	if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	payloadBytes := []byte(req.Payload)

	if err := v1.ValidateJSONB(payloadBytes, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if req.Priority != nil && (*req.Priority < 1 || *req.Priority > 3) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority must be between 1 and 3, got %d", *req.Priority))
	}

	event, err := i.IngestEvent(ctx, tenant, req.Key, []byte(req.Payload), additionalMeta, req.Priority, req.Scope, nil)

	if err == v1.ErrResourceExhausted {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("resource exhausted: event limit exceeded for tenant"))
	}

	if err != nil {
		return nil, err
	}

	e, err := toEvent(event)

	if err != nil {
		return nil, err
	}

	var additionalMetaStr string

	if req.AdditionalMetadata != nil {
		additionalMetaStr = *req.AdditionalMetadata
	}

	grpcmiddleware.TriggerResourceCallback(ctx, constants.ResourceTypeEvent, event.ID.String(), datautils.ExtractCorrelationId(additionalMetaStr))

	return e, nil
}

func (i *IngestorImpl) BulkPush(ctx context.Context, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	for _, e := range req.Events {
		i.analytics.Count(ctx, analytics.Event, analytics.Create, analytics.Props(
			"has_priority", e.Priority != nil,
			"has_scope", e.Scope != nil,
			"has_additional_meta", e.AdditionalMetadata != nil,
		))
	}

	tenantId := tenant.ID

	if len(req.Events) == 0 {

		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("No events to ingest"))
	}

	if len(req.Events) > 1000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: too many events - %d is over maximum (1000)", len(req.Events)))
	}

	events := make([]*CreateEventOpts, 0)

	for _, e := range req.Events {
		var additionalMeta []byte
		if e.AdditionalMetadata != nil {
			additionalMeta = []byte(*e.AdditionalMetadata)
		}

		if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}

		payloadBytes := []byte(e.Payload)

		if err := v1.ValidateJSONB(payloadBytes, "payload"); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}

		if e.Priority != nil && (*e.Priority < 1 || *e.Priority > 3) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority must be between 1 and 3, got %d", *e.Priority))
		}

		events = append(events, &CreateEventOpts{
			TenantId:           tenantId,
			Key:                e.Key,
			Data:               payloadBytes,
			AdditionalMetadata: additionalMeta,
			Priority:           e.Priority,
			Scope:              e.Scope,
		})
	}

	opts := &BulkCreateEventOpts{
		TenantId: tenantId,
		Events:   events,
	}

	if err := i.v.Validate(opts); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	for _, e := range opts.Events {

		if err := i.v.Validate(e); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: events failing validation %s", err))
		}
	}

	createdEvents, err := i.BulkIngestEvent(ctx, tenant, events)

	if err == v1.ErrResourceExhausted {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("resource exhausted: event limit exceeded for tenant"))
	}
	if err != nil {
		return nil, err
	}

	var contractEvents []*contracts.Event
	for _, e := range createdEvents {

		contractEvent, err := toEvent(e)

		if err != nil {
			return nil, err
		}

		contractEvents = append(contractEvents, contractEvent)

		var additionalMetaStr string

		if e.AdditionalMetadata != nil {
			additionalMetaStr = string(e.AdditionalMetadata)
		}

		grpcmiddleware.TriggerResourceCallback(ctx, constants.ResourceTypeEvent, e.ID.String(), datautils.ExtractCorrelationId(additionalMetaStr))
	}

	return &contracts.Events{Events: contractEvents}, nil
}

func (i *IngestorImpl) ReplaySingleEvent(ctx context.Context, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("ReplaySingleEvent is not implemented"))
}

func (i *IngestorImpl) PutStreamEvent(ctx context.Context, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	i.analytics.Count(ctx, analytics.StreamEvent, analytics.Create)
	return i.putStreamEventV1(ctx, tenant, req)
}

func (i *IngestorImpl) PutLog(ctx context.Context, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	i.analytics.Count(ctx, analytics.Log, analytics.Create)
	return i.putLogV1(ctx, tenant, req)
}

const maxBulkPutLogLines = 1000

func (i *IngestorImpl) BulkPutLog(ctx context.Context, req *contracts.BulkPutLogRequest) (*contracts.BulkPutLogResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if len(req.Logs) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("No log lines to ingest"))
	}

	if len(req.Logs) > maxBulkPutLogLines {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: too many log lines - %d is over maximum (%d)", len(req.Logs), maxBulkPutLogLines))
	}

	if !i.isLogIngestionEnabled {
		return &contracts.BulkPutLogResponse{}, nil
	}

	// the gate charged one token to admit the call; each line costs what a PutLog call does
	if len(req.Logs) > 1 {
		if err := grpcmiddleware.ChargeRateLimit(ctx, len(req.Logs)-1); err != nil {
			return nil, err
		}
	}

	return i.putLogsV1(ctx, tenant, req.Logs)
}

func toEvent(e *sqlcv1.Event) (*contracts.Event, error) {
	tenantId := e.TenantId.String()
	eventId := e.ID.String()

	var additionalMeta *string

	if e.AdditionalMetadata != nil {
		additionalMetaStr := string(e.AdditionalMetadata)
		additionalMeta = &additionalMetaStr
	}

	return &contracts.Event{
		TenantId:           tenantId,
		EventId:            eventId,
		Key:                e.Key,
		Payload:            string(e.Data),
		EventTimestamp:     timestamppb.New(e.CreatedAt.Time),
		AdditionalMetadata: additionalMeta,
	}, nil
}

type BulkCreateEventOpts struct {
	TenantId uuid.UUID `validate:"required"`
	Events   []*CreateEventOpts
}

type CreateEventOpts struct {
	ReplayedEvent         *uuid.UUID `validate:"omitempty"`
	Priority              *int32     `validate:"omitempty,min=1,max=3"`
	Scope                 *string    `validate:"omitempty"`
	TriggeringWebhookName *string    `validate:"omitempty"`
	TenantId              uuid.UUID  `validate:"required"`
	Key                   string     `validate:"required"`
	Data                  []byte
	AdditionalMetadata    []byte
}
