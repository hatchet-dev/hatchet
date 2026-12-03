package v1

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestShutdownGuard_DrainWaitsForRegisteredRunsAndRefusesNewOnes(t *testing.T) {
	r := newShutdownGuard()

	require.True(t, r.register())

	drained := make(chan error, 1)
	go func() { drained <- r.drain(context.Background()) }()

	select {
	case err := <-drained:
		t.Fatalf("drain returned %v while a run was registered", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.False(t, r.register(), "a run must not be admitted while draining")

	r.extend()
	r.unregister()

	select {
	case err := <-drained:
		t.Fatalf("drain returned %v while an extension was registered", err)
	case <-time.After(50 * time.Millisecond):
	}

	r.unregister()

	select {
	case err := <-drained:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not return once every run had left")
	}

	require.NoError(t, r.drain(context.Background()), "a second drain returns at once")
}

func TestShutdownGuard_DrainReturnsContextErrorWhileARunIsStillRegistered(t *testing.T) {
	r := newShutdownGuard()

	require.True(t, r.register())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, r.drain(ctx), context.DeadlineExceeded)

	r.unregister()
}

func TestShutdownGuard_NilGatesNothing(t *testing.T) {
	var r *shutdownGuard

	require.True(t, r.register())
	r.extend()
	r.unregister()
	r.unregister()
	require.NoError(t, r.drain(context.Background()))
}
