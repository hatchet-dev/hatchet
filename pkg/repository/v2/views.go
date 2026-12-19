package v2

import (
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

func newViewController(shared *sharedRepository, log EventLog, partitions *PartitionCache, pubsub msgqueue.PubSub) ViewController {
	vc := &viewController{sharedRepository: shared, log: log, partitions: partitions, pubsub: pubsub}
	vc.reports = newReportBatcher(vc)

	if pubsub != nil {
		vc.wakes = &wakeQueue{pubsub: pubsub, l: shared.l}
	}

	return vc
}
