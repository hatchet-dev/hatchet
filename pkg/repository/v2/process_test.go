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

// stubTenants is a tenant set that is empty until optedIn is set.
type stubTenants struct {
	TenantRepository
	optedIn atomic.Bool
}

func (s *stubTenants) Any() bool { return s.optedIn.Load() }

// A loop with a long interval, such as the day partitions' 15 minutes, starts when the first tenant
// opts in, not at the end of an interval that began before it.
func TestTickIfAnyTenant_FirstOptIn_RunsBeforeTheIntervalEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		tenants := &stubTenants{}

		var runs atomic.Int32

		go TickIfAnyTenant(t.Context(), tenants, time.Hour, func(context.Context) { runs.Add(1) })

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Zero(t, runs.Load(), "invariant: nothing runs while no tenant is on v2")

		tenants.optedIn.Store(true)

		time.Sleep(tenantRefreshInterval)
		synctest.Wait()
		assert.EqualValues(t, 1, runs.Load(), "invariant: the first run follows the first opt-in within %s, whatever the interval", tenantRefreshInterval)

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.EqualValues(t, 2, runs.Load(), "invariant: then one run every interval")
	})
}
