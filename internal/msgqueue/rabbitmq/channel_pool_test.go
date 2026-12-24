package rabbitmq

import (
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "username and password",
			in:   "amqp://user:s3cret@rabbitmq-blue:5672/",
			want: "amqp://user:xxxxx@rabbitmq-blue:5672/",
		},
		{
			name: "username only",
			in:   "amqp://user@rabbitmq:5672/vhost",
			want: "amqp://user@rabbitmq:5672/vhost",
		},
		{
			name: "no credentials",
			in:   "amqp://rabbitmq:5672/",
			want: "amqp://rabbitmq:5672/",
		},
		{
			name: "unparseable",
			in:   "amqp://user:pass@rabbit:5672/\x7f%zz",
			want: "<unparseable url>",
		},
		{
			// A scheme-less string parses without a host, and Redacted would
			// return the credentials verbatim, so it must be masked entirely.
			name: "scheme-less with credentials",
			in:   "user:pass@rabbit:5672/vhost",
			want: "<unparseable url>",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactURL(tt.in)

			if got != tt.want {
				t.Errorf("redactURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRejectsConsumerTimeout(t *testing.T) {
	tests := []struct {
		name  string
		props amqp.Table
		want  bool
	}{
		{"3.13", amqp.Table{"product": "RabbitMQ", "version": "3.13.7"}, false},
		{"4.2", amqp.Table{"product": "RabbitMQ", "version": "4.2.9"}, false},
		{"4.3 pre-release", amqp.Table{"product": "RabbitMQ", "version": "4.3.0-rc.1"}, true},
		{"4.3", amqp.Table{"product": "RabbitMQ", "version": "4.3.0"}, true},
		{"4.10", amqp.Table{"product": "RabbitMQ", "version": "4.10.0"}, true},
		{"5.0", amqp.Table{"product": "RabbitMQ", "version": "5.0.0"}, true},
		{"other product", amqp.Table{"product": "LavinMQ", "version": "5.0.0"}, false},
		{"unreadable version", amqp.Table{"product": "RabbitMQ", "version": "unknown"}, false},
		{"no properties", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rejectsConsumerTimeout(tt.props); got != tt.want {
				t.Errorf("rejectsConsumerTimeout(%v) = %v, want %v", tt.props, got, tt.want)
			}
		})
	}
}
