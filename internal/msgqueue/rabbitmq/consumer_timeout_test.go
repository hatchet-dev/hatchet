package rabbitmq

import (
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestWithConsumerTimeoutOmitsUnsupportedArgOnExclusiveClassicQueues(t *testing.T) {
	args := withConsumerTimeout(amqp.Table{
		"x-message-ttl": int32(20000),
	}, true)

	if _, ok := args["x-consumer-timeout"]; ok {
		t.Fatal("exclusive classic queues must not set x-consumer-timeout; RabbitMQ 4.4 returns 406 PRECONDITION_FAILED")
	}

	if args["x-message-ttl"] != int32(20000) {
		t.Fatalf("other queue arguments were dropped: %#v", args)
	}

	// PubSub subscriber queues pass a nil argument table.
	if _, ok := withConsumerTimeout(nil, true)["x-consumer-timeout"]; ok {
		t.Fatal("nil exclusive args must not set x-consumer-timeout")
	}
}

func TestWithConsumerTimeoutKeepsArgOnDurableNonExclusiveQueues(t *testing.T) {
	args := withConsumerTimeout(amqp.Table{}, false)

	got, ok := args["x-consumer-timeout"]
	if !ok {
		t.Fatal("durable non-exclusive queues must set x-consumer-timeout for quorum queues")
	}

	if got != consumerTimeout.Milliseconds() {
		t.Fatalf("x-consumer-timeout = %v, want %d", got, consumerTimeout.Milliseconds())
	}
}
