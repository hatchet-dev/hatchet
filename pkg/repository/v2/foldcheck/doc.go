// Package foldcheck checks that the SQL view updates of the v2 ingest commands agree with
// v2.TaskState.Apply. It drives the commands against Postgres, reads the namespace's log back as
// a tail reader sees it (event rows with their headers), folds every topic, and compares the
// result with the view rows, column by column.
//
// Where the two disagree on this stack, a scenario names the column and why; the check fails on a
// disagreement nobody named, and on a named one that no longer happens.
//
// Run (needs Docker; starts one Postgres container for the package):
//
//	go test ./pkg/repository/v2/foldcheck/ -count=1 -v
package foldcheck
