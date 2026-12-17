---
name: verify-v2-partition-models
description: Check changes to v2 partition ownership, the lease or chunk sealing against the TLA+ models in pkg/scheduling/v2/model.
---

# Check the v2 partition models

Read the relevant section of `pkg/scheduling/v2/model/README.md`. Compare the changed code with the revision listed there, including scheduler code higher in the stack.

- `PartitionOwnership` checks the batch fence.
- `LeaseLiveness` checks healthy schedulers, failed claims and stuck partition loops.
- `Handover` checks chunk sealing.

Keep each model aligned with the code. Run `pkg/scheduling/v2/model/check.sh` with Java 11+ and `TLA2TOOLS_JAR` pointing to tla2tools.jar 1.7.4. An optional config substring selects a subset.

A matching verdict can reproduce an open bug or an accepted trade-off (see the README). If a verdict changes, replay the TLC trace against the code before editing `expected.txt`. Update the model, verdict and README together when the code changes. When a fix closes a counterexample, expect `holds` for that config.
