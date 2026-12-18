package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// getShardTenantActivityDaysInput bounds the query to a window and a tenant
// set. Tenants not on this shard simply return no rows.
type getShardTenantActivityDaysInput struct {
	TenantIDs []uuid.UUID `json:"tenantIds"`
	Start     time.Time   `json:"start"`
	End       time.Time   `json:"end"`
}

// tenantActivityDay is one tenant's run counts for one UTC day.
// Days where nothing ran are omitted rather than sent as zero rows.
type tenantActivityDay struct {
	TenantID uuid.UUID `json:"tenantId"`

	// Day is the UTC date, formatted YYYY-MM-DD.
	Day string `json:"day"`

	SucceededRuns int64 `json:"succeededRuns"`
	FailedRuns    int64 `json:"failedRuns"`
}

// getShardTenantActivityDaysOutput carries the per-tenant, per-UTC-day
// succeeded and failed run counts for the requested window.
type getShardTenantActivityDaysOutput struct {
	Days []*tenantActivityDay `json:"days"`
}

// Activity is keyed by run insert time. Report failures separately so a daily
// cron that never succeeds doesn't count as a day of successful activity.
func (h *shard) getShardTenantActivityDays(ctx context.Context, input getShardTenantActivityDaysInput) (*getShardTenantActivityDaysOutput, error) {
	if len(input.TenantIDs) == 0 {
		return nil, fmt.Errorf("tenantIds is required: an unbounded scan across every tenant on the shard is never intended")
	}
	if input.Start.IsZero() {
		return nil, fmt.Errorf("start is required")
	}
	if input.End.IsZero() {
		return nil, fmt.Errorf("end is required")
	}
	if !input.Start.Before(input.End) {
		return nil, fmt.Errorf("start (%s) must be before end (%s)", input.Start, input.End)
	}

	if h.meters == nil {
		return nil, errMeteringUnavailable
	}
	rows, err := h.meters.GetTenantActivityDays(ctx, input.TenantIDs, input.Start, input.End)
	if err != nil {
		return nil, fmt.Errorf("error getting tenant activity days: %w", err)
	}

	days := make([]*tenantActivityDay, 0, len(rows))
	for _, row := range rows {
		days = append(days, &tenantActivityDay{
			TenantID:      row.TenantID,
			Day:           row.Day.UTC().Format("2006-01-02"),
			SucceededRuns: row.SucceededRuns,
			FailedRuns:    row.FailedRuns,
		})
	}

	return &getShardTenantActivityDaysOutput{Days: days}, nil
}
