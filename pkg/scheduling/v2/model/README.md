# V2 partition models

Each model checks the code at the commits below. **Holds** means TLC found no violation within the config's bounds. **Breaks** identifies an open bug or an accepted trade-off, as marked. A green `check.sh` means all nine verdicts match `expected.txt`, including the four that break.

## PartitionOwnership

**Can another scheduler take a partition between a batch's fence and commit?** `FenceHolds` **holds**.

At `535ff2cdf` (#5777), `pkg/scheduling/v2/pool.go` reconciles ownership through `v2_claim_partitions` in `sql/schema/v2.sql`. A successful `v2_assert_partition_owner` holds the partition row `FOR SHARE` until commit. A claim skips that locked row even if the owner's lease expires.

## OwnershipGeneration

**Does every write in a scheduler pass commit while the scheduler owns the partition?** `OwnerOnlyWrites` **breaks**.

At `a2a22bef8`, `pkg/scheduling/v2/pool.go` restarts the manager when the grant changes. A pass in `namespace_manager.go` sends its grant to `WriteDecisions` in `pkg/repository/v2/pass.go`. The batch checks both process and generation through `queueFence` in `ownership.go`.

**Open bug in #5779.** A commits its batch with a cancellation still to run. A's lease expires and B claims the partition. A then commits the cancellation in a separate transaction. The task attempt still matches, and the transaction never checks partition ownership.

## LeaseLiveness

**Does every partition eventually have a live owner that keeps polling it?** `healthy` and `claim-fails` **hold**. In `stuck-loops`, `EventuallyServed` **breaks**.

At `535ff2cdf`, `v2_claim_partitions` in `sql/schema/v2.sql` renews the lease in the claim itself. A process whose claims always fail never counts toward `FairShare` in `pkg/repository/v2/ownership.go`. The model checks `reconcile` and `releaseExcess` in `pkg/scheduling/v2/pool.go` with bounded churn, fair ticks and lease expiry. Its `OneManager` check assumes claims read current leases atomically.

**Accepted liveness trade-off in #5777 and #5779.** C claims partitions but its managers never poll. The ownership tick keeps renewing C's lease independently of the partition loops in `pkg/scheduling/v2/partition_manager.go` at `a2a22bef8`. Healthy peers cannot take C's share, so those partitions stay idle until C restarts. Nothing is lost or duplicated. A stalled partition is left to monitoring: whatever stalled C's loop may stall a new owner too, so handing the partition over is not a fix.

## TailReader

**Can a cursor advance past an undelivered event or an ID still held by a writer?** `NoSkippedEvent` and `AppliedIsQuiet` **hold**.

At `a2a22bef8`, `eventLog` in `pkg/repository/v2/log.go` queues `Pipeline.takeTransactionID` in `pipeline.go` before inserting. `PollNamespaces` in `scheduler.go` takes a snapshot before rereading the window and obtains a transaction ID after the reads. `pkg/scheduling/v2/reader.go` uses those bounds to advance the cursor, including after wake-ups.

## Handover

**Does the new owner see every committed event after a graceful release?** `NoLostEvent` **breaks**. **Can a row commit after its chunk is sealed?** `SealHolds` **holds** in a separate run with identical bounds.

At `a2a22bef8`, `pkg/scheduling/v2/partition_manager.go` stops the old manager and starts the new one. The new manager calls `LoadSnapshot` in `pkg/repository/v2/scheduler.go`, lists tail chunks, then starts the cursor in `reader.go`.

**Open bug in #5779.** A writer inserts ID 1 and a chunk roll consumes ID 2. The old owner deletes its checkpoint on release. The new owner takes its snapshot, ID 1 commits, and the new owner reads horizon 2. With a one-ID window the cursor starts at 1 and reads only higher IDs, missing the event. In the scheduler this requires the horizon to advance at least 131,072 IDs beyond the unseen event.

At `535ff2cdf`, `PartitionCache` in `pkg/repository/v2/partition.go` can still point at an old chunk. In `sql/schema/v2.sql`, `v2_seal_chunks` waits for existing inserts to finish and installs a trigger that rejects later ones. `SealHolds` checks that no sealed chunk contains an uncommitted insert. Any such insert could commit in the next step.

## AsyncCommit

**Can the database accept a report for an assignment it lost?** `NoGhostAccept` **breaks**.

At `a2a22bef8`, `pkg/repository/v2/pass.go` commits assignment-only batches without waiting for a WAL flush. On reload, `pkg/scheduling/v2/scheduler.go` marks queued tasks for an attempt increment in `AssignTaskGuarded` (`pkg/repository/sqlcv2/tasks.sql`). Worker reports in `pkg/repository/v2/ingest.go` call `v2_lock_task` in `sql/schema/v2.sql`.

**Open bug across #5779 and #5778.** The scheduler loads a queued task at attempt 0 and assigns attempt 1 to W1. Postgres crashes before the assignment flushes. The scheduler reloads attempt 0 and assigns attempt 1 to W2. W1's late report matches the attempt and passes the ASSIGNED or RUNNING check. The lock never checks which worker owns it.

## Run TLC

Use Java 11 or later and [tla2tools.jar 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4). Put the jar in this directory or set `TLA2TOOLS_JAR`. Run these commands from the model directory.

```sh
./check.sh             # all configs
./check.sh Handover    # filter by config name
# Print a counterexample
"${JAVA:-java}" -cp "${TLA2TOOLS_JAR:-tla2tools.jar}" tlc2.TLC -workers 1 \
  -config OwnershipGeneration.current.cfg OwnershipGeneration.tla
```
