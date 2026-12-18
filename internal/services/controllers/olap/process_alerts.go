package olap

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5/pgtype"

	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (o *OLAPControllerImpl) runTenantProcessAlerts(ctx context.Context) func() {
	return func() {
		o.l.Debug().Ctx(ctx).Msgf("partition: processing tenant alerts")

		// list all tenants: the v1 ones, and the ones on the v2 engine when there is one (the
		// controller's other loops leave them out; alerts are sent for both engines' runs)
		tenants, err := o.p.ListTenantsForController(ctx)

		if err != nil {
			o.l.Error().Ctx(ctx).Err(err).Msg("could not list tenants")
			return
		}

		if o.repov2 != nil {
			v2Tenants, err := o.p.ListV2TenantsForController(ctx)

			if err != nil {
				o.l.Error().Ctx(ctx).Err(err).Msg("could not list v2 tenants")
				return
			}

			tenants = append(tenants, v2Tenants...)
		}

		o.processTenantAlertOperations.SetTenants(tenants)

		for _, tenantId := range tenants {
			o.processTenantAlertOperations.RunOrContinue(tenantId.String())
		}
	}
}

func (o *OLAPControllerImpl) processTenantAlerts(ctx context.Context, tenantId string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ctx, span := telemetry.NewSpan(ctx, "process-tenant-alerts")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	tenantIdUUID, err := uuid.Parse(tenantId)
	if err != nil {
		return false, fmt.Errorf("invalid tenant id %s: %w", tenantId, err)
	}

	isActive, lastAlerted, err := o.repo.Ticker().IsTenantAlertActive(ctx, tenantIdUUID)

	if err != nil {
		return false, fmt.Errorf("could not check if tenant is active: %w", err)
	}

	if !isActive {
		return false, nil
	}

	now := time.Now().UTC()
	// finished_at is stamped before its transaction commits; querying behind now avoids skipping late commits.
	lag := time.Minute

	lastAlerted = lastAlerted.UTC()

	if lastAlerted.Before(now.Add(-24 * time.Hour)) {
		lastAlerted = now.Add(-24 * time.Hour)
	}

	var failedRuns []*v1.WorkflowRunData

	if o.repov2 != nil && o.repov2.Tenants().IsV2(ctx, tenantIdUUID) {
		// a tenant on the v2 engine: its runs are in the v2 OLAP tables, which the OLAP writer fills
		// behind the log; the wider lag is the writer's slack (a restart, a catch-up), as the minute
		// is v1's queue's. A failure projected later than that is not alerted.
		lag = v2AlertLag
		failedRuns, err = o.listFailedRunsV2(ctx, tenantIdUUID, lastAlerted.Add(-lag), now.Add(-lag), 1000)
	} else {
		failedRuns, err = o.repo.OLAP().ListFailedWorkflowRunsByFinishedAt(ctx, tenantIdUUID, lastAlerted.Add(-lag), now.Add(-lag), 1000)
	}

	if err != nil {
		return false, fmt.Errorf("could not list workflow runs: %w", err)
	}

	err = o.ta.SendWorkflowRunAlertV1(tenantIdUUID, failedRuns, now)

	if err != nil {
		return false, fmt.Errorf("could not send alert: %w", err)
	}

	return false, nil
}

// v2AlertLag is how far behind now the failure alerts of a v2 tenant look (see processTenantAlerts).
const v2AlertLag = 5 * time.Minute

// listFailedRunsV2 is ListFailedWorkflowRunsByFinishedAt for a tenant on the v2 engine: the runs that
// are not a DAG's step and ended FAILED in the window, as the alert's items need them (the id, the
// display name, when they finished).
func (o *OLAPControllerImpl) listFailedRunsV2(ctx context.Context, tenantId uuid.UUID, finishedAfter, finishedThrough time.Time, limit int) ([]*v1.WorkflowRunData, error) {
	runs, err := o.repov2.OLAP().ListFailedRuns(ctx, tenantId, finishedAfter, finishedThrough, limit)

	if err != nil {
		return nil, err
	}

	out := make([]*v1.WorkflowRunData, 0, len(runs))

	for _, run := range runs {
		data := &v1.WorkflowRunData{
			TenantID:          run.TenantID,
			ExternalID:        run.ID,
			DisplayName:       run.APIDisplayName(),
			WorkflowID:        run.TaskVersionID,
			WorkflowVersionId: run.TaskVersionID,
			InsertedAt:        pgtype.Timestamptz{Time: run.CreatedAt(), Valid: true},
			CreatedAt:         pgtype.Timestamptz{Time: run.CreatedAt(), Valid: true},
		}

		if run.FinishedAt != nil {
			data.FinishedAt = pgtype.Timestamptz{Time: *run.FinishedAt, Valid: true}
		}

		out = append(out, data)
	}

	return out, nil
}
