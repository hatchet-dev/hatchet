package v2

import (
	"cmp"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// affinity is where a task wants to run: its sticky strategy toward a desired worker, else its
// desired labels. v1 reads labels only when the task is not sticky.
type affinity struct {
	sticky        sqlcv2.V2StickyStrategy
	desiredWorker *uuid.UUID
	labels        []repov2.DesiredLabel
	// key names the labels (labelsKey), computed once: tasks with the same key rank every worker
	// the same, which the picker's heaps are shared by
	key string
}

func newAffinity(sticky sqlcv2.V2StickyStrategy, desiredWorker *uuid.UUID, labels []byte) affinity {
	a := affinity{sticky: sticky, desiredWorker: desiredWorker}

	if len(labels) > 0 {
		// labels nobody can read steer nothing: the task still runs
		_ = json.Unmarshal(labels, &a.labels)
	}

	a.key = labelsKey(a.labels)

	return a
}

// labelsKey names a task's desired labels, "" for none.
func labelsKey(labels []repov2.DesiredLabel) string {
	if len(labels) == 0 {
		return ""
	}

	var b strings.Builder

	for _, l := range labels {
		b.WriteString(l.Key)
		b.WriteByte(0)
		b.WriteString(l.Comparator)
		b.WriteByte(0)

		if l.StrValue != nil {
			b.WriteString(*l.StrValue)
		}

		b.WriteByte(0)

		if l.IntValue != nil {
			b.WriteString(strconv.FormatInt(int64(*l.IntValue), 10))
		}

		b.WriteByte(0)

		if l.Required {
			b.WriteByte(1)
		}

		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(int64(l.Weight), 10))
		b.WriteByte(0)
	}

	return b.String()
}

// rank is how much the task wants the worker, higher first; ok is false when it must not run
// there: a HARD sticky task away from its desired worker, or a worker missing a required label.
func (a affinity) rank(w *worker) (rank int, ok bool) {
	switch a.sticky {
	case sqlcv2.V2StickyStrategyHARD:
		return 0, a.desiredWorker == nil || *a.desiredWorker == w.id
	case sqlcv2.V2StickyStrategySOFT:
		if a.desiredWorker != nil && *a.desiredWorker == w.id {
			return 1, true
		}

		return 0, true
	case sqlcv2.V2StickyStrategyNONE:
	}

	weight := w.weight(a.labels)

	return weight, weight >= 0
}

func (w *worker) setLabels(labels []repov2.WorkerLabel) {
	w.labels = enumerables.KeyBy(labels, func(l repov2.WorkerLabel) string { return l.Key })
}

// weight is the summed weight of the desired labels the worker meets, -1 when it misses a required
// one (v1's computeWeight).
func (w *worker) weight(desired []repov2.DesiredLabel) int {
	total := 0

	for _, d := range desired {
		l, ok := w.labels[d.Key]

		switch {
		case ok && meets(l, d):
			total += int(d.Weight)
		case d.Required:
			return -1
		}
	}

	return total
}

// comparators decide a label's comparison with the desired value, as cmp.Compare gives it.
var comparators = map[sqlcv2.V2WorkerLabelComparator]func(c int) bool{
	sqlcv2.V2WorkerLabelComparatorEQUAL:              func(c int) bool { return c == 0 },
	sqlcv2.V2WorkerLabelComparatorNOTEQUAL:           func(c int) bool { return c != 0 },
	sqlcv2.V2WorkerLabelComparatorGREATERTHAN:        func(c int) bool { return c > 0 },
	sqlcv2.V2WorkerLabelComparatorGREATERTHANOREQUAL: func(c int) bool { return c >= 0 },
	sqlcv2.V2WorkerLabelComparatorLESSTHAN:           func(c int) bool { return c < 0 },
	sqlcv2.V2WorkerLabelComparatorLESSTHANOREQUAL:    func(c int) bool { return c <= 0 },
}

// meets: the label compares to the desired value as the comparator wants. Strings compare for
// (in)equality only, integers for every comparator.
func meets(l repov2.WorkerLabel, d repov2.DesiredLabel) bool {
	comparator := sqlcv2.V2WorkerLabelComparator(d.Comparator)
	holds, ok := comparators[comparator]

	if !ok {
		return false
	}

	equality := comparator == sqlcv2.V2WorkerLabelComparatorEQUAL || comparator == sqlcv2.V2WorkerLabelComparatorNOTEQUAL

	if equality && l.StrValue != nil && d.StrValue != nil && holds(cmp.Compare(*l.StrValue, *d.StrValue)) {
		return true
	}

	return l.IntValue != nil && d.IntValue != nil && holds(cmp.Compare(*l.IntValue, *d.IntValue))
}
