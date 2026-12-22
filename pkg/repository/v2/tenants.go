package v2

import (
	"context"
	"time"

	"github.com/rs/zerolog"
)

// optInPollInterval is how often a process without v2 tenants looks for the first opt-in.
const optInPollInterval = 5 * time.Second

// OptIns reads the opt-ins, which are recorded on the v1 tenant.
type OptIns interface {
	AnyOptedInToV2(ctx context.Context) (bool, error)
}

type TenantRepository interface {
	// Any reports whether any tenant is on v2. The v2 process loops wait for it, so a deployment
	// without v2 tenants writes no v2 row.
	Any(ctx context.Context) bool
}

type tenantRepository struct {
	optIns OptIns
	l      *zerolog.Logger
}

func (r *tenantRepository) Any(ctx context.Context) bool {
	found, err := r.optIns.AnyOptedInToV2(ctx)

	if err != nil && ctx.Err() == nil {
		r.l.Error().Err(err).Msg("v2: could not check for opted-in tenants")
	}

	return found
}
