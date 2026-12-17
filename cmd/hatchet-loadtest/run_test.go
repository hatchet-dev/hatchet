package main

import (
	"context"
	"testing"
	"time"
)

func TestExecutionTallyKeysOnActionAndEvent(t *testing.T) {
	tally := newExecutionTally()

	first := []executionKey{
		{action: "load-test-0:step-0", eventID: 1},
		// The same event on another fanout workflow and on another DAG step
		// are distinct task runs, not duplicates.
		{action: "load-test-1:step-0", eventID: 1},
		{action: "load-test-0:step-1", eventID: 1},
		{action: "load-test-0:step-0", eventID: 2},
	}
	for _, key := range first {
		if dup := tally.record(key); dup {
			t.Fatalf("record(%+v) = duplicate, want first execution", key)
		}
	}

	repeat := executionKey{action: "load-test-0:step-0", eventID: 1}
	if dup := tally.record(repeat); !dup {
		t.Fatalf("record(%+v) = first execution, want duplicate", repeat)
	}

	count, uniques := tally.counts()
	if count != 5 || uniques != 4 {
		t.Fatalf("counts() = (%d, %d), want (5, 4)", count, uniques)
	}
}

func TestDrainPreservesDuplicateObservationWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tally := newExecutionTally()
	key := executionKey{action: "step", eventID: 1}
	tally.record(key)

	const observation = 20 * time.Millisecond
	start := time.Now()
	tally.waitForDrain(ctx, 1, observation)
	if elapsed := time.Since(start); elapsed < observation || ctx.Err() != nil {
		t.Fatalf("drain took %s, want at least %s and less than the deadline", elapsed, observation)
	}
}

func TestDrainWaitsForDistinctExecutions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tally := newExecutionTally()
	key := executionKey{action: "step", eventID: 1}
	tally.record(key)
	tally.record(key)
	go func() {
		time.Sleep(10 * time.Millisecond)
		tally.record(executionKey{action: "step", eventID: 2})
	}()

	tally.waitForDrain(ctx, 2, 0)
	if count, uniques := tally.counts(); count != 3 || uniques != 2 || ctx.Err() != nil {
		t.Fatalf("drain stopped at (%d, %d), context error: %v", count, uniques, ctx.Err())
	}
}

func TestDrainStopsAtDeadlineWithMissingExecutions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	tally := newExecutionTally()
	tally.waitForDrain(ctx, 1, time.Minute)
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatal("stopped waiting before the missing execution timed out")
	}
}
