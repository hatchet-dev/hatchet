# V2 partition models

Each model checks the code at the commits below. **Holds** means TLC found no violation within the config's bounds. **Breaks** identifies an open bug or an accepted trade-off, as marked. A green `check.sh` means all five verdicts match `expected.txt`, including the one that breaks.

The models of the scheduler pass, the tail reader, the graceful release and asynchronous commit live with that code in #5779.

## PartitionOwnership

**Can another scheduler take a partition between a batch's fence and commit?** `FenceHolds` **holds**.

At `535ff2cdf` (#5777), `pkg/scheduling/v2/pool.go` reconciles ownership through `v2_claim_partitions` in `sql/schema/v2.sql`. A successful `v2_assert_partition_owner` holds the partition row `FOR SHARE` until commit. A claim skips that locked row even if the owner's lease expires.

## LeaseLiveness

**Does every partition eventually have a live owner that keeps polling it?** `healthy` and `claim-fails` **hold**. In `stuck-loops`, `EventuallyServed` **breaks**.

At `535ff2cdf`, `v2_claim_partitions` in `sql/schema/v2.sql` renews the lease in the claim itself. A process whose claims always fail never counts toward `FairShare` in `pkg/repository/v2/ownership.go`. The model checks `reconcile` and `releaseExcess` in `pkg/scheduling/v2/pool.go` with bounded churn, fair ticks and lease expiry. Its `OneManager` check assumes claims read current leases atomically.

**Accepted liveness trade-off in #5777 and #5779.** C claims partitions but its managers never poll. The ownership tick keeps renewing C's lease independently of the partition loops in `pkg/scheduling/v2/partition_manager.go` at `a2a22bef8`. Healthy peers cannot take C's share, so those partitions stay idle until C restarts. Nothing is lost or duplicated. A stalled partition is left to monitoring: whatever stalled C's loop may stall a new owner too, so handing the partition over is not a fix.

## Handover

**Can a row commit after its chunk is sealed?** `SealHolds` **holds**.

At `535ff2cdf`, `PartitionCache` in `pkg/repository/v2/partition.go` can still point at an old chunk. In `sql/schema/v2.sql`, `v2_seal_chunks` waits for existing inserts to finish and installs a trigger that rejects later ones. `SealHolds` checks that no sealed chunk contains an uncommitted insert. Any such insert could commit in the next step.

The spec also defines `NoLostEvent` for the graceful release, which #5779 checks.

## Run TLC

Use Java 11 or later and [tla2tools.jar 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4). Put the jar in this directory or set `TLA2TOOLS_JAR`. Run these commands from the model directory.

```sh
./check.sh             # all configs
./check.sh Handover    # filter by config name
# Print a counterexample
"${JAVA:-java}" -cp "${TLA2TOOLS_JAR:-tla2tools.jar}" tlc2.TLC -workers 1 \
  -config LeaseLiveness.stuck-loops.cfg LeaseLiveness.tla
```
