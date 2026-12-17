---- MODULE AsyncCommit ----
\* One task, two workers, and a database that can lose its last unflushed commits. The scheduler
\* commits a pass that only assigns with synchronous_commit = off and then pushes the assignment to
\* the worker, so a worker can hold an assignment the database no longer has.
\* File:line references are to commit a2a22bef8.
\* Database side: the task's v2_active_runs row (db), and the same row as of the last WAL flush
\* (flushed), which is what a crash leaves.
\* Go side: the owning scheduler's in-memory task (mem, pkg/scheduling/v2/state.go:53).
\* Worker side: every assignment message a worker received (execs). The worker runs each one.
EXTENDS Naturals, FiniteSets
CONSTANTS W1, W2, None,
          MaxAttempt,   \* bound on the attempt number
          MaxExecs      \* bound on the assignment messages sent
Workers == {W1, W2}
VARIABLES db, flushed, mem, stale, execs, accepted, ghost

Row(status, attempt, worker) == [status |-> status, attempt |-> attempt, worker |-> worker]
Mem(state, attempt, bump) == [state |-> state, attempt |-> attempt, bump |-> bump]

\* The task was created while the scheduler was live (apply.go:137-176): QUEUED on attempt 0, no bump.
\* TASK_CREATED commits synchronously.
Init ==
    /\ db = Row("QUEUED", 0, None)
    /\ flushed = db
    /\ mem = Mem("queued", 0, FALSE)
    /\ stale = FALSE
    /\ execs = {}
    /\ accepted = {}
    /\ ghost = FALSE

\* One pass that assigns the task to w (decide.go:196-225, pass.go:155-192, 391-446, 675-708).
\* AssignTaskGuarded (tasks.sql:69-131) writes only while the row is QUEUED on the attempt the
\* decision was made for; it adds the bump to the row's attempt, and the message carries the sum.
\* The batch commits without waiting for its flush (pass.go:179-183), the message is pushed
\* (pass.go:704-706) and the returned TASK_ASSIGNED is applied to memory (namespace_manager.go:247-249,
\* apply.go:208-227). Those three run in one goroutine; the only thing that can come between them is
\* the database losing the commit, and Lose right after this step reaches the same states.
\* A decision whose guard does not hold writes nothing, so it is not a step.
Assign(w) ==
    LET b == IF mem.bump THEN 1 ELSE 0
        a == mem.attempt + b
        row == Row("ASSIGNED", a, w)
    IN /\ ~stale
       /\ mem.state = "queued"
       /\ db.status = "QUEUED" /\ db.attempt = mem.attempt
       /\ a <= MaxAttempt /\ Cardinality(execs) < MaxExecs
       /\ db' = row
       /\ execs' = execs \cup {[w |-> w, attempt |-> a, n |-> Cardinality(execs) + 1]}
       /\ mem' = Mem("assigned", a, FALSE)
       /\ UNCHANGED <<flushed, stale, accepted, ghost>>

\* The acknowledgement window passes with no report (decide.go:115-129): RequeueTaskGuarded
\* (tasks.sql:133-177) writes only while the row is ASSIGNED on that attempt, and moves the attempt
\* on by one. A pass that requeues waits for its flush (pass.go:124-126). Applied to memory by
\* apply.go:234-254.
Requeue ==
    LET row == Row("QUEUED", db.attempt + 1, None)
    IN /\ ~stale
       /\ mem.state = "assigned"
       /\ db.status = "ASSIGNED" /\ db.attempt = mem.attempt
       /\ db.attempt < MaxAttempt
       /\ db' = row
       /\ flushed' = row
       /\ mem' = Mem("queued", row.attempt, FALSE)
       /\ UNCHANGED <<stale, execs, accepted, ghost>>

\* The WAL writer flushes what asynchronous commits left behind.
WalFlush ==
    /\ db # flushed
    /\ flushed' = db
    /\ UNCHANGED <<db, mem, stale, execs, accepted, ghost>>

\* A crash loses an unflushed assignment. The scheduler reloads before deciding again.
Lose ==
    /\ db # flushed
    /\ db' = flushed
    /\ stale' = TRUE
    /\ UNCHANGED <<flushed, mem, execs, accepted, ghost>>

\* tail rebuilds the loops from a snapshot (partition_manager.go:136-151). A task
\* loaded QUEUED gets an extra attempt on its next assignment (scheduler.go:210).
Reload ==
    /\ mem' = CASE db.status = "QUEUED" -> Mem("queued", db.attempt, TRUE)
                [] db.status \in {"ASSIGNED", "RUNNING"} -> Mem("assigned", db.attempt, FALSE)
                [] OTHER -> Mem("none", 0, FALSE)
    /\ stale' = FALSE
    /\ UNCHANGED <<db, flushed, execs, accepted, ghost>>

Assigned(e) == db.status \in {"ASSIGNED", "RUNNING"} /\ db.worker = e.w /\ db.attempt = e.attempt

\* StartTask and worker finalization call v2_lock_task with workerStatuses and the
\* attempt (ingest.go). The lock does not check worker identity. Reports flush the WAL.
Report(e, to) ==
    LET row == [db EXCEPT !.status = to]
    IN /\ db.status \in {"ASSIGNED", "RUNNING"}
       /\ db.attempt = e.attempt
       /\ db' = row
       /\ flushed' = row
       /\ accepted' = accepted \cup {e}
       /\ ghost' = (ghost \/ ~Assigned(e))
       /\ UNCHANGED <<mem, stale, execs>>

Next ==
    \/ \E w \in Workers : Assign(w)
    \/ Requeue
    \/ WalFlush
    \/ Lose
    \/ Reload
    \/ \E e \in execs, to \in {"RUNNING", "DONE"} : Report(e, to)

\* A report is accepted only when the database's current assignment is that worker and that attempt.
NoGhostAccept == ~ghost
\* Two different assignment messages are never both accepted for the task.
NoDoubleAccept == Cardinality(accepted) <= 1
\* The scheduler never acts on a memory that says ASSIGNED while the database says QUEUED: no
\* decision it can write from there passes its guard.
NoOrphan == ~(~stale /\ mem.state = "assigned" /\ db.status = "QUEUED")
====
