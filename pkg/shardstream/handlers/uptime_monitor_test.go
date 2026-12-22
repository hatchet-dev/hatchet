package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheckUptimeMonitorURL_EmptyURLNoOps(t *testing.T) {
	t.Parallel()

	output, err := checkUptimeMonitorURL(context.Background(), "", &http.Client{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if output.Configured {
		t.Fatalf("expected configured=false, got true")
	}
}

func TestCheckUptimeMonitorURL_SuccessOn2xx(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", r.Method)
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	output, err := checkUptimeMonitorURL(context.Background(), server.URL, server.Client())
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if !output.Configured {
		t.Fatalf("expected configured=true")
	}

	if output.StatusCode != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, output.StatusCode)
	}

	if output.Duration == "" {
		t.Fatalf("expected duration to be set")
	}
}

func TestCheckUptimeMonitorURL_FailsOnNon2xx(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	_, err := checkUptimeMonitorURL(context.Background(), server.URL, server.Client())
	if err == nil {
		t.Fatalf("expected error for non-2xx response")
	}
}

func TestCheckUptimeMonitorURL_FailsOnCanceledContext(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := &http.Client{Timeout: defaultHTTPTimeout}

	_, err := checkUptimeMonitorURL(ctx, server.URL, client)
	if err == nil {
		t.Fatalf("expected error for canceled context")
	}
}

func TestCheckUptimeMonitorURL_FailsOnRequestTimeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx := context.Background()
	client := &http.Client{Timeout: 50 * time.Millisecond}

	_, err := checkUptimeMonitorURL(ctx, server.URL, client)
	if err == nil {
		t.Fatalf("expected error for request timeout")
	}
}
