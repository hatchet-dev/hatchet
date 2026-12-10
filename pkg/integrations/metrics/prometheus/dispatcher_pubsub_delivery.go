package prometheus

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// The result label is sent or error.
	DispatcherPubSubDeliveryMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "hatchet_dispatcher_pubsub_delivery_messages_total",
		Help: "Messages for a dispatcher sent over pub/sub instead of its durable queue, by message type and result",
	}, []string{"msg_type", "result"})

	DispatcherPulledAssignments = promauto.NewCounter(prometheus.CounterOpts{
		Name: "hatchet_dispatcher_pulled_assignments_total",
		Help: "Task assignments a dispatcher found in the database without having received them over pub/sub",
	})
)
