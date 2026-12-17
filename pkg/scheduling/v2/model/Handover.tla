---- MODULE Handover ----
\* One namespace's log on one v2 partition while the partition changes owner: chunks, writers that
\* follow a cached active chunk, the old owner's checkpoint, and the new owner's snapshot and reader.
\* References are to 535ff2cdf for the schema and PartitionCache, a2a22bef8 for the scheduler.
\* Writers take their xid before their event id, the rule TailReader.tla shows the reader needs.
\* Each rule the design could change is a constant, so a variant differs from another in one value.
EXTENDS Naturals, Sequences, FiniteSets, TLC
CONSTANTS Writers,             \* writer transactions; each appends one event
          MaxChunk,            \* chunks 1..MaxChunk; chunk 1 starts OPEN
          MaxPolls,            \* bound on the new owner's polls
          W,                   \* catchUpWindow (partition_manager.go:22), 131072 in the code
          Release,             \* "delete": the release deletes the old owner's PRIMARY row; "keep": it stays
          Fallback,            \* start with no PRIMARY row: "window" or "oldestChunk"
          Seal,                \* what keeps a sealed chunk closed: "grace", "none", "check", "wait", "lock"
          ListBeforeSnapshot,  \* TRUE: the new owner reads its first chunk list before its snapshot
          ListAllAbove,        \* TRUE: a poll also lists every chunk above the highest it has listed
          RetainOnePoll,       \* TRUE: a chunk that left the list is read for one more poll
          None
VARIABLES nextId, nextXid, cstate, cfirst, ckpt,     \* database
          wpc, wchunk, wxid, wid,                    \* writers
          hstep, snap, startRow, hz,                 \* the new owner's startup
          rpc, rxmin, applied, readPos, pending, horizon, delivered, rchunks, rtop, rgone, rfrom, polls
dbvars == <<nextId, nextXid, cstate, cfirst, ckpt>>
wvars == <<wpc, wchunk, wxid, wid>>
hvars == <<hstep, snap, startRow, hz>>
rvars == <<rpc, rxmin, applied, readPos, pending, horizon, delivered, rchunks, rtop, rgone, rfrom, polls>>
vars == <<dbvars, wvars, hvars, rvars>>

Chunks == 1..MaxChunk
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Max(S) == CHOOSE x \in S : \A y \in S : x >= y

\* hstep: 0 the old owner runs; 1..3 the new owner's startup reads, in this order; 4 the reader is
\* created; 5 the reader polls.
Order == IF ListBeforeSnapshot THEN <<"list", "snapshot", "horizon">> ELSE <<"snapshot", "horizon", "list">>
Doing(s) == hstep \in 1..3 /\ Order[hstep] = s

Init ==
    /\ nextId = 1 /\ nextXid = 1
    /\ cstate = [c \in Chunks |-> IF c = 1 THEN "OPEN" ELSE "PENDING"]
    /\ cfirst = [c \in Chunks |-> 0]
    /\ ckpt = 0     \* the old owner's PRIMARY row exists, at position 0; None once deleted
    /\ wpc = [w \in Writers |-> "idle"]
    /\ wchunk = [w \in Writers |-> 0] /\ wxid = [w \in Writers |-> 0] /\ wid = [w \in Writers |-> 0]
    /\ hstep = 0 /\ snap = {} /\ startRow = None /\ hz = 0
    /\ rpc = "idle" /\ rxmin = 0 /\ applied = 0 /\ readPos = 0 /\ pending = <<>> /\ horizon = 0
    /\ delivered = {} /\ rchunks = {} /\ rtop = 0 /\ rgone = {} /\ rfrom = {} /\ polls = 0

Committed == {w \in Writers : wpc[w] = "committed"}
Running == {w \in Writers : wpc[w] \in {"begun", "inserted"}}
SnapshotXmin == IF Running = {} THEN nextXid ELSE Min({wxid[w] : w \in Running})
\* ListTailChunks (sqlcv2/tail.sql:47): the partition's OPEN and CLOSING chunks.
TailChunks == {c \in Chunks : cstate[c] \in {"OPEN", "CLOSING"}}

\* ---- writers ----

\* PartitionCache.Resolve (partition.go:155-179): the active chunk as the process last read it
\* (Refresh, partition.go:86). The writer may use it any time later: a stale cache.
Resolve(w) ==
    /\ wpc[w] = "idle"
    /\ wpc' = [wpc EXCEPT ![w] = "resolved"]
    /\ wchunk' = [wchunk EXCEPT ![w] = CHOOSE c \in Chunks : cstate[c] = "OPEN"]
    /\ UNCHANGED <<dbvars, wxid, wid, hvars, rvars>>

\* The transaction's xid, ahead of its first event (Pipeline.takeTransactionID, pipeline.go).
Begin(w) ==
    /\ wpc[w] = "resolved"
    /\ wpc' = [wpc EXCEPT ![w] = "begun"]
    /\ wxid' = [wxid EXCEPT ![w] = nextXid]
    /\ nextXid' = nextXid + 1
    /\ UNCHANGED <<nextId, cstate, cfirst, ckpt, wchunk, wid, hvars, rvars>>

\* InsertEvent into the table of the cached chunk (eventLog.Append, log.go:73; Pipeline.Chunk,
\* pipeline.go:79): nothing reads the chunk's state. Under "check" and "lock" the statement refuses
\* a SEALED chunk, as the trigger v2_seal_chunks puts on the chunk's table does (V2C01).
Insert(w) ==
    /\ wpc[w] = "begun"
    /\ Seal \in {"check", "lock"} => cstate[wchunk[w]] # "SEALED"
    /\ wpc' = [wpc EXCEPT ![w] = "inserted"]
    /\ wid' = [wid EXCEPT ![w] = nextId]
    /\ nextId' = nextId + 1
    /\ UNCHANGED <<nextXid, cstate, cfirst, ckpt, wchunk, wxid, hvars, rvars>>

InsertRefused(w) ==
    /\ wpc[w] = "begun"
    /\ Seal \in {"check", "lock"} /\ cstate[wchunk[w]] = "SEALED"
    /\ wpc' = [wpc EXCEPT ![w] = "aborted"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

Commit(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "committed"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

Rollback(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "aborted"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

\* ---- chunks ----

\* v2_activate_next_chunk (v2.sql:233-271): the next chunk becomes OPEN with first_event_id taken
\* from the partition sequence, the previous one CLOSING.
Roll ==
    \E c \in Chunks :
        /\ cstate[c] = "OPEN" /\ c < MaxChunk
        /\ cstate' = [cstate EXCEPT ![c] = "CLOSING", ![c + 1] = "OPEN"]
        /\ cfirst' = [cfirst EXCEPT ![c + 1] = nextId]
        /\ nextId' = nextId + 1
        /\ UNCHANGED <<nextXid, ckpt, wvars, hvars, rvars>>

\* The roller calls v2_seal_chunks (v2.sql:286-318) once per partition, sealing a batch atomically.
\* SealChunk models one chunk at a time, allowing extra interleavings. "none", "check": the
\* seal looks at the clock only. "grace": the model assumes what the period is for, that every
\* writer that resolved the chunk has ended. "wait" and "lock": the seal waits for every transaction
\* that has inserted into the chunk, as v2_seal_chunks does behind the table lock its CREATE TRIGGER
\* takes. "lock" is "check" and "wait" together: the code.
SealChunk(c) ==
    /\ cstate[c] = "CLOSING"
    /\ Seal = "grace" => \A w \in Writers : wchunk[w] = c => wpc[w] \notin {"resolved", "begun", "inserted"}
    /\ Seal \in {"wait", "lock"} => \A w \in Writers : wchunk[w] = c => wpc[w] # "inserted"
    /\ cstate' = [cstate EXCEPT ![c] = "SEALED"]
    /\ UNCHANGED <<nextId, nextXid, cfirst, ckpt, wvars, hvars, rvars>>

\* ---- the old owner ----

\* Checkpoint (scheduler.go:409, from partitionManager.checkpoint, partition_manager.go:479): the
\* old owner's applied position. Any position qualifies below which no transaction in flight holds
\* an id (TailReader.tla, AppliedIsQuiet).
Checkpoint(c) ==
    /\ hstep = 0 /\ c > ckpt /\ c < nextId
    /\ \A w \in Writers : wpc[w] = "inserted" => wid[w] > c
    /\ ckpt' = c
    /\ UNCHANGED <<nextId, nextXid, cstate, cfirst, wvars, hvars, rvars>>

\* The partition leaves the old owner. "delete": partitionManager.stop deletes the process's PRIMARY
\* rows (partition_manager.go:90) when its grant is dropped (pool.go:330-345).
\* "keep": the rows stay, as after a crash.
ReleasePartition ==
    /\ hstep = 0
    /\ hstep' = 1
    /\ ckpt' = IF Release = "delete" THEN None ELSE ckpt
    /\ UNCHANGED <<nextId, nextXid, cstate, cfirst, wvars, snap, startRow, hz, rvars>>

\* ---- the new owner's startup (partitionManager.tail, partition_manager.go:136-172) ----

\* LoadSnapshot's REPEATABLE READ snapshot (scheduler.go:66): the views hold the effect of every
\* event committed so far (a writer projects in the batch that appends), and ListNamespaceStarts
\* (scheduler.go:81) reads the PRIMARY row.
LoadSnapshot ==
    /\ Doing("snapshot")
    /\ snap' = Committed
    /\ startRow' = ckpt
    /\ hstep' = hstep + 1
    /\ UNCHANGED <<dbvars, wvars, hz, rvars>>

\* SELECT last_value of the partition sequence (scheduler.go:77): not transactional, so it is read
\* after the snapshot was taken.
ReadHorizon ==
    /\ Doing("horizon")
    /\ hz' = nextId - 1
    /\ hstep' = hstep + 1
    /\ UNCHANGED <<dbvars, wvars, snap, startRow, rvars>>

\* PollNamespaces with no cursors (partition_manager.go:159): the reader's first chunk list.
ListChunks ==
    /\ Doing("list")
    /\ rchunks' = TailChunks
    /\ rtop' = Max(TailChunks)
    /\ hstep' = hstep + 1
    /\ UNCHANGED <<dbvars, wvars, snap, startRow, hz, rpc, rxmin, applied, readPos, pending,
                   horizon, delivered, rgone, rfrom, polls>>

\* startLoops (partition_manager.go:404-410) and reader.add (reader.go:101-111): the cursor starts
\* at the PRIMARY row's position, else at the fallback, catching up to the horizon.
StartReader ==
    /\ hstep = 4
    /\ LET start == IF startRow # None THEN startRow
                    ELSE IF Fallback = "window" THEN (IF hz > W THEN hz - W ELSE 0)
                    ELSE cfirst[Min(rchunks)]
       IN applied' = start /\ readPos' = start
    /\ horizon' = hz
    /\ hstep' = 5
    /\ UNCHANGED <<dbvars, wvars, snap, startRow, hz, rpc, rxmin, pending, delivered, rchunks,
                   rtop, rgone, rfrom, polls>>

\* ---- the new owner's polls (reader.poll, reader.go:192-271; PollNamespaces, scheduler.go:222) ----

RowsIn(lo, hi) == {w \in Committed : wchunk[w] \in rchunks /\ lo < wid[w] /\ wid[w] <= hi}

\* Statement [1], pg_current_snapshot() (scheduler.go:224).
PollSnapshot ==
    /\ hstep = 5 /\ rpc = "idle" /\ polls < MaxPolls
    /\ rxmin' = SnapshotXmin
    /\ polls' = polls + 1
    /\ rpc' = "reread"
    /\ UNCHANGED <<dbvars, wvars, hvars, applied, readPos, pending, horizon, delivered, rchunks, rtop, rgone, rfrom>>

\* Statements [2], the re-read of (applied, readPos] on every chunk of the list (scheduler.go:235-241).
PollReread ==
    /\ rpc = "reread"
    /\ LET rows == RowsIn(applied, readPos)
       IN /\ delivered' = delivered \cup {wid[w] : w \in rows}
          /\ rfrom' = {wchunk[w] : w \in rows}
    /\ rpc' = "new"
    /\ UNCHANGED <<dbvars, wvars, hvars, rxmin, applied, readPos, pending, horizon, rchunks, rtop, rgone, polls>>

\* Statements [3], the rows above readPos on every chunk of the list (scheduler.go:243).
PollNew ==
    /\ rpc = "new"
    /\ LET rows == RowsIn(readPos, nextId)
       IN /\ delivered' = delivered \cup {wid[w] : w \in rows}
          /\ rfrom' = rfrom \cup {wchunk[w] : w \in rows}
          /\ readPos' = Max({wid[w] : w \in rows} \cup {readPos})
    /\ rpc' = "bound"
    /\ UNCHANGED <<dbvars, wvars, hvars, rxmin, applied, pending, horizon, rchunks, rtop, rgone, polls>>

\* nsState.advance (reader.go:49-77).
RECURSIVE Advance(_, _, _)
Advance(pend, app, x) ==
    IF pend = <<>> THEN [pending |-> pend, applied |-> app]
    ELSE IF Head(pend).m <= app THEN Advance(Tail(pend), app, x)
    ELSE IF x < Head(pend).bound THEN [pending |-> pend, applied |-> app]
    ELSE Advance(Tail(pend), Head(pend).m, x)

\* Statement [4], pg_current_xact_id() (scheduler.go:248), and the chunk list for the next poll,
\* ListTailChunks (scheduler.go:249). Then in Go: the horizon rule (reader.go:250-252), advance
\* (reader.go:254), the pending read (reader.go:259-261) and retain (reader.go:276-312): a chunk
\* that left the list stays while this poll returned rows from it or the window is not empty.
PollBound ==
    /\ rpc = "bound"
    /\ LET rp == IF horizon > 0 /\ rchunks # {} /\ readPos < horizon THEN horizon ELSE readPos
           adv == Advance(pending, applied, rxmin)
           ahead == /\ rp > adv.applied
                    /\ adv.pending = <<>> \/ rp > adv.pending[Len(adv.pending)].m
           list == TailChunks \cup (IF ListAllAbove THEN {c \in Chunks : c > rtop /\ cstate[c] # "PENDING"} ELSE {})
           kept == {c \in rchunks \ list : \/ c \in rfrom
                                           \/ adv.applied < rp
                                           \/ RetainOnePoll /\ c \notin rgone}
       IN /\ readPos' = rp
          /\ applied' = adv.applied
          /\ horizon' = IF horizon > 0 /\ adv.applied >= horizon THEN 0 ELSE horizon
          /\ pending' = IF ahead THEN Append(adv.pending, [m |-> rp, bound |-> nextXid])
                        ELSE adv.pending
          /\ rchunks' = IF list = {} THEN rchunks ELSE list \cup kept
          /\ rgone' = IF list = {} THEN rgone ELSE kept
          /\ rtop' = Max(list \cup {rtop})
    /\ nextXid' = nextXid + 1
    /\ rpc' = "idle"
    /\ UNCHANGED <<nextId, cstate, cfirst, ckpt, wvars, hvars, rxmin, delivered, rfrom, polls>>

Next ==
    \/ \E w \in Writers : Resolve(w) \/ Begin(w) \/ Insert(w) \/ InsertRefused(w) \/ Commit(w) \/ Rollback(w)
    \/ Roll
    \/ \E c \in Chunks : SealChunk(c)
    \/ \E c \in 1..(nextId - 1) : Checkpoint(c)
    \/ ReleasePartition \/ LoadSnapshot \/ ReadHorizon \/ ListChunks \/ StartReader
    \/ PollSnapshot \/ PollReread \/ PollNew \/ PollBound

Spec == Init /\ [][Next]_vars

\* Once the new owner's reader exists, every committed event at or below its applied position is in
\* the owner's snapshot or was delivered by the reader.
NoLostEvent ==
    hstep = 5 => \A w \in Committed : wid[w] <= applied => w \in snap \/ wid[w] \in delivered
====
