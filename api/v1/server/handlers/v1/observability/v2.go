package observability

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the trace read: a tenant on the v2 engine has its spans in the v2 trace tables
// (section 9 of sql/schema/v2.sql), the SDKs' through the OTLP collector and the engine's through the
// OLAP writer. The handler splits at its top, after auth; the v1 path is unchanged.

func (t *V1ObservabilityService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

func (t *V1ObservabilityService) getTraceV2(ctx echo.Context, tenantID, runID uuid.UUID, limit, offset int64) (gen.V1ObservabilityGetTraceResponseObject, error) {
	olap := t.config.V2.OLAP()

	traceID, err := olap.LookUpTraceID(ctx.Request().Context(), tenantID, runID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return gen.V1ObservabilityGetTrace404JSONResponse(apierrors.NewAPIErrors("trace not found")), nil
		}

		return nil, err
	}

	result, err := olap.ListSpansByTraceID(ctx.Request().Context(), tenantID, traceID, offset, limit)

	if err != nil {
		return nil, err
	}

	if len(result.Rows) == 0 {
		return gen.V1ObservabilityGetTrace200JSONResponse(gen.OtelSpanList{}), nil
	}

	return gen.V1ObservabilityGetTrace200JSONResponse(transformers.ToV1OtelSpanList(result.Rows, nil, limit, offset, result.Total)), nil
}
