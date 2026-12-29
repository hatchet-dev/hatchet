# V2 partition models

**Holds** means TLC found no violation within the config's bounds, and **breaks** marks an accepted trade-off. A green `check.sh` means all five verdicts match `expected.txt`, including the one that breaks.

The models cover partition ownership and chunk sealing, not the reader that follows the event log or the passes of the namespaces.

## PartitionOwnership

**Can a batch commit for a partition another scheduler has claimed since the batch was decided?** No: `FenceHolds` **holds**.

`pkg/scheduling/v2/pool.go` reconciles ownership through `v2_claim_partitions` in `sql/schema/v2.sql`. A successful `v2_assert_partition_owner` holds the partition row `FOR SHARE` until commit. A claim skips that locked row even if the owner's lease expires. Every claim gives the partition a new generation, and the fence checks it, so a batch decided before the partition changed hands is refused even when its scheduler has claimed the partition back. Deleting an expired process clears it as owner, but `NOWAIT` aborts the delete if a batch holds a row it needs.

## LeaseLiveness

**Does every partition eventually have a live owner that keeps polling it?** `healthy` and `claim-fails` **hold**. In `stuck-loops`, `EventuallyServed` **breaks**.

`v2_claim_partitions` in `sql/schema/v2.sql` renews the lease in the claim itself. A process whose claims always fail never counts toward `FairShare` in `pkg/repository/v2/ownership.go`. Deleting expired processes frees partitions that were already claimable. The model checks `reconcile` and `releaseExcess` in `pkg/scheduling/v2/pool.go` with bounded churn, fair ticks and lease expiry. Both checks assume that a running scheduler renews in time (`reconcile` gives a tick a third of the lease), that its claims and releases eventually succeed, and that claims read current leases atomically. When a running scheduler's lease lapses, two schedulers can briefly run a manager for the same partition, and `PartitionOwnership` covers their writes.

**Accepted trade-off.** The lease proves that a process is alive, not that its loops are progressing. In `stuck-loops`, scheduler C claims partitions but its managers (`partition_manager.go`) never poll, while the ownership tick goes on renewing C's lease. Healthy peers cannot take C's share, so those partitions stay idle until C restarts. Nothing is lost or written twice. A stalled partition is left to monitoring: whatever stalled C's loops may stall a new owner too, so handing the partition over is not a fix.

## ChunkSeal

**Can a row commit after its chunk is sealed?** No: `SealHolds` **holds**.

`PartitionCache` in `pkg/repository/v2/partition.go` can still point at an old chunk. In `sql/schema/v2.sql`, `v2_seal_chunks` waits for existing inserts to finish and installs a trigger that rejects later ones. `SealHolds` checks that no sealed chunk contains an uncommitted insert. Any such insert could commit in the next step. The model has no grace period: the grace spares writers a retry, and the seal is safe without it.

## Run TLC

Use Java 11 or later and [tla2tools.jar 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4). Put the jar in this directory or set `TLA2TOOLS_JAR`. Run these commands from the model directory.

```sh
./check.sh             # all configs
./check.sh ChunkSeal   # filter by config name
# Run one config with full TLC output
"${JAVA:-java}" -cp "${TLA2TOOLS_JAR:-tla2tools.jar}" tlc2.TLC -workers 1 \
  -config LeaseLiveness.healthy.cfg LeaseLiveness.tla
```
