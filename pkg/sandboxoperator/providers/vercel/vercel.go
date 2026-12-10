package vercel

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/shellfs"
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindVERCEL, New)
}

const (
	apiURL          = "https://api.vercel.com"
	defaultWorkdir  = "/vercel/sandbox"
	namePrefix      = "hatchet-"
	maxExecTimeout  = 5 * time.Hour
	timeoutExitCode = 124
	killedExitCode  = 137
	pollInterval    = time.Second
	waitTimeout     = 5 * time.Minute
)

type config struct {
	TeamID    string `json:"teamId"`
	ProjectID string `json:"projectId"`
	Template  string `json:"template"`
	Workdir   string `json:"workdir"`
}

type Provider struct {
	token string
	cfg   config
	http  *http.Client
	l     *zerolog.Logger
}

func New(apiKey string, raw json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (sandboxoperator.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("vercel: api key is required")
	}
	cfg := config{Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("vercel: config: %w", err)
		}
		cfg.TeamID, cfg.ProjectID, cfg.Template = in.TeamID, in.ProjectID, in.Template
		if in.Workdir != "" {
			cfg.Workdir = in.Workdir
		}
	}
	if cfg.TeamID == "" || cfg.ProjectID == "" {
		return nil, errors.New("vercel: teamId and projectId are required in the provider config")
	}
	return &Provider{token: apiKey, cfg: cfg, http: sandboxoperator.NewHTTPClient(dialer, 6*time.Hour), l: l}, nil
}

func (d *Provider) Workdir() string { return d.cfg.Workdir }

func (d *Provider) CloseIdleConnections() { d.http.CloseIdleConnections() }

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("vercel: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, codes ...int) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	for _, c := range codes {
		if ae.Status == c {
			return true
		}
	}
	return false
}

func gone(err error) bool { return isStatus(err, http.StatusNotFound, http.StatusGone) }

func (d *Provider) do(ctx context.Context, method, p string, q url.Values, body io.Reader, headers map[string]string) (*http.Response, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("teamId", d.cfg.TeamID)
	req, err := http.NewRequestWithContext(ctx, method, apiURL+p+"?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vercel: %s %s: %w", method, p, err)
	}
	if res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return nil, &apiError{Status: res.StatusCode, Message: msg}
	}
	return res, nil
}

func (d *Provider) call(ctx context.Context, method, p string, q url.Values, in, out any) error {
	var body io.Reader
	var headers map[string]string
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, headers = bytes.NewReader(b), map[string]string{"Content-Type": "application/json"}
	}
	res, err := d.do(ctx, method, p, q, body, headers)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

type session struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type sandbox struct {
	Name             string `json:"name"`
	Status           string `json:"status"`
	StatusUpdatedAt  int64  `json:"statusUpdatedAt"`
	CurrentSessionID string `json:"currentSessionId"`
	Timeout          int64  `json:"timeout"`
}

type sandboxResponse struct {
	Sandbox sandbox `json:"sandbox"`
	Session session `json:"session"`
}

func (d *Provider) sandboxPath(name string) string { return "/v2/sandboxes/" + url.PathEscape(name) }

func (d *Provider) sessionPath(id, suffix string) string {
	return "/v2/sandboxes/sessions/" + url.PathEscape(id) + suffix
}

func (d *Provider) projectQuery() url.Values { return url.Values{"projectId": {d.cfg.ProjectID}} }

func (d *Provider) waitRunning(ctx context.Context, s session) (string, error) {
	deadline := time.Now().Add(waitTimeout)
	for {
		switch s.Status {
		case "running":
			return s.ID, nil
		case "failed", "aborted", "stopped", "stopping", "snapshotting":
			return "", fmt.Errorf("vercel: session %s is %s", s.ID, s.Status)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("vercel: session %s still %s after %s", s.ID, s.Status, waitTimeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
		var out struct {
			Session session `json:"session"`
		}
		if err := d.call(ctx, http.MethodGet, d.sessionPath(s.ID, ""), nil, nil, &out); err != nil {
			return "", err
		}
		s = out.Session
	}
}

func (d *Provider) resume(ctx context.Context, name string) (sandboxResponse, error) {
	q := d.projectQuery()
	q.Set("resume", "true")
	var out sandboxResponse
	err := d.call(ctx, http.MethodGet, d.sandboxPath(name), q, nil, &out)
	if gone(err) {
		return sandboxResponse{}, sandboxoperator.ErrGone
	}
	if err != nil {
		return sandboxResponse{}, err
	}
	if _, err := d.waitRunning(ctx, out.Session); err != nil {
		return sandboxResponse{}, err
	}
	return out, nil
}

func (d *Provider) session(ctx context.Context, name string) (string, error) {
	out, err := d.resume(ctx, name)
	if err != nil {
		return "", err
	}
	return out.Session.ID, nil
}

func networkPolicy(e *sandboxoperator.Egress) (map[string]any, error) {
	switch {
	case e.DenyAll():
		return map[string]any{"mode": "deny-all"}, nil
	case e.AllowAll():
		return map[string]any{"mode": "allow-all"}, nil
	case e.Allow != nil:
		cidrs, domains := e.Split()
		return map[string]any{"allow": domains, "subnets": map[string]any{"allow": cidrs}}, nil
	default:
		cidrs, domains := e.Split()
		if len(domains) > 0 {
			return nil, errors.New("Vercel deny lists take IPs and CIDRs only")
		}
		return map[string]any{"allow": []string{"*"}, "subnets": map[string]any{"allow": []string{"0.0.0.0/0"}, "deny": cidrs}}, nil
	}
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	if len(opts.Env) > 0 {
		return sandboxoperator.Instance{}, sandboxoperator.EnvError("vercel", errors.New("environment variables at create are not supported on this provider yet"))
	}
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := namePrefix + hex.EncodeToString(suffix[:])
	body := map[string]any{
		"name":              name,
		"projectId":         d.cfg.ProjectID,
		"persistent":        true,
		"timeout":           max(opts.IdleTTL.Milliseconds(), 1000),
		"keepLastSnapshots": map[string]any{"count": 1, "deleteEvicted": false},
	}
	tags := map[string]string{}
	for k, v := range opts.Metadata {
		if strings.HasPrefix(k, "hatchet.") {
			tags[k] = v
		}
	}
	if len(tags) > 0 {
		body["tags"] = tags
	}
	if opts.FromSnapshot != "" {
		body["source"] = map[string]string{"type": "snapshot", "snapshotId": opts.FromSnapshot}
	} else if template := cmp.Or(opts.Template, d.cfg.Template); template != "" {
		body["image"] = template
	}
	if r := opts.Resources; r != nil {
		if r.MemoryMib > 0 || r.DiskMib > 0 {
			return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("vercel", r, errors.New("Vercel sizes sandboxes by vCPU only, with 2048 MB of memory per vCPU"))
		}
		body["resources"] = map[string]int{"vcpus": r.Vcpu}
	}
	if e := opts.Egress; e != nil {
		policy, err := networkPolicy(e)
		if err != nil {
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("vercel", e, err)
		}
		body["networkPolicy"] = policy
	}
	var out sandboxResponse
	if err := d.call(ctx, http.MethodPost, "/v4/sandboxes", nil, body, &out); err != nil {
		if opts.Resources != nil && isStatus(err, http.StatusBadRequest) {
			return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("vercel", opts.Resources, err)
		}
		if opts.Egress != nil && isStatus(err, http.StatusBadRequest) {
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("vercel", opts.Egress, err)
		}
		return sandboxoperator.Instance{}, fmt.Errorf("vercel: create sandbox: %w", err)
	}
	sid, err := d.waitRunning(ctx, out.Session)
	if err != nil {
		d.cleanup(name)
		return sandboxoperator.Instance{}, err
	}
	if out, err := d.exec(ctx, sid, "/", "mkdir -p "+shellfs.Quote(d.cfg.Workdir), time.Minute); err != nil || out.ExitCode != 0 {
		d.cleanup(name)
		if err == nil {
			err = errors.New(strings.TrimSpace(out.Stderr))
		}
		return sandboxoperator.Instance{}, fmt.Errorf("vercel: prepare workdir: %w", err)
	}
	return sandboxoperator.Instance{ID: name}, nil
}

func (d *Provider) cleanup(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d.Destroy(ctx, sandboxoperator.Instance{ID: name}); err != nil {
		d.l.Warn().Err(err).Str("sandbox", name).Msg("vercel sandbox left behind after a failed create")
	}
}

func (d *Provider) Connect(ctx context.Context, id string, idleTTL time.Duration) (sandboxoperator.Instance, error) {
	out, err := d.resume(ctx, id)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if want := max(idleTTL.Milliseconds(), 1000); out.Sandbox.Timeout != want {
		if err := d.call(ctx, http.MethodPatch, d.sandboxPath(id), d.projectQuery(), map[string]any{"timeout": want}, nil); err != nil {
			return sandboxoperator.Instance{}, err
		}
	}
	return sandboxoperator.Instance{ID: id}, nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	err := d.call(ctx, http.MethodDelete, d.sandboxPath(inst.ID), d.projectQuery(), nil, nil)
	if gone(err) {
		return nil
	}
	return err
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	sid, err := d.session(ctx, inst.ID)
	if err != nil {
		return "", err
	}
	var out struct {
		Snapshot struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"snapshot"`
	}
	if err := d.call(ctx, http.MethodPost, "/v3/sandboxes/sessions/"+url.PathEscape(sid)+"/snapshot", nil, map[string]any{"expiration": 0}, &out); err != nil {
		return "", err
	}
	if out.Snapshot.ID == "" || out.Snapshot.Status == "failed" {
		return "", fmt.Errorf("vercel: snapshot of %s failed", inst.ID)
	}
	return out.Snapshot.ID, nil
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	err := d.call(ctx, http.MethodDelete, "/v2/sandboxes/snapshots/"+url.PathEscape(externalID), nil, nil, nil)
	if gone(err) {
		return nil
	}
	return err
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	live := map[string]time.Time{}
	cursor := ""
	for {
		q := url.Values{"project": {d.cfg.ProjectID}, "sortBy": {"name"}, "namePrefix": {namePrefix}, "limit": {"50"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page struct {
			Sandboxes  []sandbox `json:"sandboxes"`
			Pagination struct {
				Next *string `json:"next"`
			} `json:"pagination"`
		}
		if err := d.call(ctx, http.MethodGet, "/v2/sandboxes", q, nil, &page); err != nil {
			return nil, err
		}
		for _, sb := range page.Sandboxes {
			live[sb.Name] = time.UnixMilli(sb.StatusUpdatedAt).UTC()
		}
		if page.Pagination.Next == nil || *page.Pagination.Next == "" {
			return live, nil
		}
		cursor = *page.Pagination.Next
	}
}

func (d *Provider) abs(p string) string {
	return path.Join(d.cfg.Workdir, p)
}

func (d *Provider) Exec(ctx context.Context, inst sandboxoperator.Instance, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	sid, err := d.session(ctx, inst.ID)
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	return d.exec(ctx, sid, d.cfg.Workdir, cmd, timeout)
}

func (d *Provider) exec(ctx context.Context, sid, cwd, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	if timeout <= 0 {
		timeout = maxExecTimeout
	}
	timeout = min(max(timeout, time.Second), maxExecTimeout)
	body, _ := json.Marshal(map[string]any{
		"command": "sh",
		"args":    []string{"-c", cmd},
		"cwd":     cwd,
		"wait":    true,
		"logs":    true,
		"timeout": timeout.Milliseconds(),
	})
	started := time.Now()
	res, err := d.do(ctx, http.MethodPost, d.sessionPath(sid, "/cmd"), nil, bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	defer res.Body.Close()
	var stdout, stderr strings.Builder
	var exit *int
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var line struct {
			Stream  string          `json:"stream"`
			Data    json.RawMessage `json:"data"`
			Command *struct {
				ExitCode *int `json:"exitCode"`
			} `json:"command"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			continue
		}
		var text string
		switch line.Stream {
		case "stdout":
			_ = json.Unmarshal(line.Data, &text)
			stdout.WriteString(text)
		case "stderr":
			_ = json.Unmarshal(line.Data, &text)
			stderr.WriteString(text)
		case "error":
			return sandboxoperator.CommandOutput{}, fmt.Errorf("vercel: exec stream error: %s", line.Data)
		}
		if line.Command != nil && line.Command.ExitCode != nil {
			exit = line.Command.ExitCode
		}
	}
	if err := sc.Err(); err != nil {
		return sandboxoperator.CommandOutput{}, fmt.Errorf("vercel: exec stream: %w", err)
	}
	if exit == nil {
		return sandboxoperator.CommandOutput{}, errors.New("vercel: exec stream ended without an exit code")
	}
	if *exit == killedExitCode && time.Since(started) >= timeout {
		return sandboxoperator.CommandOutput{Stdout: stdout.String(), Stderr: stderr.String() + fmt.Sprintf("\ncommand timed out after %s", timeout), ExitCode: timeoutExitCode}, nil
	}
	return sandboxoperator.CommandOutput{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: *exit}, nil
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	sid, err := d.session(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{"path": d.abs(p)})
	res, err := d.do(ctx, http.MethodPost, d.sessionPath(sid, "/fs/read"), nil, bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if isStatus(err, http.StatusNotFound) {
		return nil, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("vercel: %s is larger than %d bytes", p, maxBytes)
	}
	return b, nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	sid, err := d.session(ctx, inst.ID)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: path.Clean(p), Mode: 0o644, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	res, err := d.do(ctx, http.MethodPost, d.sessionPath(sid, "/fs/write"), nil, &buf, map[string]string{"Content-Type": "application/gzip", "x-cwd": d.cfg.Workdir})
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

func (d *Provider) runner(ctx context.Context, inst sandboxoperator.Instance) (shellfs.Exec, error) {
	sid, err := d.session(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
		return d.exec(ctx, sid, d.cfg.Workdir, cmd, timeout)
	}, nil
}

func (d *Provider) Stat(ctx context.Context, inst sandboxoperator.Instance, p string) (sandboxoperator.Entry, error) {
	run, err := d.runner(ctx, inst)
	if err != nil {
		return sandboxoperator.Entry{}, err
	}
	return shellfs.Stat(ctx, run, d.cfg.Workdir, p)
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	run, err := d.runner(ctx, inst)
	if err != nil {
		return nil, err
	}
	return shellfs.List(ctx, run, d.cfg.Workdir, p, depth)
}
