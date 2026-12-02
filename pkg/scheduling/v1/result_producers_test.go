package v1

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResultProducers_DrainWaitsForRegisteredRunsAndRefusesNewOnes(t *testing.T) {
	r := newResultProducers()

	require.True(t, r.enter())

	drained := make(chan error, 1)
	go func() { drained <- r.drain(context.Background()) }()

	select {
	case err := <-drained:
		t.Fatalf("drain returned %v while a run was registered", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.False(t, r.enter(), "a run must not be admitted while draining")

	r.extend()
	r.leave()

	select {
	case err := <-drained:
		t.Fatalf("drain returned %v while an extension was registered", err)
	case <-time.After(50 * time.Millisecond):
	}

	r.leave()

	select {
	case err := <-drained:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not return once every run had left")
	}

	require.NoError(t, r.drain(context.Background()), "a second drain returns at once")
}

func TestResultProducers_DrainReturnsContextErrorWhileARunIsStillRegistered(t *testing.T) {
	r := newResultProducers()

	require.True(t, r.enter())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, r.drain(ctx), context.DeadlineExceeded)

	r.leave()
}

func TestResultProducers_NilGatesNothing(t *testing.T) {
	var r *resultProducers

	require.True(t, r.enter())
	r.extend()
	r.leave()
	r.leave()
	require.NoError(t, r.drain(context.Background()))
}
