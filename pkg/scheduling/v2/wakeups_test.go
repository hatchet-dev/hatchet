package v2

import (
	"testing"

	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func wakeupRows(tenantNamespaceID int64, ids ...int64) []repov2.EventRow {
	rows := make([]repov2.EventRow, len(ids))

	for i, id := range ids {
		rows[i] = repov2.EventRow{ID: id, TenantNamespaceID: tenantNamespaceID}
	}

	return rows
}

func rowIDs(rows []repov2.EventRow) []int64 {
	ids := make([]int64, len(rows))

	for i, row := range rows {
		ids[i] = row.ID
	}

	return ids
}

func all(int64) bool { return true }

func TestWakeupsMergeByNamespace(t *testing.T) {
	w := newWakeups(10)

	w.put(wakeupRows(7, 1, 2))
	w.put(wakeupRows(7, 3))

	rows, read := w.take(all)
	require.Equal(t, []int64{1, 2, 3}, rowIDs(rows))
	require.Empty(t, read)

	rows, read = w.take(all)
	require.Empty(t, rows, "taken once")
	require.Empty(t, read)
}

func TestWakeupsPastTheLimitBecomeOneRead(t *testing.T) {
	w := newWakeups(2)

	w.put(wakeupRows(7, 1, 2))
	w.put(wakeupRows(7, 3))
	w.put(wakeupRows(7, 4, 5))
	w.put(wakeupRows(8, 6))

	rows, read := w.take(all)
	require.Equal(t, []int64{6}, rowIDs(rows), "a namespace under the limit keeps its rows")
	require.Equal(t, []int64{7}, read, "the wake-ups past the limit, and every one after, are one read")
}

func TestWakeupsOfABusyNamespaceWait(t *testing.T) {
	w := newWakeups(10)

	w.put(wakeupRows(7, 1))
	w.put(wakeupRows(8, 2))

	rows, _ := w.take(func(tenantNamespaceID int64) bool { return tenantNamespaceID != 7 })
	require.Equal(t, []int64{2}, rowIDs(rows))

	w.put(wakeupRows(7, 3))

	rows, _ = w.take(all)
	require.Equal(t, []int64{1, 3}, rowIDs(rows), "held while busy, merged with what came after")
}

func TestReadForLetsTheRowsGo(t *testing.T) {
	w := newWakeups(10)

	w.put(wakeupRows(7, 1))
	w.readFor(7)
	w.put(wakeupRows(7, 2))

	rows, read := w.take(all)
	require.Empty(t, rows, "the read returns them")
	require.Equal(t, []int64{7}, read)
}
