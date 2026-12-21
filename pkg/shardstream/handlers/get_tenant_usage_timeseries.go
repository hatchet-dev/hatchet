package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type getShardTenantsUsageTimeseriesInput struct {
	TenantIDs []uuid.UUID `json:"tenantIds"`
	Start     time.Time   `json:"start"`
	End       time.Time   `json:"end"`
}

type shardTenantUsageDay struct {
	TenantId             uuid.UUID `json:"tenantId"`
	Day                  string    `json:"day"`
	TaskRunCount         int64     `json:"taskRunCount"`
	EventCount           int64     `json:"eventCount"`
	StreamPublishedBytes int64     `json:"streamPublishedBytes"`
	StreamDeliveredBytes int64     `json:"streamDeliveredBytes"`
}

type getShardTenantsUsageTimeseriesOutput struct {
	Days []*shardTenantUsageDay `json:"days"`
}

func (h *shard) getShardTenantsUsageTimeseries(ctx context.Context, input getShardTenantsUsageTimeseriesInput) (*getShardTenantsUsageTimeseriesOutput, error) {
	if input.Start.IsZero() {
		return nil, fmt.Errorf("start is required")
	}
	if input.End.IsZero() {
		return nil, fmt.Errorf("end is required")
	}
	if !input.Start.Before(input.End) {
		return nil, fmt.Errorf("start (%s) must be before end (%s)", input.Start, input.End)
	}
	if len(input.TenantIDs) == 0 {
		return &getShardTenantsUsageTimeseriesOutput{Days: []*shardTenantUsageDay{}}, nil
	}

	if h.meters == nil {
		return nil, errMeteringUnavailable
	}
	rows, err := h.meters.GetUsageByTenantDay(ctx, input.TenantIDs, input.Start, input.End)
	if err != nil {
		return nil, fmt.Errorf("error getting tenant usage timeseries: %w", err)
	}

	days := make([]*shardTenantUsageDay, 0, len(rows))
	for _, row := range rows {
		days = append(days, &shardTenantUsageDay{
			TenantId:             row.TenantID,
			Day:                  row.Day.UTC().Format("2006-01-02"),
			TaskRunCount:         row.TaskRunCount,
			EventCount:           row.EventCount,
			StreamPublishedBytes: row.StreamPublishedBytes,
			StreamDeliveredBytes: row.StreamDeliveredBytes,
		})
	}

	return &getShardTenantsUsageTimeseriesOutput{Days: days}, nil
}
