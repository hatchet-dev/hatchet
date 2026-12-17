package v2

import (
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func TestBusyLoopTakesNoRowsAndAsksForAReadOnceIdle(t *testing.T) {
	l := zerolog.Nop()
	reads := 0
	m := newNamespaceManager(repov2.Namespace{ID: 7}, repov2.Grant{}, uuid.New(), nil, &l, PoolOpts{}, nil, func() { reads++ })

	require.True(t, m.accepting())
	m.push(inbound{rows: []repov2.EventRow{{ID: 1, TenantNamespaceID: 7}}, applied: 1})

	require.False(t, m.accepting(), "rows handed and not yet decided on")
	m.push(inbound{applied: 1})

	<-m.in.ready
	m.in.take()
	m.idle()

	require.Equal(t, 1, reads, "the rows kept from it while busy are asked for")
	require.True(t, m.accepting())

	m.idle()
	require.Equal(t, 1, reads, "nothing was kept, nothing to ask for")
}

func TestIdleWithRowsWaitingStaysBusy(t *testing.T) {
	l := zerolog.Nop()
	reads := 0
	m := newNamespaceManager(repov2.Namespace{ID: 7}, repov2.Grant{}, uuid.New(), nil, &l, PoolOpts{}, nil, func() { reads++ })

	m.push(inbound{rows: []repov2.EventRow{{ID: 1, TenantNamespaceID: 7}}, applied: 1})
	require.False(t, m.accepting())

	// the loop finishes its pass while the rows above are still waiting for it
	m.idle()

	require.False(t, m.accepting(), "busy until the waiting rows are taken")
	require.Zero(t, reads)
}
