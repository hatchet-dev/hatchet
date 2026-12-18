package streams

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
)

type V1StreamsService struct {
	config  *server.ServerConfig
	usage   *o11yusage.Aggregator
	usageV2 *o11yusage.Aggregator
}

// NewV1StreamsService meters billable payload bytes on usage, and a v2 tenant's on usageV2 (the v2
// stream bytes aggregate, repov2.NewStreamUsage); nil meters nothing.
func NewV1StreamsService(config *server.ServerConfig, usage, usageV2 *o11yusage.Aggregator) *V1StreamsService {
	return &V1StreamsService{
		config:  config,
		usage:   usage,
		usageV2: usageV2,
	}
}

func (s *V1StreamsService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return s.config.V2 != nil && s.config.V2.Tenants().IsV2(ctx, tenantID)
}
