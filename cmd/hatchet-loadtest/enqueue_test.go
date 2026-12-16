package main

import (
	"context"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/loadtest/eventkeys"
)

func TestEnqueueExactCountPerKey(t *testing.T) {
	config := LoadTestConfig{EventCount: 3, EventKeys: []eventkeys.EventKey{"first", "second"}}
	ticks := make(chan time.Time, 4)
	for range cap(ticks) {
		ticks <- time.Now()
	}
	jobs := make(chan pushJob, 8)
	enqueueEvents(t.Context(), config, "", ticks, jobs)
	if len(jobs) != 6 {
		t.Fatalf("got %d jobs, want 6", len(jobs))
	}
	for id := int64(1); id <= 3; id++ {
		for _, key := range config.EventKeys {
			if job := <-jobs; job.event.ID != id || job.eventKey != key {
				t.Fatalf("got %+v, want ID %d for %q", job, id, key)
			}
		}
	}
}

func TestEnqueueStopsWithoutTicks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	enqueueEvents(ctx, LoadTestConfig{EventCount: 1}, "", nil, nil)
	enqueueEvents(t.Context(), LoadTestConfig{Duration: time.Millisecond}, "", nil, nil)
}
