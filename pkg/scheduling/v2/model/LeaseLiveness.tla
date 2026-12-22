---- MODULE LeaseLiveness ----
\* Liveness of partition ownership across claim, excess release, lease expiry, and churn.
\* DB state: v2_process.expires_at (live), v2_partition.owner_process_id (owner).
\* Go state: process running (up), tick phase (pc), last claim result (seen), SchedulingPool.owned (mem).
EXTENDS Integers, FiniteSets
CONSTANTS Procs, None,
          NP,             \* number of partitions
          InitUp,         \* processes running initially
          MaxChurn,       \* max start/crash/shutdown events
          NoClaim,        \* processes whose claims always fail
          Stuck           \* processes that claim but never poll
Parts == 1..NP
VARIABLES up, live, owner, pc, seen, mem, churn
vars == <<up, live, owner, pc, seen, mem, churn>>

Init ==
    /\ up = [s \in Procs |-> s \in InitUp]
    /\ live = [s \in Procs |-> FALSE]
    /\ owner = [p \in Parts |-> None]
    /\ pc = [s \in Procs |-> "claim"]
    /\ seen = [s \in Procs |-> {}]
    /\ mem = [s \in Procs |-> {}]
    /\ churn = 0

Owned(s) == {p \in Parts : owner[p] = s}
\* ceil(partitions / live SCHEDULER rows): v2_claim_partitions and FairShare.
Share(l) ==
    LET n == Cardinality({s \in Procs : l[s]})
        m == IF n = 0 THEN 1 ELSE n
    IN (NP + m - 1) \div m
\* k lowest ids in S: matches ORDER BY p.id LIMIT k and owned[:fair].
Lowest(S, k) == {p \in S : Cardinality({q \in S : q < p}) < k}

\* v2_claim_partitions: renew lease and claim free partitions atomically. Failed claims change nothing.
Claim(s) ==
    /\ up[s] /\ pc[s] = "claim" /\ s \notin NoClaim
    /\ LET live2 == [live EXCEPT ![s] = TRUE]
           want == Share(live2) - Cardinality(Owned(s))
           claimable == {p \in Parts : owner[p] = None \/ ~live2[owner[p]]}
           take == IF want > 0 THEN Lowest(claimable, want) ELSE {}
           owner2 == [p \in Parts |-> IF p \in take THEN s ELSE owner[p]]
       IN /\ live' = live2
          /\ owner' = owner2
          /\ seen' = [seen EXCEPT ![s] = {p \in Parts : owner2[p] = s}]
    /\ pc' = [pc EXCEPT ![s] = "release"]
    /\ UNCHANGED <<up, mem, churn>>

\* splitExcess, setOwned, release: recompute FairShare, publish owned[:fair], release the rest.
ReleaseExcess(s) ==
    /\ up[s] /\ pc[s] = "release"
    /\ LET keep == Lowest(seen[s], Share(live))
       IN /\ owner' = [p \in Parts |-> IF p \in seen[s] \ keep /\ owner[p] = s THEN None ELSE owner[p]]
          /\ mem' = [mem EXCEPT ![s] = keep]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ pc' = [pc EXCEPT ![s] = "claim"]
    /\ UNCHANGED <<up, live, churn>>

Tick(s) == Claim(s) \/ ReleaseExcess(s)

\* A crashed process's lease expires after the TTL; running processes are assumed to renew in time.
Expire(s) ==
    /\ live[s] /\ ~up[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<up, owner, pc, seen, mem, churn>>

\* v2_delete_expired_processes: clears expired owners (claims can already take them over).
DeleteExpired(s) ==
    /\ ~live[s] /\ Owned(s) # {}
    /\ owner' = [p \in Parts |-> IF owner[p] = s THEN None ELSE owner[p]]
    /\ UNCHANGED <<up, live, pc, seen, mem, churn>>

Healthy(s) == s \notin NoClaim \cup Stuck
\* Keep at least one healthy process running.
CanLeave(s) == up[s] /\ churn < MaxChurn /\ \E t \in Procs \ {s} : up[t] /\ Healthy(t)
Gone(s) ==
    /\ up' = [up EXCEPT ![s] = FALSE]
    /\ pc' = [pc EXCEPT ![s] = "claim"]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ mem' = [mem EXCEPT ![s] = {}]
    /\ churn' = churn + 1

\* Crash without releasing partitions or deleting the process row.
Crash(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ UNCHANGED <<live, owner>>

\* Graceful stop: ReleasePartitions and Processes().Delete.
ShutDown(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ owner' = [p \in Parts |-> IF owner[p] = s THEN None ELSE owner[p]]
    /\ live' = [live EXCEPT ![s] = FALSE]

\* Reuses a process slot only after its old row and ownership are gone (code uses a fresh UUID).
Start(s) ==
    /\ ~up[s] /\ ~live[s] /\ Owned(s) = {} /\ churn < MaxChurn
    /\ up' = [up EXCEPT ![s] = TRUE]
    /\ churn' = churn + 1
    /\ UNCHANGED <<live, owner, pc, seen, mem>>

Next == \E s \in Procs :
    Tick(s) \/ Expire(s) \/ DeleteExpired(s) \/ Crash(s) \/ ShutDown(s) \/ Start(s)

\* Running processes keep ticking and unrenewed leases eventually expire.
Fairness == \A s \in Procs : WF_vars(Tick(s)) /\ WF_vars(Expire(s))
Spec == Init /\ [][Next]_vars /\ Fairness

\* p is owned by a live, non-stuck process that has p in mem.
Served(p) == \E s \in Procs : owner[p] = s /\ up[s] /\ live[s] /\ p \in mem[s] /\ s \notin Stuck
EventuallyServed == <>[](\A p \in Parts : Served(p))
\* At most one live process has p in mem.
OneManager == \A p \in Parts : Cardinality({s \in Procs : up[s] /\ live[s] /\ p \in mem[s]}) <= 1
====
