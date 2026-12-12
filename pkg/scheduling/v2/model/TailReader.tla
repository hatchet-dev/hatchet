---- MODULE TailReader ----
\* One namespace's cursor in the v2 tail reader (pkg/scheduling/v2/reader.go) against writers that
\* append to the partition's log. File:line references are at commit 0c0e6a67f. See README.md for
\* how to run it and what it leaves out.
\* Database side: the partition sequence (nextId), the xid counter (nextXid), one transaction per
\* writer. Go side: nsState (applied, readPos, pending) and the rows handed to the namespace's loop
\* (delivered).
EXTENDS Naturals, Sequences, FiniteSets, TLC
CONSTANTS Writers,   \* writer transactions; each appends one event
          IdFirst,   \* the writers whose transaction may take its event id before its xid
          WakeUps,   \* TRUE: committed rows may also arrive as wake-ups between polls
          Page,      \* rows per new-row read (PoolOpts.TailPage)
          MaxPolls   \* bound on the reader's polls, to keep the state space finite
VARIABLES nextId, nextXid, wid, wxid, wst, pc, xmin, applied, readPos, pending, delivered, polls
vars == <<nextId, nextXid, wid, wxid, wst, pc, xmin, applied, readPos, pending, delivered, polls>>
wvars == <<nextId, nextXid, wid, wxid, wst>>
rvars == <<pc, xmin, applied, readPos, pending, delivered, polls>>

Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Max(S) == CHOOSE x \in S : \A y \in S : x >= y
RECURSIVE FirstN(_, _)
FirstN(S, n) == IF n = 0 \/ S = {} THEN {} ELSE {Min(S)} \cup FirstN(S \ {Min(S)}, n - 1)

Init ==
    /\ nextId = 1 /\ nextXid = 1
    /\ wid = [w \in Writers |-> 0]      \* 0: no id taken yet
    /\ wxid = [w \in Writers |-> 0]     \* 0: no xid assigned yet
    /\ wst = [w \in Writers |-> "open"]
    /\ pc = "idle" /\ xmin = 0 /\ applied = 0 /\ readPos = 0
    /\ pending = <<>> /\ delivered = {} /\ polls = 0

\* What Postgres shows a statement that starts now: the rows of committed transactions, and as the
\* snapshot's xmin the lowest xid still running, or the next xid when none is.
Running == {w \in Writers : wst[w] = "open" /\ wxid[w] # 0}
SnapshotXmin == IF Running = {} THEN nextXid ELSE Min({wxid[w] : w \in Running})
CommittedIds == {wid[w] : w \in {v \in Writers : wst[v] = "committed"}}

\* The transaction gets its xid. With the rule: SELECT pg_current_xact_id() as the first statement
\* (Pipeline.AssignTransactionID, pipeline.go:61, called at ingest.go:493 and worker.go:68), or a
\* row lock ahead of the first event (ingest.go:497-502). Without it: heap_insert of the event row,
\* after the row's id default was evaluated.
TakeXid(w) ==
    /\ wst[w] = "open" /\ wxid[w] = 0
    /\ wxid' = [wxid EXCEPT ![w] = nextXid]
    /\ nextXid' = nextXid + 1
    /\ UNCHANGED <<nextId, wid, wst, rvars>>

\* InsertEvent (sqlcv2/log.sql:9, queued by eventLog.Append, log.go:68): the id is the chunk table's
\* default, nextval of the partition sequence (v2.sql:326), which is not transactional. A writer in
\* IdFirst sends the insert as the first statement of its transaction: PutRateLimit
\* (rate_limits.go:43-46) and PauseRateLimit (rate_limits.go:82-85).
TakeId(w) ==
    /\ wst[w] = "open" /\ wid[w] = 0
    /\ wxid[w] # 0 \/ w \in IdFirst
    /\ wid' = [wid EXCEPT ![w] = nextId]
    /\ nextId' = nextId + 1
    /\ UNCHANGED <<nextXid, wxid, wst, rvars>>

\* The batch's implicit transaction commits (Pipeline.Send, pipeline.go:78): the row becomes visible.
Commit(w) ==
    /\ wst[w] = "open" /\ wid[w] # 0 /\ wxid[w] # 0
    /\ wst' = [wst EXCEPT ![w] = "committed"]
    /\ UNCHANGED <<nextId, nextXid, wid, wxid, rvars>>

\* A statement of the batch fails: the id it took stays a hole in the sequence.
Rollback(w) ==
    /\ wst[w] = "open" /\ (wid[w] # 0 \/ wxid[w] # 0)
    /\ wst' = [wst EXCEPT ![w] = "aborted"]
    /\ UNCHANGED <<nextId, nextXid, wid, wxid, rvars>>

\* Statement [1] of a poll, SELECT pg_current_snapshot() (scheduler.go:202): the clearing snapshot,
\* before any read of this poll.
PollSnapshot ==
    /\ pc = "idle" /\ polls < MaxPolls
    /\ xmin' = SnapshotXmin
    /\ polls' = polls + 1
    /\ pc' = "reread"
    /\ UNCHANGED <<wvars, applied, readPos, pending, delivered>>

\* Statement [2], ReadNamespaceEventRange over (applied, readPos] (scheduler.go:217-219,
\* sqlcv2/tail.sql:28); the rows not seen before go to the loop (reader.go:217-224).
PollReread ==
    /\ pc = "reread"
    /\ delivered' = delivered \cup {i \in CommittedIds : applied < i /\ i <= readPos}
    /\ pc' = "new"
    /\ UNCHANGED <<wvars, xmin, applied, readPos, pending, polls>>

\* Statement [3], ReadNewNamespaceEvents: id > readPos, one page in id order (scheduler.go:221,
\* sqlcv2/tail.sql:10); the rows move readPos (reader.go:226-237).
PollNew ==
    /\ pc = "new"
    /\ LET rows == FirstN({i \in CommittedIds : i > readPos}, Page)
       IN /\ delivered' = delivered \cup rows
          /\ readPos' = Max(rows \cup {readPos})
    /\ pc' = "bound"
    /\ UNCHANGED <<wvars, xmin, applied, pending, polls>>

\* nsState.advance (reader.go:48-76): clear pending reads in order while the clearing snapshot's
\* xmin has reached their bound.
RECURSIVE Advance(_, _, _)
Advance(pend, app, x) ==
    IF pend = <<>> THEN [pending |-> pend, applied |-> app]
    ELSE IF Head(pend).m <= app THEN Advance(Tail(pend), app, x)
    ELSE IF x < Head(pend).bound THEN [pending |-> pend, applied |-> app]
    ELSE Advance(Tail(pend), Head(pend).m, x)

\* Statement [4], SELECT pg_current_xact_id() (scheduler.go:226): the reader's own xid, after the
\* reads. Then, in Go, with nothing of the database in between: advance under this poll's snapshot
\* (reader.go:246) and, when readPos is ahead, a pending read bounded by the xid (reader.go:251-253).
PollBound ==
    /\ pc = "bound"
    /\ LET adv == Advance(pending, applied, xmin)
           ahead == /\ readPos > adv.applied
                    /\ adv.pending = <<>> \/ readPos > adv.pending[Len(adv.pending)].m
       IN /\ applied' = adv.applied
          /\ pending' = IF ahead THEN Append(adv.pending, [m |-> readPos, bound |-> nextXid])
                        ELSE adv.pending
    /\ nextXid' = nextXid + 1
    /\ pc' = "idle"
    /\ UNCHANGED <<nextId, wid, wxid, wst, xmin, readPos, delivered, polls>>

\* reader.observe (reader.go:147-173): a wake-up, published once its batch committed (wakeup.go:91),
\* hands a row over between polls. It moves readPos and adds no pending read.
WakeUp(w) ==
    /\ WakeUps /\ pc = "idle"
    /\ wst[w] = "committed" /\ wid[w] > applied /\ wid[w] \notin delivered
    /\ delivered' = delivered \cup {wid[w]}
    /\ readPos' = Max({readPos, wid[w]})
    /\ UNCHANGED <<wvars, pc, xmin, applied, pending, polls>>

Next ==
    \/ \E w \in Writers : TakeXid(w) \/ TakeId(w) \/ Commit(w) \/ Rollback(w) \/ WakeUp(w)
    \/ PollSnapshot \/ PollReread \/ PollNew \/ PollBound

Spec == Init /\ [][Next]_vars

\* The reader never moves its applied position past a committed event it has not delivered.
NoSkippedEvent == \A w \in Writers : wst[w] = "committed" /\ wid[w] <= applied => wid[w] \in delivered
\* No transaction still in flight holds an id at or below the applied position. Handover.tla takes
\* this as what a checkpointed position means.
AppliedIsQuiet == \A w \in Writers : wst[w] = "open" /\ wid[w] # 0 => wid[w] > applied
====
