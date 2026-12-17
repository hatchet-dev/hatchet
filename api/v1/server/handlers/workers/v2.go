package workers

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func (t *WorkerService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

func (t *WorkerService) workerListV2(ctx context.Context, tenantID uuid.UUID, statuses *[]gen.WorkerStatus) (gen.WorkerListResponseObject, error) {
	rows, err := t.config.V2.Views().ListWorkers(ctx, tenantID, nil)

	if err != nil {
		return nil, err
	}

	workers := make([]gen.Worker, 0, len(rows))

	for _, row := range rows {
		w := workerV2(row)

		if statuses != nil && len(*statuses) > 0 && !contains(*statuses, *w.Status) {
			continue
		}

		workers = append(workers, w)
	}

	return gen.WorkerList200JSONResponse(gen.WorkerList{Rows: &workers}), nil
}

func contains(statuses []gen.WorkerStatus, s gen.WorkerStatus) bool {
	for _, x := range statuses {
		if x == s {
			return true
		}
	}

	return false
}

// workerUpdateV2 pauses a v2 worker or lets it take assignments again.
func (t *WorkerService) workerUpdateV2(ctx echo.Context, row *sqlcv2.ListTenantWorkersRow, request gen.WorkerUpdateRequestObject) (gen.WorkerUpdateResponseObject, error) {
	if apiErrors, err := t.config.Validator.ValidateAPI(request.Body); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return gen.WorkerUpdate400JSONResponse(*apiErrors), nil
	}

	tenantID := ctx.Get("tenant").(*sqlcv1.Tenant).ID
	reqCtx := ctx.Request().Context()

	if request.Body.IsPaused != nil {
		if err := t.config.V2.Views().PauseWorker(reqCtx, tenantID, row.Namespace, row.ID, *request.Body.IsPaused); err != nil {
			return nil, err
		}
	}

	rows, err := t.config.V2.Views().ListWorkers(reqCtx, tenantID, []uuid.UUID{row.ID})

	if err != nil {
		return nil, err
	}

	if len(rows) == 0 {
		return gen.WorkerUpdate400JSONResponse(apierrors.NewAPIErrors("worker not found")), nil
	}

	return gen.WorkerUpdate200JSONResponse(workerV2(rows[0])), nil
}

// workerV2 is a v2 worker in the API's shape: PAUSED while paused, else ACTIVE while it has an
// action stream.
func workerV2(row *sqlcv2.ListTenantWorkersRow) gen.Worker {
	status := gen.INACTIVE

	switch {
	case row.IsPaused:
		status = gen.PAUSED
	case row.IsActive:
		status = gen.ACTIVE
	}

	actions := row.ActionIds

	w := gen.Worker{
		Metadata: gen.APIResourceMeta{Id: row.ID.String(), CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time},
		Name:     row.Name,
		Type:     enums.WorkerTypeSELFHOSTED,
		Status:   &status,
		Actions:  &actions,
	}

	runtime := gen.WorkerRuntimeInfo{}

	if row.Language.Valid {
		lang := gen.WorkerRuntimeSDKs(row.Language.V2WorkerSdks)

		if row.Language.V2WorkerSdks == sqlcv2.V2WorkerSdksGO {
			lang = gen.GOLANG
		}

		runtime.Language = &lang
	}

	if row.LanguageVersion.Valid {
		runtime.LanguageVersion = &row.LanguageVersion.String
	}

	if row.Os.Valid {
		runtime.Os = &row.Os.String
	}

	if row.SdkVersion.Valid {
		runtime.SdkVersion = &row.SdkVersion.String
	}

	if row.RuntimeExtra.Valid {
		runtime.RuntimeExtra = &row.RuntimeExtra.String
	}

	w.RuntimeInfo = &runtime

	var labels []struct {
		Key       string    `json:"key"`
		Value     *string   `json:"value"`
		CreatedAt time.Time `json:"created_at"`
	}

	if err := json.Unmarshal(row.Labels, &labels); err == nil {
		out := make([]gen.WorkerLabel, 0, len(labels))

		for _, l := range labels {
			out = append(out, gen.WorkerLabel{
				Metadata: gen.APIResourceMeta{Id: uuid.NewSHA1(row.ID, []byte(l.Key)).String(), CreatedAt: l.CreatedAt, UpdatedAt: l.CreatedAt},
				Key:      l.Key,
				Value:    l.Value,
			})
		}

		w.Labels = &out
	}

	return w
}
