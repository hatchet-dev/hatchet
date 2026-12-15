---- MODULE PartitionOwnership ----
\* Ownership of one v2 partition P by two schedulers (pkg/scheduling/v2/pool.go, v2_claim_partitions,
\* v2_assert_partition_owner). See README.md for how to run it and what it leaves out.
\* Database side: v2_partition.owner_process_id (owner), v2_process.expires_at (live).
\* Go side: SchedulingPool.owned (believes). A fenced batch holds the partition row FOR SHARE.
EXTENDS TLC
CONSTANTS A, B, None
Procs == {A, B}
VARIABLES owner, live, believes, writing
vars == <<owner, live, believes, writing>>

Init ==
    /\ owner = None
    /\ live = [s \in Procs |-> FALSE]
    /\ believes = [s \in Procs |-> FALSE]
    /\ writing = [s \in Procs |-> FALSE]

\* A fenced batch holds the row FOR SHARE until it commits; the claim's FOR UPDATE SKIP LOCKED skips it.
Locked == \E s \in Procs : writing[s]

\* pool.go reconcile: ClaimPartitions (v2_claim_partitions with a TTL: renews or re-creates the
\* process row, claims when P has no owner or the owner's row expired, and returns what the process
\* owns, in one statement), then setOwned. One step: a takeover holds the expired owner's process
\* row FOR SHARE, so that owner's renewal waits for the takeover and then finds P gone.
Tick(s) ==
    LET live2 == [live EXCEPT ![s] = TRUE]
        claim == owner # s /\ (owner = None \/ ~live2[owner]) /\ ~Locked
        owner2 == IF claim THEN s ELSE owner
    IN /\ live' = live2
       /\ owner' = owner2
       /\ believes' = [believes EXCEPT ![s] = (owner2 = s)]
       /\ UNCHANGED writing

\* The local lease deadline (pool.go renewed and expire: send time of the last successful claim + TTL
\* - one interval) passes: a timer calls setOwned(nil), whether or not a tick is stuck. The model lets
\* it pass at any time, which only adds runs.
SelfFence(s) ==
    /\ believes[s]
    /\ believes' = [believes EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, live, writing>>

\* No successful claim for the TTL (3 x OwnershipInterval = 6 s): a stall, a GC pause, the database
\* unreachable. The local deadline passes first: the database sets expires_at after the claim was
\* sent, and the deadline is one interval before the send time plus the TTL.
LeaseExpires(s) ==
    /\ live[s] /\ ~believes[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, believes, writing>>

\* A batch acting for P runs v2_assert_partition_owner first. When another process owns P the
\* batch raises V2P01 and rolls back, which changes no state, so only the passing case is a step.
BeginWrite(s) ==
    /\ believes[s] /\ ~writing[s] /\ owner = s
    /\ writing' = [writing EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<owner, live, believes>>

CommitWrite(s) ==
    /\ writing[s]
    /\ writing' = [writing EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, live, believes>>

\* Start's stop function: cancel and wait for the loops, setOwned(nil), ReleasePartitions, DeleteProcess.
ShutDown(s) ==
    /\ live[s] /\ ~writing[s]
    /\ believes' = [believes EXCEPT ![s] = FALSE]
    /\ owner' = IF owner = s THEN None ELSE owner
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED writing

Next == \E s \in Procs :
    Tick(s) \/ SelfFence(s) \/ LeaseExpires(s) \/ BeginWrite(s) \/ CommitWrite(s) \/ ShutDown(s)

Spec == Init /\ [][Next]_vars

\* A batch that passed the fence commits only while its process still owns P.
FenceHolds == \A s \in Procs : writing[s] => owner = s
\* At most one scheduler believes it owns P.
OneBeliever == ~(believes[A] /\ believes[B])
====
