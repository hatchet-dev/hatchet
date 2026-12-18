package eventsv1

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the event handlers (docs/plans/v2-phase1/05b-olap-core.md): the list, the keys and
// each event's body from the log (the chunks of the window, read in parallel), the runs it triggered
// from the run table's trigger index. Each handler splits at its top, after auth; the v1 path is
// unchanged.

func (t *V1EventsService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// v2Event is the event the populator put in the context when the tenant is on v2, nil otherwise.
func v2Event(ctx echo.Context) *repov2.Event {
	ev, _ := ctx.Get("v1-event").(*repov2.Event)
	return ev
}

func (t *V1EventsService) listV2(ctx echo.Context, tenantID uuid.UUID, request gen.V1EventListRequestObject, limit, offset int64, since time.Time) (gen.V1EventListResponseObject, error) {
	opts := repov2.ListEventsOpts{
		Since:    since,
		Until:    request.Params.Until,
		Limit:    limit,
		Offset:   offset,
		Payloads: authz.CanViewPayloads(ctx),
	}

	if request.Params.Keys != nil {
		opts.Keys = *request.Params.Keys
	}

	if request.Params.EventIds != nil {
		opts.EventIDs = *request.Params.EventIds
	}

	if request.Params.WorkflowIds != nil {
		opts.RunTaskVersionIDs = *request.Params.WorkflowIds
	}

	// as the run list's filter: RUNNING names the evicted runs too
	if request.Params.WorkflowRunStatuses != nil {
		for _, s := range *request.Params.WorkflowRunStatuses {
			opts.RunStatuses = append(opts.RunStatuses, sqlcv2.V2OlapRunStatus(s))

			if sqlcv2.V2OlapRunStatus(s) == sqlcv2.V2OlapRunStatusRUNNING {
				opts.RunStatuses = append(opts.RunStatuses, sqlcv2.V2OlapRunStatusEVICTED)
			}
		}
	}

	if request.Params.AdditionalMetadata != nil {
		opts.AdditionalMetadata = make(map[string]string)

		for _, m := range *request.Params.AdditionalMetadata {
			kv := strings.SplitN(m, ":", 2)

			if len(kv) != 2 || kv[0] == "" || kv[1] == "" {
				return nil, fmt.Errorf("invalid additional metadata format: %s, expected key:value", m)
			}

			opts.AdditionalMetadata[kv[0]] = kv[1]
		}
	}

	events, total, err := t.config.V2.OLAP().ListEvents(ctx.Request().Context(), tenantID, opts)

	if err != nil {
		return nil, fmt.Errorf("failed to list events: %w", err)
	}

	rows := make([]gen.V1Event, 0, len(events))

	for _, ev := range events {
		rows = append(rows, transformers.V2EventToGen(ev, transformers.WithPayloads(opts.Payloads)))
	}

	pagination := transformers.V2Pagination(total, limit, offset)

	return gen.V1EventList200JSONResponse(gen.V1EventList{Rows: &rows, Pagination: &pagination}), nil
}

func (t *V1EventsService) keysV2(ctx context.Context, tenantID uuid.UUID) (gen.V1EventKeyListResponseObject, error) {
	keys, err := t.config.V2.OLAP().ListEventKeys(ctx, tenantID)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.EventKey, len(keys))
	copy(rows, keys)

	return gen.V1EventKeyList200JSONResponse(gen.EventKeyList{Rows: &rows}), nil
}
