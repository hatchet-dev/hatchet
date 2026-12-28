package v2

// viewController projects what users and workers do onto the views, in Postgres. Every write is one
// transaction (write.go).
type viewController struct {
	*sharedRepository
	log        EventLog
	partitions *PartitionCache
	// wakes is nil when there is no pub/sub to publish on (tools)
	wakes *wakeQueue
}
