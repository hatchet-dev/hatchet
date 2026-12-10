// Package ingestcheck checks the v2 ingestion layer against the rule that the event log is the
// source of truth: every view row is derivable from the events alone. It drives the layer through
// Driver and reads the log and the views straight from Postgres.
//
// Run (needs Docker; starts one Postgres container for the package):
//
//	go test ./pkg/repository/v2/ingestcheck/ -count=1 -v
//
// The concurrency check logs its seed; INGEST_CHECK_SEED reruns one, INGEST_CHECK_PARENTS and
// INGEST_CHECK_PARALLEL size the run.
package ingestcheck
