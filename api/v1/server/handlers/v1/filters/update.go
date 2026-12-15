package filtersv1

import (
	"encoding/json"
	"fmt"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (t *V1FiltersService) V1FilterUpdate(ctx echo.Context, request gen.V1FilterUpdateRequestObject) (gen.V1FilterUpdateResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	filter := ctx.Get("v1-filter").(*sqlcv1.V1Filter)

	if request.Body.Expression != nil {
		if _, err := t.celParser.ParseEventExpression(*request.Body.Expression); err != nil {
			return gen.V1FilterUpdate400JSONResponse(apierrors.NewAPIErrors(fmt.Sprintf("invalid filter expression: %s", err))), nil
		}
	}

	var payload []byte
	if request.Body.Payload != nil && authz.CanViewPayloads(ctx) {
		marshalledPayload, err := json.Marshal(request.Body.Payload)

		if err != nil {
			return gen.V1FilterUpdate400JSONResponse(apierrors.NewAPIErrors("failed to marshal payload to json")), nil
		}
		payload = marshalledPayload
	}

	filter, err := t.config.V1.Filters().UpdateFilter(
		ctx.Request().Context(),
		tenant.ID,
		filter.ID,
		v1.UpdateFilterOpts{
			Scope:      request.Body.Scope,
			Expression: request.Body.Expression,
			Payload:    payload,
		},
	)

	if err != nil {
		return nil, fmt.Errorf("failed to update filter: %w", err)
	}

	transformed := transformers.ToV1Filter(filter, transformers.WithPayloads(authz.CanViewPayloads(ctx)))

	return gen.V1FilterUpdate200JSONResponse(transformed), nil
}
