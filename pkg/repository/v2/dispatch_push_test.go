//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDispatchMessagesArePackedUnderTheLimitInOrder(t *testing.T) {
	var msgs []*DispatchMessage

	for range 300 {
		msgs = append(msgs, &DispatchMessage{Kind: DispatchMessageCancel, TenantID: uuid.New(), WorkerID: uuid.New()})
	}

	big := &DispatchMessage{Kind: DispatchMessageCancel, Namespace: strings.Repeat("x", 2*dispatchPayloadBytes)}
	msgs = append(msgs, big)

	payloads, err := packDispatch(msgs)
	require.NoError(t, err)
	require.Greater(t, len(payloads), 2)

	var got []*DispatchMessage

	for i, p := range payloads {
		if i < len(payloads)-1 {
			require.LessOrEqual(t, len(p), dispatchPayloadBytes)
		}

		decoded, err := DecodeDispatchPayload(p)
		require.NoError(t, err)
		got = append(got, decoded...)
	}

	require.Equal(t, msgs, got)
}

func TestSingleDispatchMessagePayloadIsDecoded(t *testing.T) {
	m := &DispatchMessage{Kind: DispatchMessageCancel, WorkerID: uuid.New()}
	b, err := json.Marshal(m)
	require.NoError(t, err)

	got, err := DecodeDispatchPayload(b)
	require.NoError(t, err)
	require.Equal(t, []*DispatchMessage{m}, got)
}

func TestWakeRowsArePackedUnderTheLimitInOrder(t *testing.T) {
	var rows []EventRow

	for i := range 500 {
		rows = append(rows, EventRow{ID: int64(i), TenantNamespaceID: 1, TopicID: uuid.New(), Kind: EventKindTaskCreated, Header: json.RawMessage(`{"attempt":0}`)})
	}

	payloads, err := packRows(rows)
	require.NoError(t, err)
	require.Greater(t, len(payloads), 2)

	var got []EventRow

	for _, p := range payloads {
		require.LessOrEqual(t, len(p), wakePayloadBytes)

		var decoded []EventRow
		require.NoError(t, json.Unmarshal(p, &decoded))
		got = append(got, decoded...)
	}

	require.Len(t, got, len(rows))

	for i := range rows {
		require.Equal(t, rows[i].ID, got[i].ID)
		require.Equal(t, rows[i].TopicID, got[i].TopicID)
	}
}
