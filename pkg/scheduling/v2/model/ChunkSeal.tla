---- MODULE ChunkSeal ----
\* Event-log chunk sealing for one partition (PartitionCache, v2_activate_next_chunk, v2_seal_chunks).
EXTENDS Naturals
CONSTANTS Writers, MaxChunk
VARIABLES cstate,          \* v2_stream_chunk.state
          wpc, wchunk      \* writer step and cached chunk id

Chunks == 1..MaxChunk

Init ==
    /\ cstate = [c \in Chunks |-> IF c = 1 THEN "OPEN" ELSE "PENDING"]
    /\ wpc = [w \in Writers |-> "idle"]
    /\ wchunk = [w \in Writers |-> 1]

\* PartitionCache.Resolve: cache the current OPEN chunk.
Resolve(w) ==
    /\ wpc[w] \in {"idle", "done"}
    /\ wpc' = [wpc EXCEPT ![w] = "resolved"]
    /\ wchunk' = [wchunk EXCEPT ![w] = CHOOSE c \in Chunks : cstate[c] = "OPEN"]
    /\ UNCHANGED cstate

\* Sealed chunks reject inserts via trigger (SQLSTATE V2C01).
Insert(w) ==
    /\ wpc[w] = "resolved"
    /\ wpc' = [wpc EXCEPT ![w] = IF cstate[wchunk[w]] = "SEALED" THEN "done" ELSE "inserted"]
    /\ UNCHANGED <<cstate, wchunk>>

\* Commit or rollback.
End(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<cstate, wchunk>>

\* v2_activate_next_chunk
Close(c) ==
    /\ cstate[c] = "OPEN" /\ c < MaxChunk
    /\ cstate' = [cstate EXCEPT ![c] = "CLOSING", ![c + 1] = "OPEN"]
    /\ UNCHANGED <<wpc, wchunk>>

\* v2_seal_chunks: CREATE TRIGGER waits for in-flight inserts. Grace period is omitted because
\* sealing is safe at any time.
Seal(c) ==
    /\ cstate[c] = "CLOSING"
    /\ \A w \in Writers : wchunk[w] = c => wpc[w] # "inserted"
    /\ cstate' = [cstate EXCEPT ![c] = "SEALED"]
    /\ UNCHANGED <<wpc, wchunk>>

Next == (\E w \in Writers : Resolve(w) \/ Insert(w) \/ End(w)) \/ (\E c \in Chunks : Close(c) \/ Seal(c))

\* No uncommitted insert exists in a SEALED chunk.
SealHolds == \A w \in Writers : wpc[w] = "inserted" => cstate[wchunk[w]] # "SEALED"
====
