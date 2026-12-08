package shardstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCallRoundTrip(t *testing.T) {
	accepted := make(chan *Caller, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		caller, err := Accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		accepted <- caller
		<-caller.Done()
	}))
	t.Cleanup(server.Close)

	done := make(chan error, 1)
	go func() {
		done <- Dial(context.Background(), server.URL, "secret", func(_ context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
			if function != "create-shard-tenant" {
				t.Errorf("function = %s", function)
			}
			var body map[string]string
			if err := json.Unmarshal(payload, &body); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]string{"echo": body["name"]})
		}, nil)
	}()

	var caller *Caller
	select {
	case caller = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not connect")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := caller.Call(ctx, "create-shard-tenant", json.RawMessage(`{"name":"acme"}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"echo":"acme"}`, string(got))
	server.CloseClientConnections()
}
