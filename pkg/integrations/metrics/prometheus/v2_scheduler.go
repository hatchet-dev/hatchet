package prometheus

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// V2OldestClosingChunkAge is the age of the oldest CLOSING event-log chunk across all partitions.
// It should stay below V2ChunkSealGrace + V2ChunkCheckInterval; sustained growth means sealing is stuck.
var V2OldestClosingChunkAge = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "hatchet_v2_oldest_closing_chunk_age_seconds",
	Help: "Seconds the oldest CLOSING v2 event-log chunk has waited for its seal",
})
