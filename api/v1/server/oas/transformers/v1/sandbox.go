package transformers

import (
	"encoding/json"
	"math"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func ToV1SandboxProvider(p *sqlcv1.V1SandboxProvider) gen.V1SandboxProvider {
	out := gen.V1SandboxProvider{
		Metadata:          gen.APIResourceMeta{Id: p.ID.String(), CreatedAt: p.CreatedAt.Time, UpdatedAt: p.UpdatedAt.Time},
		TenantId:          p.TenantID,
		Name:              p.Name,
		Kind:              p.Kind,
		Config:            map[string]interface{}{},
		MaxIdleTtlSeconds: p.MaxIdleTtlSeconds,
		Labels:            map[string]string{},
		Enabled:           p.Enabled,
	}
	_ = json.Unmarshal(p.Config, &out.Config)
	_ = json.Unmarshal(p.Labels, &out.Labels)
	if p.DefaultTemplate.Valid {
		out.DefaultTemplate = &p.DefaultTemplate.String
	}
	out.Status.Healthy = p.Healthy
	if p.StatusError.Valid {
		out.Status.Error = &p.StatusError.String
	}
	if p.StatusChangedAt.Valid {
		out.Status.ChangedAt = &p.StatusChangedAt.Time
	}
	return out
}

func ToV1SandboxProviderList(providers []*sqlcv1.V1SandboxProvider, total, limit, offset int64) gen.V1SandboxProviderList {
	rows := make([]gen.V1SandboxProvider, len(providers))
	for i, p := range providers {
		rows[i] = ToV1SandboxProvider(p)
	}
	var currentPage, nextPage, totalPages int64
	if limit > 0 {
		currentPage = offset / limit
		nextPage = currentPage + 1
		totalPages = int64(math.Ceil(float64(total) / float64(limit)))
	}
	return gen.V1SandboxProviderList{
		Rows: &rows,
		Pagination: &gen.PaginationResponse{
			CurrentPage: &currentPage,
			NextPage:    &nextPage,
			NumPages:    &totalPages,
		},
	}
}

func ToV1SandboxProviderEventList(events []*sqlcv1.V1SandboxEvent) gen.V1SandboxProviderEventList {
	rows := make([]gen.V1SandboxProviderEvent, len(events))
	for i, e := range events {
		row := gen.V1SandboxProviderEvent{
			Id:        e.ID,
			CreatedAt: e.CreatedAt.Time,
			Kind:      e.Kind,
			Message:   e.Message,
			Details:   map[string]interface{}{},
		}
		_ = json.Unmarshal(e.Details, &row.Details)
		if e.SandboxID.Valid {
			row.SandboxId = &e.SandboxID.String
		}
		rows[i] = row
	}
	return gen.V1SandboxProviderEventList{Rows: rows}
}
