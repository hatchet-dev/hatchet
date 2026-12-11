package v2

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRunEntryKeyIgnoresInputKeyOrder(t *testing.T) {
	assert.Equal(t, RunEntryKey("child", []byte(`{"a":1,"b":{"c":2,"d":3}}`)), RunEntryKey("child", []byte(`{"b":{"d":3,"c":2},"a":1}`)))
	assert.NotEqual(t, RunEntryKey("child", []byte(`{"a":1}`)), RunEntryKey("child", []byte(`{"a":2}`)))
	assert.NotEqual(t, RunEntryKey("child", []byte(`{"a":1}`)), RunEntryKey("other", []byte(`{"a":1}`)))
}

func TestWaitEntryKeyIgnoresOrderAndDeadlines(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)

	sleep := func(d string, until time.Time) WaitCondition {
		return WaitCondition{Kind: "SLEEP", ReadableDataKey: "sleep", SleepFor: d, SleepUntil: &until}
	}
	event := WaitCondition{Kind: "USER_EVENT", ReadableDataKey: "event", EventKey: "user:update"}

	assert.Equal(t, WaitEntryKey([]WaitCondition{sleep("2s", now), event}), WaitEntryKey([]WaitCondition{event, sleep("2s", later)}))
	assert.NotEqual(t, WaitEntryKey([]WaitCondition{sleep("2s", now)}), WaitEntryKey([]WaitCondition{sleep("4s", now)}))
}

func TestEntryKeysDifferByKind(t *testing.T) {
	assert.NotEqual(t, MemoEntryKey([]byte("k")), entryKey(DurableEntryKindRun, []byte("k")))
}
