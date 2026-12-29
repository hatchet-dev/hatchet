//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func newTestListener() *multiplexedListener {
	logger := zerolog.Nop()

	return &multiplexedListener{subscribers: make(map[string][]*subscriber), l: &logger}
}

// collector is a subscriber that keeps the payloads it is handed.
type collector struct {
	mu  sync.Mutex
	got []string
}

func (c *collector) subscriber(inline bool) *subscriber {
	return &subscriber{ctx: context.Background(), inline: inline, f: func(_ context.Context, msg *PubSubMessage) error {
		c.mu.Lock()
		defer c.mu.Unlock()

		c.got = append(c.got, string(msg.Payload))

		return nil
	}}
}

func (c *collector) waitFor(t *testing.T, n int) []string {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		c.mu.Lock()
		got := slices.Clone(c.got)
		c.mu.Unlock()

		if len(got) >= n || time.Now().After(deadline) {
			if len(got) != n {
				t.Fatalf("expected %d messages, got %d", n, len(got))
			}

			return got
		}

		time.Sleep(time.Millisecond)
	}
}

func TestMultiplexedListener_SubscribeUnsubscribe(t *testing.T) {
	m := newTestListener()
	a, b := (&collector{}).subscriber(false), (&collector{}).subscriber(true)

	m.subscribe(testQueueName, a)
	m.subscribe(testQueueName, b)

	if len(m.subscribers[testQueueName]) != 2 {
		t.Fatalf("expected 2 subscribers, got %d", len(m.subscribers[testQueueName]))
	}

	m.unsubscribe(testQueueName, a)

	if len(m.subscribers[testQueueName]) != 1 || m.subscribers[testQueueName][0] != b {
		t.Fatal("expected only the other subscriber to remain")
	}

	m.unsubscribe(testQueueName, b)

	if _, ok := m.subscribers[testQueueName]; ok {
		t.Fatal("expected the queue to be removed after its last unsubscribe")
	}
}

func TestMultiplexedListener_PublishToSubscribers(t *testing.T) {
	m := newTestListener()
	var async, inline collector

	m.subscribe(testQueueName, async.subscriber(false))
	m.subscribe(testQueueName, inline.subscriber(true))
	m.subscribe("other-queue", (&collector{}).subscriber(true))

	m.publishToSubscribers(&PubSubMessage{QueueName: testQueueName, Payload: []byte("test-payload")})

	if got := inline.waitFor(t, 1); got[0] != "test-payload" {
		t.Fatalf("inline subscriber got %q", got[0])
	}

	if got := async.waitFor(t, 1); got[0] != "test-payload" {
		t.Fatalf("subscriber got %q", got[0])
	}
}

func TestMultiplexedListener_PublishToNonExistentQueue(t *testing.T) {
	newTestListener().publishToSubscribers(&PubSubMessage{QueueName: "non-existent-queue", Payload: []byte("test-payload")})
}

func TestMultiplexedListener_ConcurrentSubscribersAndPublishers(t *testing.T) {
	m := newTestListener()
	collectors := make([]*collector, 10)

	var wg sync.WaitGroup

	for i := range collectors {
		collectors[i] = &collector{}
		wg.Go(func() { m.subscribe(testQueueName, collectors[i].subscriber(i%2 == 0)) })
	}

	wg.Wait()

	for range 10 {
		wg.Go(func() {
			for range 10 {
				m.publishToSubscribers(&PubSubMessage{QueueName: testQueueName, Payload: []byte("test-payload")})
			}
		})
	}

	wg.Wait()

	for _, c := range collectors {
		c.waitFor(t, 100)
	}
}

const testQueueName = "test-queue"

var byteOverhead []byte = []byte(`{"queue_name":"test-queue","payload":}`)
var byteOverheadSize = len(byteOverhead)

// TestPubSubMessageWrappedSize verifies that we correctly calculate the size
// of messages after wrapping in PubSubMessage, accounting for JSON marshaling
// overhead without double base64 encoding. PostgreSQL's pg_notify has an 8000 byte limit.
func TestPubSubMessageWrappedSize(t *testing.T) {
	tests := []struct {
		name             string
		queueName        string
		payloadSize      int  // size of the original JSON payload
		expectUnderLimit bool // expect to be under pg_notify's 8000 byte limit
	}{
		{
			name:             "small message stays under limit",
			queueName:        testQueueName,
			payloadSize:      1000,
			expectUnderLimit: true,
		},
		{
			name:             "7000 byte message should stay under limit",
			queueName:        testQueueName,
			payloadSize:      7000,
			expectUnderLimit: true,
		},
		{
			name:             "7999 byte message at the boundary",
			queueName:        testQueueName,
			payloadSize:      7999 - byteOverheadSize,
			expectUnderLimit: true, // 7950 + 38 byte PubSubMessage wrapper = 7988, just under 8000
		},
		{
			name:             "8001 byte message should exceed limit",
			queueName:        testQueueName,
			payloadSize:      8001 - byteOverheadSize,
			expectUnderLimit: false, // 7970 + 38 byte PubSubMessage wrapper = 8008, exceeds 8000
		},
	}

	logger := zerolog.Nop()
	m := &multiplexedListener{
		l: &logger,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a JSON payload of exactly the specified size
			payload := createJSONPayload(tt.payloadSize)

			// Use the actual wrapMessage method to wrap and marshal
			wrappedBytes, err := m.wrapMessage(tt.queueName, payload)
			if err != nil {
				t.Fatalf("failed to wrap message: %v", err)
			}

			wrappedSize := len(wrappedBytes)
			underLimit := wrappedSize <= 8000

			t.Logf("Overhead size: %d bytes", byteOverheadSize)

			t.Logf("Original payload size: %d, Wrapped size: %d", len(payload), wrappedSize)

			if underLimit != tt.expectUnderLimit {
				t.Errorf("Expected under 8000 bytes: %v, but got size: %d (under: %v)",
					tt.expectUnderLimit, wrappedSize, underLimit)
			}
		})
	}
}

// TestEmptyPayloadHandling verifies that empty payloads are handled correctly
func TestEmptyPayloadHandling(t *testing.T) {
	logger := zerolog.Nop()
	m := &multiplexedListener{
		l: &logger,
	}

	// Test wrapping an empty payload
	wrappedBytes, err := m.wrapMessage("test-queue", "")
	if err != nil {
		t.Fatalf("failed to wrap empty message: %v", err)
	}

	// Should produce valid JSON with null payload
	expected := `{"queue_name":"test-queue","payload":null}`
	actual := string(wrappedBytes)
	if actual != expected {
		t.Errorf("Expected %s, got %s", expected, actual)
	}

	t.Logf("Empty payload wrapped as: %s", actual)
	t.Logf("Size: %d bytes", len(wrappedBytes))
}

// createJSONPayload creates a JSON string of exactly the specified size
func createJSONPayload(size int) string {
	// Create a simple JSON object with a large string field
	// The JSON structure will be: {"data":"<padding>"}
	// Structure overhead: { (1) + "data" (6) + : (1) + " (1) + " (1) + } (1) = 11 bytes
	const jsonStructureOverhead = 11
	paddingSize := size - jsonStructureOverhead
	if paddingSize < 0 {
		paddingSize = 0
	}
	padding := strings.Repeat("x", paddingSize)
	payload := map[string]string{
		"data": padding,
	}
	bytes, _ := json.Marshal(payload)
	return string(bytes)
}

func TestMultiplexedListener_NoSubscriberDropsABurst(t *testing.T) {
	m := newTestListener()
	var async, inline collector

	m.subscribe("wakeups", async.subscriber(false))
	m.subscribe("wakeups", inline.subscriber(true))

	for i := range 1000 {
		m.publishToSubscribers(&PubSubMessage{QueueName: "wakeups", Payload: json.RawMessage(strconv.Itoa(i))})
	}

	async.waitFor(t, 1000)

	for i, payload := range inline.waitFor(t, 1000) {
		if payload != strconv.Itoa(i) {
			t.Fatalf("inline message %d out of order: %s", i, payload)
		}
	}
}
