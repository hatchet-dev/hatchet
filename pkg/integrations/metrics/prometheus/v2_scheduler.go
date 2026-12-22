package prometheus

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// V2OldestClosingChunkAge is how long the oldest CLOSING chunk of any partition has waited for its
// seal, as last read by this scheduler. It normally stays below the seal grace plus one chunk
// check interval; a value that keeps growing means a chunk is not being sealed.
var V2OldestClosingChunkAge = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "hatchet_v2_oldest_closing_chunk_age_seconds",
	Help: "Seconds the oldest CLOSING v2 event-log chunk has waited for its seal",
})
