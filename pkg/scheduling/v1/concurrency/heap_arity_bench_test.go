package concurrency

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/enums"
)

var benchArities = []int{2, 3, 4, 8}

// benchSlots are n slots in arrival order (one priority, rising insert time), or with random
// priorities and insert times.
func benchSlots(n int, random bool) []slot {
	rng := rand.New(rand.NewPCG(1, 2))
	out := make([]slot, n)

	for i := range out {
		out[i] = slot{taskId: int64(i), taskInsertedAtNs: int64(i), scheduleTimeoutAtMs: int64(i) + 60_000, priority: 1}

		if random {
			out[i].taskInsertedAtNs = rng.Int64N(int64(n))
			out[i].scheduleTimeoutAtMs = rng.Int64N(int64(n))
			out[i].priority = rng.Int32N(4)
		}
	}

	return out
}

// BenchmarkSlotIndexArity: a queued index filled with n slots and drained, and one of n slots that
// takes one and gives one back per op.
//
//	go test -run x -bench BenchmarkSlotIndexArity -benchmem ./pkg/scheduling/v1/concurrency/
func BenchmarkSlotIndexArity(b *testing.B) {
	for _, n := range []int{1_000, 100_000, 1_000_000} {
		for _, order := range []string{"arrival", "random"} {
			slots := benchSlots(n, order == "random")

			for _, d := range benchArities {
				b.Run(fmt.Sprintf("fill-drain/n=%d/%s/d=%d", n, order, d), func(b *testing.B) {
					for b.Loop() {
						q := newSlotIndex(true, slotOrder{compare: priorityCompare, arity: d})

						for _, s := range slots {
							q.insert(s)
						}

						for q.len() > 0 {
							q.pop(1)
						}
					}

					b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds(), "slots/sec")
				})

				b.Run(fmt.Sprintf("churn/n=%d/%s/d=%d", n, order, d), func(b *testing.B) {
					q := newSlotIndex(true, slotOrder{compare: priorityCompare, arity: d})

					for _, s := range slots {
						q.insert(s)
					}

					for b.Loop() {
						s := q.pop(1)[0]
						s.taskInsertedAtNs += int64(n)
						s.scheduleTimeoutAtMs += int64(n)
						q.insert(s)
					}
				})
			}
		}
	}
}

// BenchmarkGroupArity is the v2 scheduler's use: a group with a backlog of n queued slots, decided
// until it is empty, each decision's fills finishing before the next.
//
//	go test -run x -bench BenchmarkGroupArity -benchmem ./pkg/scheduling/v1/concurrency/
func BenchmarkGroupArity(b *testing.B) {
	base := time.Unix(1_700_000_000, 0)

	for _, n := range []int{10_000, 1_000_000} {
		for _, d := range benchArities {
			b.Run(fmt.Sprintf("n=%d/d=%d", n, d), func(b *testing.B) {
				for b.Loop() {
					g := NewGroup("k", enums.V1ConcurrencyStrategyGROUPROUNDROBIN, 100, d)

					for i := range n {
						g.Enqueue(Slot{TaskID: int64(i), InsertedAt: base.Add(time.Duration(i)), Priority: 1})
					}

					for g.Queued() > 0 {
						fill, _, _ := g.Decide(base)

						for _, s := range fill {
							g.Remove(s.TaskID)
						}
					}
				}

				b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds(), "slots/sec")
			})
		}
	}
}
