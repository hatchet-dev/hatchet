package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestStreamCursorRoundTrips(t *testing.T) {
	c := StreamCursor{Offset: 3, EventID: 98765}

	parsed, err := ParseStreamCursor(c.String())
	require.NoError(t, err)
	require.Equal(t, c, parsed)

	_, err = ParseStreamCursor("not-a-cursor")
	require.Error(t, err)
}

func TestUUIDv7FloorOrdersByTime(t *testing.T) {
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	floor := uuidV7Floor(at)

	require.Equal(t, uuid.Version(7), floor.Version())
	require.Equal(t, at.UnixMilli(), time.Unix(floor.Time().UnixTime()).UnixMilli())
	require.Less(t, floor.String(), uuidV7Floor(at.Add(time.Millisecond)).String())
}
