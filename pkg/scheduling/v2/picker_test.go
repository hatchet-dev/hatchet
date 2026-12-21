package v2

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func TestPickerPicksWhatTheScanPicks(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	actions := []string{"a", "b", "c"}
	slotTypes := []string{repov2.SlotTypeDefault, repov2.SlotTypeDurable}
	comparators := []sqlcv2.V2WorkerLabelComparator{
		sqlcv2.V2WorkerLabelComparatorEQUAL, sqlcv2.V2WorkerLabelComparatorGREATERTHAN, sqlcv2.V2WorkerLabelComparatorLESSTHANOREQUAL,
	}

	for round := range 300 {
		var workers []*worker

		for i := range 1 + rng.IntN(12) {
			zone := rng.Int32N(4)
			w := &worker{id: workerID(i), used: make(map[string]int32), max: make(map[string]int32)}
			w.setActions([]string{actions[rng.IntN(3)], actions[rng.IntN(3)]})
			w.setLabels([]repov2.WorkerLabel{{Key: "zone", IntValue: &zone}})

			for _, st := range slotTypes {
				w.max[st] = rng.Int32N(5)
				w.used[st] = rng.Int32N(w.max[st] + 1)
			}

			workers = append(workers, w)
		}

		p := newPicker(workers)

		for n := range 60 {
			// one or two units of a type, now and then of both types
			task := &task{actionID: actions[rng.IntN(3)], slots: map[string]int32{slotTypes[rng.IntN(2)]: 1 + rng.Int32N(2)}}

			if rng.IntN(4) == 0 {
				task.slots[slotTypes[0]], task.slots[slotTypes[1]] = 1, 1
			}

			for range rng.IntN(3) {
				v := rng.Int32N(4)
				task.affinity.labels = append(task.affinity.labels, repov2.DesiredLabel{
					Key: "zone", IntValue: &v, Required: rng.IntN(2) == 0, Weight: 1 + rng.Int32N(5), Comparator: string(comparators[rng.IntN(3)]),
				})
			}

			want := pick(workers, task)
			require.Equal(t, want, p.pick(task), "round %d task %d", round, n)

			if want != nil {
				want.take(task.slots)
			}
		}
	}
}
