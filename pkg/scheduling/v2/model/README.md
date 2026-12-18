# V2 partition models

The models check the code in #5777. **Holds** means TLC found no violation within the config's bounds. A green `check.sh` means all four verdicts match `expected.txt`.

The models of the scheduler pass, stalled partition loops, the tail reader, the graceful release and asynchronous commit live with that code in #5779.

## PartitionOwnership

**Can another scheduler take a partition between a batch's fence and commit?** `FenceHolds` **holds**.

`pkg/scheduling/v2/pool.go` reconciles ownership through `v2_claim_partitions` in `sql/schema/v2.sql`. A successful `v2_assert_partition_owner` holds the partition row `FOR SHARE` until commit. A claim skips that locked row even if the owner's lease expires. The sweep clears expired owners, but `NOWAIT` aborts the sweep if a batch holds a row it needs.

## LeaseLiveness

**Does every partition eventually have a live owner that keeps polling it?** `healthy` and `claim-fails` **hold**.

`v2_claim_partitions` in `sql/schema/v2.sql` renews the lease in the claim itself. A process whose claims always fail never counts toward `FairShare` in `pkg/repository/v2/ownership.go`. The sweep deletes expired processes whose partitions are already claimable. The model checks `reconcile` and `releaseExcess` in `pkg/scheduling/v2/pool.go` with bounded churn, fair ticks and lease expiry. Both checks assume that a running scheduler renews in time, that its claims and releases eventually succeed, and that claims read current leases atomically. When a running scheduler's lease lapses, two schedulers can briefly run a manager for the same partition, and `PartitionOwnership` covers their writes.

The lease proves that a process is alive, not that its loops are progressing. #5779 models a scheduler whose partition loops stall while its lease keeps renewing.

## Handover

**Can a row commit after its chunk is sealed?** `SealHolds` **holds**.

`PartitionCache` in `pkg/repository/v2/partition.go` can still point at an old chunk. In `sql/schema/v2.sql`, `v2_seal_chunks` waits for existing inserts to finish and installs a trigger that rejects later ones. `SealHolds` checks that no sealed chunk contains an uncommitted insert. Any such insert could commit in the next step.

The spec also defines `NoLostEvent` for the graceful release, which #5779 checks.

## Run TLC

Use Java 11 or later and [tla2tools.jar 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4). Put the jar in this directory or set `TLA2TOOLS_JAR`. Run these commands from the model directory.

```sh
./check.sh             # all configs
./check.sh Handover    # filter by config name
# Run one config with full TLC output
"${JAVA:-java}" -cp "${TLA2TOOLS_JAR:-tla2tools.jar}" tlc2.TLC -workers 1 \
  -config LeaseLiveness.healthy.cfg LeaseLiveness.tla
```
