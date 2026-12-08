// Package v2 is the dispatcher of the v2 engine, which serves the workers of tenants with a
// v2_tenant row. In this branch every handler is a stub that returns Unimplemented.
package v2

import (
	"context"

	"github.com/google/uuid"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type Dispatcher struct {
	repo repov2.Repository
}

func New(repo repov2.Repository) *Dispatcher {
	return &Dispatcher{repo: repo}
}

// IsV2 reports whether the tenant's calls are served by the v2 engine.
func (d *Dispatcher) IsV2(ctx context.Context, tenantID uuid.UUID) bool {
	return d.repo.Tenants().IsV2(ctx, tenantID)
}
