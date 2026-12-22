---- MODULE LeaseLiveness ----
\* Each ownership tick claims partitions and then releases any excess.
\* Ownership is in #5777 and partition managers are in #5779.
\* Database side: v2_process.expires_at (live), v2_partition.owner_process_id (owner).
\* Go side: the process runs (up), where its tick is (pc), what the claim listed (seen), and
\* SchedulingPool.owned, the partitions it runs a manager for (mem).
EXTENDS Integers, FiniteSets
CONSTANTS Procs, None,
          NP,             \* number of partitions
          InitUp,         \* the processes running at the start
          MaxChurn,       \* how many times a process may start, crash or shut down
          NoClaim,        \* every claim by these processes fails
          Stuck           \* these processes claim but their partition loops never poll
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
\* The k lowest ids of S: ORDER BY p.id LIMIT k (v2_claim_partitions), owned[:fair] (releaseExcess).
Lowest(S, k) == {p \in S : Cardinality({q \in S : q < p}) < k}

\* v2_claim_partitions renews the lease and takes free partitions in one statement.
\* A failed claim changes nothing. This step reads the current leases atomically.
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

\* In reconcile, releaseExcess calls FairShare to count the live rows again. Above the share,
\* the process keeps owned[:fair], publishes it with setOwned and releases the rest
\* (v2_release_partitions). In #5779, startManagers starts managers for the grants the
\* scheduler keeps. The model combines these operations in one step.
ReleaseExcess(s) ==
    /\ up[s] /\ pc[s] = "release"
    /\ LET keep == Lowest(seen[s], Share(live))
       IN /\ owner' = [p \in Parts |-> IF p \in seen[s] \ keep /\ owner[p] = s THEN None ELSE owner[p]]
          /\ mem' = [mem EXCEPT ![s] = keep]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ pc' = [pc EXCEPT ![s] = "claim"]
    /\ UNCHANGED <<up, live, churn>>

Tick(s) == Claim(s) \/ ReleaseExcess(s)

\* A crashed process's lease expires after the TTL. Successful ticks renew in time.
Expire(s) ==
    /\ live[s] /\ ~up[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<up, owner, pc, seen, mem, churn>>

\* deleteExpiredProcesses calls v2_delete_expired_processes. Claims can take an expired owner's
\* partitions whether or not it runs.
DeleteExpired(s) ==
    /\ ~live[s] /\ Owned(s) # {}
    /\ owner' = [p \in Parts |-> IF owner[p] = s THEN None ELSE owner[p]]
    /\ UNCHANGED <<up, live, pc, seen, mem, churn>>

Healthy(s) == s \notin NoClaim \cup Stuck
\* A process may go away only while another healthy one keeps running.
CanLeave(s) == up[s] /\ churn < MaxChurn /\ \E t \in Procs \ {s} : up[t] /\ Healthy(t)
Gone(s) ==
    /\ up' = [up EXCEPT ![s] = FALSE]
    /\ pc' = [pc EXCEPT ![s] = "claim"]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ mem' = [mem EXCEPT ![s] = {}]
    /\ churn' = churn + 1

\* The process dies. Its row stays until the TTL passes.
Crash(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ UNCHANGED <<live, owner>>

\* Start's stop function calls ReleasePartitions and Processes().Delete.
ShutDown(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ owner' = [p \in Parts |-> IF owner[p] = s THEN None ELSE owner[p]]
    /\ live' = [live EXCEPT ![s] = FALSE]

\* NewSchedulingPool assigns a new id, so nothing is left of the name the process reuses here.
Start(s) ==
    /\ ~up[s] /\ ~live[s] /\ Owned(s) = {} /\ churn < MaxChurn
    /\ up' = [up EXCEPT ![s] = TRUE]
    /\ churn' = churn + 1
    /\ UNCHANGED <<live, owner, pc, seen, mem>>

Next == \E s \in Procs :
    Tick(s) \/ Expire(s) \/ DeleteExpired(s) \/ Crash(s) \/ ShutDown(s) \/ Start(s)

\* Every running process keeps ticking, and a lease that is not renewed runs out.
Fairness == \A s \in Procs : WF_vars(Tick(s)) /\ WF_vars(Expire(s))
Spec == Init /\ [][Next]_vars /\ Fairness

\* p is owned by a live process that runs a manager for it, and the manager polls.
Served(p) == \E s \in Procs : owner[p] = s /\ up[s] /\ live[s] /\ p \in mem[s] /\ s \notin Stuck
\* From some point on, every partition is served.
EventuallyServed == <>[](\A p \in Parts : Served(p))
\* No partition has a manager in two live processes.
OneManager == \A p \in Parts : Cardinality({s \in Procs : up[s] /\ live[s] /\ p \in mem[s]}) <= 1
====
