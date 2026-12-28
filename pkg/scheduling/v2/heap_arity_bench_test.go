package v2

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/dheap"
)

var benchArities = []int{2, 3, 4, 8}

// BenchmarkTimersArity: n sleeps pushed in random order and fired.
//
//	go test -run x -bench BenchmarkTimersArity -benchmem ./pkg/scheduling/v2/
func BenchmarkTimersArity(b *testing.B) {
	base := time.Unix(1_700_000_000, 0)

	for _, n := range []int{1_000, 100_000, 1_000_000} {
		rng := rand.New(rand.NewPCG(1, 2))
		ts := make([]timer, n)

		for i := range ts {
			ts[i] = timer{at: base.Add(time.Duration(rng.Int64N(int64(time.Hour)))).UnixNano(), key: waitKey{node: int64(i)}}
		}

		for _, d := range benchArities {
			b.Run(fmt.Sprintf("n=%d/d=%d", n, d), func(b *testing.B) {
				for b.Loop() {
					h := dheap.New(d, compareTimers, nil)

					for _, t := range ts {
						h.Push(t)
					}

					for h.Len() > 0 {
						h.Pop()
					}
				}

				b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds(), "timers/sec")
			})
		}
	}
}

// BenchmarkPickerArity: one pass assigning tasks of one action until every worker is full.
//
//	go test -run x -bench BenchmarkPickerArity -benchmem ./pkg/scheduling/v2/
func BenchmarkPickerArity(b *testing.B) {
	const slots = 100

	for _, n := range []int{16, 256, 4096} {
		for _, d := range benchArities {
			b.Run(fmt.Sprintf("workers=%d/d=%d", n, d), func(b *testing.B) {
				workers := make([]*worker, n)

				for i := range workers {
					workers[i] = &worker{id: workerID(i), used: make(map[string]int32), max: map[string]int32{repov2.SlotTypeDefault: slots}}
					workers[i].setActions([]string{"a"})
				}

				t := &task{actionID: "a", slotType: repov2.SlotTypeDefault}

				for b.Loop() {
					for _, w := range workers {
						w.used[repov2.SlotTypeDefault] = 0
					}

					p := newPicker(workers, d)

					for w := p.pick(t); w != nil; w = p.pick(t) {
						w.used[repov2.SlotTypeDefault]++
					}
				}

				b.ReportMetric(float64(n*slots)*float64(b.N)/b.Elapsed().Seconds(), "picks/sec")
			})
		}
	}
}
