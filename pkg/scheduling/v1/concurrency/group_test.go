package concurrency

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/enums"
)

var groupT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func groupSlot(id int64) Slot {
	return Slot{TaskID: id, InsertedAt: groupT0.Add(time.Duration(id) * time.Second), Priority: 1}
}

func groupTaskIDs(slots []Slot) []int64 {
	out := make([]int64, len(slots))

	for i, s := range slots {
		out[i] = s.TaskID
	}

	return out
}

func TestGroupRoundRobinFillsUpToMaxRuns(t *testing.T) {
	g := NewGroup("k", enums.V1ConcurrencyStrategyGROUPROUNDROBIN, 2, 0)

	for id := int64(1); id <= 3; id++ {
		g.Enqueue(groupSlot(id))
	}

	fill, cancel, timedOut := g.Decide(groupT0)
	require.Equal(t, []int64{1, 2}, groupTaskIDs(fill))
	require.Empty(t, cancel)
	require.Empty(t, timedOut)
	require.Equal(t, 2, g.Running())
	require.Equal(t, 1, g.Queued())

	g.Remove(1)
	fill, _, _ = g.Decide(groupT0)
	require.Equal(t, []int64{3}, groupTaskIDs(fill))
	require.Equal(t, 0, g.Queued())
}

func TestGroupCancelInProgressEvictsTheOldestRunner(t *testing.T) {
	g := NewGroup("k", enums.V1ConcurrencyStrategyCANCELINPROGRESS, 1, 0)
	g.AddRunning(groupSlot(1))
	g.Enqueue(groupSlot(2))

	fill, cancel, _ := g.Decide(groupT0)
	require.Equal(t, []int64{2}, groupTaskIDs(fill))
	require.Equal(t, []int64{1}, groupTaskIDs(cancel))
	require.Equal(t, 1, g.Running())
}

func TestGroupAddRunningTakesTheSlotOutOfTheQueue(t *testing.T) {
	g := NewGroup("k", enums.V1ConcurrencyStrategyCANCELNEWEST, 1, 0)
	g.Enqueue(groupSlot(1))
	g.AddRunning(groupSlot(1))

	require.Equal(t, 1, g.Running())
	require.Equal(t, 0, g.Queued())

	g.Enqueue(groupSlot(2))
	fill, cancel, _ := g.Decide(groupT0)
	require.Empty(t, fill)
	require.Equal(t, []int64{2}, groupTaskIDs(cancel))
	require.True(t, g.Running() == 1 && g.Queued() == 0)
}

func TestGroupTimesOutQueuedSlots(t *testing.T) {
	g := NewGroup("k", enums.V1ConcurrencyStrategyGROUPROUNDROBIN, 0, 0)
	s := groupSlot(1)
	s.ScheduleTimeoutAt = groupT0.Add(time.Minute)
	g.Enqueue(s)

	_, _, timedOut := g.Decide(groupT0)
	require.Empty(t, timedOut)

	_, _, timedOut = g.Decide(groupT0.Add(time.Minute))
	require.Equal(t, []int64{1}, groupTaskIDs(timedOut))
	require.True(t, g.Empty())
}

func TestGroupObserveMaxRunsNewestWins(t *testing.T) {
	g := NewGroup("k", enums.V1ConcurrencyStrategyGROUPROUNDROBIN, 1, 0)
	g.ObserveMaxRuns(3, groupT0.Add(2*time.Second))
	g.ObserveMaxRuns(1, groupT0.Add(time.Second))

	for id := int64(1); id <= 4; id++ {
		g.Enqueue(groupSlot(id))
	}

	fill, _, _ := g.Decide(groupT0)
	require.Len(t, fill, 3)
}
