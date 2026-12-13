package gocronutils

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNextAlignedStart(t *testing.T) {
	midnight := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	later := midnight.Add(17 * time.Hour).In(time.FixedZone("UTC+8", 8*60*60))

	for _, now := range []time.Time{midnight, later, midnight.Add(-time.Nanosecond)} {
		for _, interval := range []time.Duration{time.Millisecond, minPhase, time.Minute, 3 * time.Hour, 24 * time.Hour} {
			next := NextAlignedStart(now, interval)
			require.Greater(t, next.Sub(now), minPhase)
			require.LessOrEqual(t, next.Sub(now), minPhase+interval)
			require.Zero(t, next.UnixNano()%int64(interval))
			require.Equal(t, time.UTC, next.Location())
		}
	}

	const daily = 24 * time.Hour
	require.Equal(t, NextAlignedStart(midnight, daily), NextAlignedStart(later, daily))

	for _, interval := range []time.Duration{0, -time.Second} {
		require.Equal(t, later.UTC().Add(minPhase), NextAlignedStart(later, interval))
	}
}
