package concurrency

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestIndexMatchesModel runs random inserts (replacing as retries do), deletes, pops, timeouts and
// undo scopes against a plain map of the slots, at several arities and with and without timeouts.
func TestIndexMatchesModel(t *testing.T) {
	for _, d := range []int{2, 4, 8} {
		for _, track := range []bool{true, false} {
			t.Run(fmt.Sprintf("d=%d/timeouts=%v", d, track), func(t *testing.T) {
				rng := rand.New(rand.NewPCG(uint64(d), 7)) //nolint:gosec
				q := newSlotIndex(track, slotOrder{compare: priorityCompare, arity: d})
				model := map[int64]slot{}
				var saved map[int64]slot

				sorted := func(m map[int64]slot, compare func(a, b slot) int) []slot {
					out := slices.Collect(maps.Values(m))
					slices.SortFunc(out, compare)
					return out
				}
				byTimeout := func(a, b slot) int {
					return timedOutCompare(timeoutEntry{a.taskId, a.scheduleTimeoutAtMs}, timeoutEntry{b.taskId, b.scheduleTimeoutAtMs})
				}

				for step := range 20_000 {
					switch k := rng.IntN(20); {
					case k < 8:
						// few ids and values, so replacements and equal re-inserts are common
						s := slot{
							taskId:              rng.Int64N(40),
							taskInsertedAtNs:    rng.Int64N(8),
							scheduleTimeoutAtMs: rng.Int64N(100),
							priority:            rng.Int32N(3),
							taskRetryCount:      rng.Int32N(2),
						}
						q.insert(s)
						model[s.taskId] = s
					case k < 11:
						id := rng.Int64N(40)
						got, ok := q.delete(id)
						want, wantOK := model[id]
						require.Equal(t, wantOK, ok, "step %d delete %d", step, id)
						require.Equal(t, want, got, "step %d delete %d", step, id)
						delete(model, id)
					case k < 14:
						n := 1 + rng.IntN(3)
						want := sorted(model, priorityCompare)
						want = want[:min(n, len(want))]
						got := q.pop(n)
						require.Equal(t, len(want), len(got), "step %d pop %d", step, n)
						for i := range want {
							require.Equal(t, want[i], got[i], "step %d pop %d", step, n)
							delete(model, want[i].taskId)
						}
					case k < 15 && track:
						now := rng.Int64N(100)
						var want []slot
						for _, s := range sorted(model, byTimeout) {
							if s.scheduleTimeoutAtMs <= now {
								want = append(want, s)
								delete(model, s.taskId)
							}
						}
						got := q.popTimedOut(time.UnixMilli(now))
						require.Equal(t, len(want), len(got), "step %d timeouts at %d", step, now)
						for i := range want {
							require.Equal(t, want[i], got[i], "step %d timeouts at %d", step, now)
						}
					case k < 16:
						head, ok := q.peek()
						if want := sorted(model, priorityCompare); len(want) > 0 {
							require.True(t, ok)
							require.Equal(t, want[0], head, "step %d peek", step)
						} else {
							require.False(t, ok)
						}
					case k < 17 && saved == nil:
						q.begin()
						saved = maps.Clone(model)
					case k < 18 && saved != nil:
						q.commit()
						saved = nil
					case k < 19 && saved != nil:
						q.rollback()
						model, saved = saved, nil
					}

					require.Equal(t, len(model), q.len(), "step %d len", step)
					for id, want := range model {
						got, ok := q.get(id)
						require.True(t, ok, "step %d get %d", step, id)
						require.Equal(t, want, got, "step %d get %d", step, id)
					}
					checkConsistent(t, q)
				}
			})
		}
	}
}
