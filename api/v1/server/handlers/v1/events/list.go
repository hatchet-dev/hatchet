package eventsv1

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	v1handlers "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (t *V1EventsService) V1EventList(ctx echo.Context, request gen.V1EventListRequestObject) (gen.V1EventListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	limit := int64(50)
	offset := int64(0)
	since := time.Now().Add(-time.Hour * 24)

	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}

	if limit < 1 {
		return gen.V1EventList400JSONResponse(apierrors.NewAPIErrors("limit must be at least 1")), nil
	}

	if request.Params.Offset != nil {
		offset = *request.Params.Offset
	}

	if request.Params.Since != nil {
		since = *request.Params.Since
	}

	if v1handlers.IsBeforeRetention(since, tenant.DataRetentionPeriod) {
		t.config.Analytics.Count(ctx.Request().Context(), analytics.Event, analytics.List, analytics.Properties{
			"outside_retention": true,
		})
	}

	opts := sqlcv1.ListEventsParams{
		Tenantid: tenantId,
		Limit: pgtype.Int8{
			Int64: limit,
			Valid: true,
		},
		Offset: pgtype.Int8{
			Int64: offset,
			Valid: true,
		},
		Since: pgtype.Timestamptz{
			Time:  since,
			Valid: true,
		},
	}

	if request.Params.Keys != nil {
		opts.Keys = *request.Params.Keys
	}

	if request.Params.Until != nil {
		opts.Until = pgtype.Timestamptz{
			Time:  *request.Params.Until,
			Valid: true,
		}
	}

	if request.Params.WorkflowIds != nil {
		opts.WorkflowIds = *request.Params.WorkflowIds
	}

	if request.Params.WorkflowRunStatuses != nil {
		statuses := make([]string, len(*request.Params.WorkflowRunStatuses))
		for i, status := range *request.Params.WorkflowRunStatuses {
			statuses[i] = string(status)
		}
		opts.Statuses = statuses
	}

	if request.Params.EventIds != nil {
		opts.EventIds = *request.Params.EventIds
	}

	if request.Params.Scopes != nil {
		opts.Scopes = *request.Params.Scopes
	}

	if request.Params.AdditionalMetadata != nil {
		additionalMeta := make(map[string]interface{})

		for _, m := range *request.Params.AdditionalMetadata {
			split := strings.SplitN(m, ":", 2)

			if len(split) != 2 {
				return nil, fmt.Errorf("invalid additional metadata format: %s, expected key:value", m)
			}

			key := split[0]
			value := split[1]

			if key == "" || value == "" {
				return nil, fmt.Errorf("invalid additional metadata format: %s, key and value must not be empty", m)
			}

			additionalMeta[key] = value
		}

		jsonbytes, err := json.Marshal(additionalMeta)

		if err != nil {
			return nil, fmt.Errorf("failed to marshal additional metadata: %w", err)
		}

		opts.AdditionalMetadata = jsonbytes
	}

	events, maybeTotal, err := t.config.V1.OLAP().ListEvents(ctx.Request().Context(), opts)

	if err != nil {
		return nil, fmt.Errorf("failed to list events: %w", err)
	}

	total := int64(len(events))

	if maybeTotal != nil {
		total = *maybeTotal
	}

	rows := transformers.ToV1EventList(events, limit, offset, total, transformers.WithPayloads(authz.CanViewPayloads(ctx)))

	return gen.V1EventList200JSONResponse(
		rows,
	), nil
}
