package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type updateTenantEntitlementsInput struct {
	TenantId            uuid.UUID                  `json:"tenantId"`
	Limits              []tenantResourceLimitInput `json:"limits"`
	AuditLogs           *bool                      `json:"auditLogs,omitempty"`
	PrometheusMetrics   *bool                      `json:"prometheusMetrics,omitempty"`
	DurableStreams      *bool                      `json:"durableStreams,omitempty"`
	DataRetentionPeriod *string                    `json:"dataRetentionPeriod,omitempty"`
}

type tenantResourceLimitInput struct {
	Resource enums.LimitResource `json:"resource"`
	Limit    int32               `json:"limit"`
	Alarm    *int32              `json:"alarm,omitempty"`
	Window   *string             `json:"window,omitempty"`
}

type updateTenantEntitlementsOutput struct{}

func (h *shard) updateTenantEntitlements(ctx context.Context, input updateTenantEntitlementsInput) (*updateTenantEntitlementsOutput, error) {
	if input.TenantId == uuid.Nil {
		return nil, fmt.Errorf("tenant id is required")
	}
	if err := applyTenantEntitlements(ctx, h.server.V1.TenantEntitlement(), input); err != nil {
		return nil, err
	}
	if err := h.applyTenantDataRetention(ctx, input); err != nil {
		return nil, err
	}
	if len(input.Limits) == 0 {
		return &updateTenantEntitlementsOutput{}, nil
	}
	limits, err := toRepositoryLimits(input.Limits)
	if err != nil {
		return nil, err
	}
	if err := h.server.V1.TenantLimit().UpdateLimits(ctx, input.TenantId, limits); err != nil {
		return nil, fmt.Errorf("error updating tenant resource limits %s: %w", input.TenantId, err)
	}
	return &updateTenantEntitlementsOutput{}, nil
}

// applyTenantEntitlements writes the shard tenant's feature entitlements, but only
// for the flags explicitly provided on the input. SetEntitlements upserts the full
// entitlement row, so it starts from the tenant's current entitlements: any flag
// omitted from the request, including ones this call doesn't set at all, keeps its
// current value rather than being reset to false. When no entitlement flags are
// provided the entitlement row is left untouched entirely.
func applyTenantEntitlements(ctx context.Context, repo repository.TenantEntitlementRepository, input updateTenantEntitlementsInput) error {
	if input.AuditLogs == nil && input.PrometheusMetrics == nil && input.DurableStreams == nil {
		return nil
	}

	entitlements, err := repo.GetEntitlements(ctx, input.TenantId)
	if err != nil {
		return fmt.Errorf("error loading current entitlements %s: %w", input.TenantId, err)
	}

	if input.AuditLogs != nil {
		entitlements.AuditLogs = *input.AuditLogs
	}

	if input.PrometheusMetrics != nil {
		entitlements.PrometheusMetrics = *input.PrometheusMetrics
	}

	if input.DurableStreams != nil {
		entitlements.DurableStreams = *input.DurableStreams
	}

	if err := repo.SetEntitlements(ctx, input.TenantId, entitlements); err != nil {
		return fmt.Errorf("error updating tenant entitlements %s: %w", input.TenantId, err)
	}

	return nil
}

func (h *shard) applyTenantDataRetention(ctx context.Context, input updateTenantEntitlementsInput) error {
	if input.DataRetentionPeriod == nil {
		return nil
	}

	tenant, err := h.server.V1.Tenant().GetTenantByID(ctx, input.TenantId)
	if err != nil {
		return fmt.Errorf("error loading tenant %s for data retention update: %w", input.TenantId, err)
	}

	syncRepo := h.server.V1.Sync()
	if _, err := syncRepo.SyncUpsertTenant(ctx, syncRepo.Pool(), sqlcv1.SyncUpsertTenantParams{
		ID:                  tenant.ID,
		Createdat:           tenant.CreatedAt,
		Updatedat:           sqlchelpers.TimestampFromTime(time.Now().UTC()),
		Name:                tenant.Name,
		Slug:                tenant.Slug,
		Dataretentionperiod: *input.DataRetentionPeriod,
		Version:             tenant.Version,
		Uiversion:           tenant.UiVersion,
		OnboardingData:      tenant.OnboardingData,
		Environment:         tenant.Environment,
		Analyticsoptout:     tenant.AnalyticsOptOut,
		Alertmemberemails:   tenant.AlertMemberEmails,
		Canupgradev1:        tenant.CanUpgradeV1,
	}); err != nil {
		return fmt.Errorf("error updating tenant %s data retention: %w", input.TenantId, err)
	}

	return nil
}

func toRepositoryLimits(inputs []tenantResourceLimitInput) ([]repository.Limit, error) {
	limits := make([]repository.Limit, 0, len(inputs))
	for _, input := range inputs {
		limit := repository.Limit{
			Resource: input.Resource,
			Limit:    input.Limit,
			Alarm:    input.Alarm,
		}
		if input.Window != nil && *input.Window != "" {
			window, err := time.ParseDuration(*input.Window)
			if err != nil {
				return nil, fmt.Errorf("invalid window for resource %s: %w", input.Resource, err)
			}
			limit.Window = &window
		}
		limits = append(limits, limit)
	}
	return limits, nil
}
