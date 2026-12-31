//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTick_RunsAtOnceThenEveryInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32

		go Tick(t.Context(), time.Hour, func(context.Context) { runs.Add(1) })

		synctest.Wait()
		assert.EqualValues(t, 1, runs.Load(), "invariant: the first run does not wait for the interval")

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.EqualValues(t, 2, runs.Load(), "invariant: then one run every interval")
	})
}
