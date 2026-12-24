package rabbitmq

import (
	"context"
	"errors"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePublisherChannel struct {
	publishErr        error
	publishConfirmErr error
	waitFn            func(context.Context) (bool, error)

	publishCalls        int
	publishConfirmCalls int
}

func (f *fakePublisherChannel) publish(_ context.Context, _, _ string, _, _ bool, _ amqp.Publishing) error {
	f.publishCalls++
	return f.publishErr
}

func (f *fakePublisherChannel) publishConfirm(_ context.Context, _, _ string, _, _ bool, _ amqp.Publishing) (func(context.Context) (bool, error), error) {
	f.publishConfirmCalls++
	if f.publishConfirmErr != nil {
		return nil, f.publishConfirmErr
	}
	return f.waitFn, nil
}

func TestWithPublisherConfirmsOption(t *testing.T) {
	opts := defaultMessageQueueImplOpts()
	assert.False(t, opts.publisherConfirms)

	WithPublisherConfirms(true)(opts)
	assert.True(t, opts.publisherConfirms)

	WithPublisherConfirms(false)(opts)
	assert.False(t, opts.publisherConfirms)
}

func TestPublishToChannel(t *testing.T) {
	publishErr := errors.New("broken pipe")

	tests := []struct {
		name            string
		confirm         bool
		ch              *fakePublisherChannel
		wantErr         error
		wantDestroy     bool
		wantPubCalls    int
		wantConfirmCall int
	}{
		{
			name:            "confirms off succeeds without waiting",
			confirm:         false,
			ch:              &fakePublisherChannel{},
			wantErr:         nil,
			wantDestroy:     false,
			wantPubCalls:    1,
			wantConfirmCall: 0,
		},
		{
			name:            "confirms off publish error destroys channel",
			confirm:         false,
			ch:              &fakePublisherChannel{publishErr: publishErr},
			wantErr:         publishErr,
			wantDestroy:     true,
			wantPubCalls:    1,
			wantConfirmCall: 0,
		},
		{
			name:    "confirms on broker ack keeps channel",
			confirm: true,
			ch: &fakePublisherChannel{
				waitFn: func(context.Context) (bool, error) { return true, nil },
			},
			wantErr:         nil,
			wantDestroy:     false,
			wantPubCalls:    0,
			wantConfirmCall: 1,
		},
		{
			name:    "confirms on broker nack or channel close returns ErrPublishNotConfirmed and destroys channel",
			confirm: true,
			ch: &fakePublisherChannel{
				waitFn: func(context.Context) (bool, error) { return false, nil },
			},
			wantErr:         ErrPublishNotConfirmed,
			wantDestroy:     true,
			wantPubCalls:    0,
			wantConfirmCall: 1,
		},
		{
			name:    "confirms on context deadline exceeded returns error and destroys channel",
			confirm: true,
			ch: &fakePublisherChannel{
				waitFn: func(context.Context) (bool, error) { return false, context.DeadlineExceeded },
			},
			wantErr:         context.DeadlineExceeded,
			wantDestroy:     true,
			wantPubCalls:    0,
			wantConfirmCall: 1,
		},
		{
			name:            "confirms on write error destroys channel",
			confirm:         true,
			ch:              &fakePublisherChannel{publishConfirmErr: publishErr},
			wantErr:         publishErr,
			wantDestroy:     true,
			wantPubCalls:    0,
			wantConfirmCall: 1,
		},
		{
			name:            "confirms on nil deferred confirmation destroys channel",
			confirm:         true,
			ch:              &fakePublisherChannel{waitFn: nil},
			wantErr:         ErrPublishNotConfirmed,
			wantDestroy:     true,
			wantPubCalls:    0,
			wantConfirmCall: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err, destroy := publishToChannel(context.Background(), tt.ch, "events", amqp.Publishing{Body: []byte("ok")}, tt.confirm)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDestroy, destroy)
			assert.Equal(t, tt.wantPubCalls, tt.ch.publishCalls)
			assert.Equal(t, tt.wantConfirmCall, tt.ch.publishConfirmCalls)
		})
	}
}
