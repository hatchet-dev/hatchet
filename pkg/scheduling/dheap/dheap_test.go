package dheap

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

type item struct{ key, pri int }

func compareItems(a, b item) int {
	return cmp.Or(cmp.Compare(a.pri, b.pri), cmp.Compare(a.key, b.key))
}

// TestHeapKeepsItsOrderAndPositions: random pushes, removals, changes and rebuilds keep every
// parent no greater than its children, tell moved each value's position, and pop in order, at
// every arity.
func TestHeapKeepsItsOrderAndPositions(t *testing.T) {
	for _, d := range []int{2, 3, 4, 5, 8, 16} {
		t.Run(fmt.Sprintf("d=%d", d), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(d), 1)) //nolint:gosec
			pos := map[int]int{}
			h := New(d, compareItems, func(v item, i int) {
				if i < 0 {
					delete(pos, v.key)
				} else {
					pos[v.key] = i
				}
			})
			next := 0
			fresh := func() item { next++; return item{key: next, pri: rng.IntN(50)} }

			for range 5000 {
				switch k := rng.IntN(6); {
				case k == 0 || h.Len() == 0:
					h.Push(fresh())
				case k == 1:
					h.Pop()
				case k == 2:
					h.Remove(rng.IntN(h.Len()))
				case k == 3:
					i := rng.IntN(h.Len())
					v := h.At(i)
					v.pri = rng.IntN(50)
					h.Set(i, v)
				case k == 4:
					h.PushMany(slices.Values([]item{fresh(), fresh(), fresh()}))
				default:
					if rng.IntN(50) == 0 {
						vs := []item{fresh(), fresh(), fresh(), fresh(), fresh()}
						clear(pos)
						h.Init(vs)
					}
				}

				check(t, &h, pos)
			}

			var popped []item
			for h.Len() > 0 {
				popped = append(popped, h.Pop())
			}
			require.True(t, slices.IsSortedFunc(popped, compareItems))
			require.Empty(t, pos)
		})
	}
}

func check(t *testing.T, h *Heap[item], pos map[int]int) {
	t.Helper()

	require.Len(t, pos, h.Len())

	for i := range h.Len() {
		require.Equal(t, i, pos[h.At(i).key], "position of %v", h.At(i))

		if i > 0 {
			p := (i - 1) / h.Arity()
			require.LessOrEqual(t, compareItems(h.At(p), h.At(i)), 0, "parent %d of %d", p, i)
		}
	}
}

func TestArityIsClamped(t *testing.T) {
	for d, want := range map[int]int{0: DefaultArity, 1: DefaultArity, 2: 2, 64: MaxArity} {
		h := New(d, compareItems, nil)
		require.Equal(t, want, h.Arity(), "arity %d", d)
	}
}
