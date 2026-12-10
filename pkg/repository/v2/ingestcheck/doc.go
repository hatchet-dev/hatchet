// Package ingestcheck checks the v2 ingestion commands against Postgres. It drives them through
// Driver, then reads the event log and the views straight from the tables. Each scenario states
// the events and view rows it expects; the concurrency run checks invariants that hold whatever
// the interleaving.
//
// Run (needs Docker; starts one Postgres container for the package):
//
//	go test ./pkg/repository/v2/ingestcheck/ -count=1 -v
//
// The concurrency check logs its seed; INGEST_CHECK_SEED reruns one, INGEST_CHECK_PARENTS and
// INGEST_CHECK_PARALLEL size the run.
package ingestcheck
