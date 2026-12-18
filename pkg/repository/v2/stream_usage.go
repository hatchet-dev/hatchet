package v2

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
)

// NewStreamUsage is the aggregator of the durable stream payload bytes of v2 tenants: the stream
// service (in the engine) adds what their producers publish and what their subscribers are sent
// inline, the payload download (in the API) what a subscriber fetches by reference, and every
// interval the aggregator flushes the counts into v2_olap_stream_bytes_minute
// (OLAPRepository.AddStreamBytes). It is the v2 counterpart of the o11y usage aggregator the cloud
// flush callback feeds from, and separate from it: the v2 paths add to this one only. nil without
// a repository, which meters nothing.
func NewStreamUsage(repo Repository, l *zerolog.Logger, interval time.Duration) *o11yusage.Aggregator {
	if repo == nil {
		return nil
	}

	flush := func(tenants map[uuid.UUID]o11yusage.TenantBytes) error {
		usage := make([]TenantStreamBytes, 0, len(tenants))

		for id, b := range tenants {
			if b.StreamPublished == 0 && b.StreamDelivered == 0 {
				continue
			}

			usage = append(usage, TenantStreamBytes{TenantID: id, PublishedBytes: b.StreamPublished, DeliveredBytes: b.StreamDelivered})
		}

		if len(usage) == 0 {
			return nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		return repo.OLAP().AddStreamBytes(ctx, usage)
	}

	return o11yusage.NewAggregator(l, interval, flush)
}
