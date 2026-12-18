package handlers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

const defaultHTTPTimeout = 8 * time.Second

// UptimeWebhookName identifies the heartbeat on both the stream and the local cron.
const UptimeWebhookName = "shard-uptime-webhook"

// UptimeMonitorOutput reports whether the shard has a heartbeat URL and how it responded.
type UptimeMonitorOutput struct {
	Configured bool   `json:"configured"`
	StatusCode int    `json:"status_code,omitempty"`
	Duration   string `json:"duration,omitempty"`
}

// CheckUptime sends a heartbeat to the URL configured locally on the shard.
func CheckUptime(ctx context.Context, monitorURL string) (*UptimeMonitorOutput, error) {
	return checkUptimeMonitorURL(ctx, monitorURL, &http.Client{Timeout: defaultHTTPTimeout})
}

func checkUptimeMonitorURL(ctx context.Context, monitorURL string, client *http.Client) (*UptimeMonitorOutput, error) {
	if monitorURL == "" {
		return &UptimeMonitorOutput{Configured: false}, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, monitorURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create uptime webhook request: %w", err)
	}

	start := time.Now()

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("uptime webhook GET failed: %w", err)
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, resp.Body)

	elapsed := time.Since(start)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("uptime webhook returned non-2xx status: %d", resp.StatusCode)
	}

	return &UptimeMonitorOutput{
		Configured: true,
		StatusCode: resp.StatusCode,
		Duration:   elapsed.String(),
	}, nil
}
