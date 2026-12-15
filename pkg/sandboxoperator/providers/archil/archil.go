package archil

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/shellfs"
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindARCHIL, New)
}

var regions = map[string]string{
	"aws-us-east-1":   "https://control.green.us-east-1.aws.prod.archil.com",
	"aws-us-west-2":   "https://control.green.us-west-2.aws.prod.archil.com",
	"aws-eu-west-1":   "https://control.green.eu-west-1.aws.prod.archil.com",
	"gcp-us-central1": "https://control.blue.us-central1.gcp.prod.archil.com",
}

const (
	defaultRegion   = "aws-us-east-1"
	defaultWorkdir  = "/workspace"
	timeoutExitCode = 124
	maxExecTimeout  = 300 * time.Second
	maxIdleSeconds  = 24 * 3600
	pollInterval    = time.Second
	waitTimeout     = 5 * time.Minute
	cleanupTimeout  = 2 * time.Minute
	stdinChunk      = 1 << 20
)

type config struct {
	Region   string `json:"region"`
	Template string `json:"template"`
	Workdir  string `json:"workdir"`
}

type Provider struct {
	apiKey  string
	cfg     config
	baseURL string
	http    *http.Client
	ws      *websocket.Dialer
	l       *zerolog.Logger
}

func New(apiKey string, raw json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (sandboxoperator.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("archil: api key is required")
	}
	if !encryption.SHA1Allowed() {
		return nil, errors.New("archil: not available under GODEBUG=fips140=only because its exec channel is a websocket, whose handshake needs SHA-1")
	}
	cfg := config{Region: defaultRegion, Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("archil: config: %w", err)
		}
		if in.Region != "" {
			cfg.Region = in.Region
		}
		if in.Template != "" {
			cfg.Template = in.Template
		}
		if in.Workdir != "" {
			cfg.Workdir = in.Workdir
		}
	}
	baseURL, ok := regions[cfg.Region]
	if !ok {
		return nil, fmt.Errorf("archil: unknown region %q", cfg.Region)
	}
	return &Provider{apiKey: apiKey, cfg: cfg, baseURL: baseURL, http: sandboxoperator.NewHTTPClient(dialer, 10*time.Minute), ws: &websocket.Dialer{NetDialContext: dialer.DialContext, HandshakeTimeout: 45 * time.Second}, l: l}, nil
}

func (d *Provider) Workdir() string { return d.cfg.Workdir }

func (d *Provider) CloseIdleConnections() { d.http.CloseIdleConnections() }

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("archil: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

func (d *Provider) call(ctx context.Context, method, p string, q url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	u := d.baseURL + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.http.Do(req)
	if err != nil {
		return fmt.Errorf("archil: %s %s: %w", method, p, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &apiError{Status: res.StatusCode, Code: e.Code, Message: e.Error}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	var env struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   string          `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("archil: %s %s: %w", method, p, err)
	}
	if !env.Success {
		return &apiError{Status: res.StatusCode, Message: env.Error}
	}
	return json.Unmarshal(env.Data, out)
}

type sandbox struct {
	ID             string    `json:"sandbox_id"`
	Status         string    `json:"status"`
	IdleTTLSeconds int       `json:"idle_ttl_seconds"`
	LastActiveAt   time.Time `json:"last_active_at"`
	ExitReason     string    `json:"exit_reason"`
}

func inactive(status string) bool {
	return status == "stopped" || status == "exited" || status == "failed"
}

func (d *Provider) sbPath(id, suffix string) string {
	return "/api/sandboxes/" + url.PathEscape(id) + suffix
}

var wait = url.Values{"wait": {"true"}}

func (d *Provider) get(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	err := d.call(ctx, http.MethodGet, d.sbPath(id, ""), nil, nil, &sb)
	if isStatus(err, http.StatusNotFound) || sb.Status == "deleted" || sb.Status == "deleting" {
		return sandbox{}, sandboxoperator.ErrGone
	}
	return sb, err
}

func (d *Provider) poll(ctx context.Context, id string, step func(sb sandbox) (bool, error)) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		sb, err := d.get(ctx, id)
		if err != nil {
			return err
		}
		done, err := step(sb)
		if err != nil || done {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("archil: sandbox %s still %s after %s", id, sb.Status, waitTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (d *Provider) waitRunning(ctx context.Context, id string) error {
	return d.poll(ctx, id, func(sb sandbox) (bool, error) {
		switch sb.Status {
		case "running":
			return true, nil
		case "paused":
			if err := d.call(ctx, http.MethodPost, d.sbPath(id, "/resume"), wait, nil, nil); err != nil && !isStatus(err, http.StatusConflict) {
				return false, err
			}
		case "stopped", "exited", "failed":
			if err := d.call(ctx, http.MethodPost, d.sbPath(id, "/start"), wait, map[string]any{}, nil); err != nil && !isStatus(err, http.StatusConflict) {
				return false, err
			}
		}
		return false, nil
	})
}

func (d *Provider) stop(ctx context.Context, id string) error {
	err := d.call(ctx, http.MethodPost, d.sbPath(id, "/stop"), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return sandboxoperator.ErrGone
	}
	if err != nil && !isStatus(err, http.StatusConflict) {
		return err
	}
	return d.poll(ctx, id, func(sb sandbox) (bool, error) { return inactive(sb.Status), nil })
}

func (d *Provider) remove(ctx context.Context, id string) error {
	err := d.stop(ctx, id)
	if errors.Is(err, sandboxoperator.ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	err = d.call(ctx, http.MethodDelete, d.sbPath(id, ""), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	if isStatus(err, http.StatusConflict) {
		d.l.Info().Str("sandbox", id).Msg("archil sandbox has forks; left stopped instead of deleted")
		return nil
	}
	return err
}

func (d *Provider) cleanup(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := d.remove(ctx, id); err != nil {
		d.l.Warn().Err(err).Str("sandbox", id).Msg("archil sandbox left behind after a failed create")
	}
}

func network(e *sandboxoperator.Egress) map[string]any {
	egress := map[string]any{"default": "allow"}
	switch {
	case e.DenyAll():
		egress["default"] = "deny"
	case e.AllowAll():
	case e.Allow != nil:
		egress["default"], egress["allow"] = "deny", e.Allow
	default:
		egress["deny"] = e.Deny
	}
	return map[string]any{"egress": egress}
}

func (d *Provider) fork(ctx context.Context, src string) (sandbox, error) {
	var sb sandbox
	err := d.call(ctx, http.MethodPost, d.sbPath(src, "/fork"), wait, map[string]any{}, &sb)
	if isStatus(err, http.StatusNotFound) {
		return sandbox{}, sandboxoperator.ErrGone
	}
	return sb, err
}

func idleSeconds(ttl time.Duration) int {
	return min(max(int(ttl/time.Second), 1), maxIdleSeconds)
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	var sb sandbox
	var err error
	if opts.FromSnapshot != "" {
		if opts.Resources != nil {
			return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("archil", opts.Resources, errors.New("a fork keeps the size of its source; set resources on the sandbox you snapshot"))
		}
		if len(opts.Env) > 0 {
			return sandboxoperator.Instance{}, sandboxoperator.EnvError("archil", errors.New("a fork keeps the environment of its source, so a sandbox with a grant cannot be restored from a snapshot on this provider, create a new sandbox instead"))
		}
		sb, err = d.fork(ctx, opts.FromSnapshot)
	} else {
		ttl := max(idleSeconds(opts.IdleTTL), 60)
		body := map[string]any{"idle_ttl_seconds": ttl, "max_ttl_seconds": ttl}
		if id := opts.Metadata["hatchet.sandbox"]; id != "" {
			body["name"] = instanceName(id)
		}
		if image := firstNonEmpty(opts.Template, d.cfg.Template); image != "" {
			body["base_image"] = image
		}
		if r := opts.Resources; r != nil {
			if r.DiskMib > 0 {
				return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("archil", r, errors.New("disk size is not configurable"))
			}
			if r.Vcpu > 0 {
				body["vcpu_count"] = r.Vcpu
			}
			if r.MemoryMib > 0 {
				body["mem_size_mib"] = r.MemoryMib
			}
		}
		if opts.Egress != nil {
			body["network"] = network(opts.Egress)
		}
		if len(opts.Env) > 0 {
			body["env"] = opts.Env
		}
		err = d.call(ctx, http.MethodPost, "/api/sandboxes", wait, body, &sb)
		if err != nil && opts.Resources != nil {
			err = sandboxoperator.ResourcesError("archil", opts.Resources, err)
		}
	}
	if err != nil && opts.Egress != nil && (isStatus(err, http.StatusForbidden) || isStatus(err, http.StatusBadRequest)) {
		err = sandboxoperator.EgressError("archil", opts.Egress, err)
	}
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if err := d.waitRunning(ctx, sb.ID); err != nil {
		d.cleanup(sb.ID)
		return sandboxoperator.Instance{}, err
	}
	if opts.FromSnapshot != "" && opts.Egress != nil {
		if err := d.call(ctx, http.MethodPut, d.sbPath(sb.ID, "/network"), nil, network(opts.Egress), nil); err != nil {
			d.cleanup(sb.ID)
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("archil", opts.Egress, err)
		}
	}
	out, err := d.run(ctx, sb.ID, "mkdir -p -- "+shellfs.Quote(d.cfg.Workdir), nil, "/", time.Minute)
	if err != nil || out.ExitCode != 0 {
		d.cleanup(sb.ID)
		return sandboxoperator.Instance{}, fmt.Errorf("archil: prepare workdir: %v %s", err, out.Stderr)
	}
	return sandboxoperator.Instance{ID: sb.ID}, nil
}

func instanceName(sandboxID string) string {
	suffix := make([]byte, 3)
	_, _ = rand.Read(suffix)
	return strings.TrimRight(sandboxID[:min(len(sandboxID), 56)], "-") + "-" + hex.EncodeToString(suffix)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (d *Provider) Connect(ctx context.Context, id string, idleTTL time.Duration) (sandboxoperator.Instance, error) {
	sb, err := d.get(ctx, id)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if err := d.waitRunning(ctx, id); err != nil {
		return sandboxoperator.Instance{}, err
	}
	if want := idleSeconds(idleTTL); sb.IdleTTLSeconds != want {
		if err := d.call(ctx, http.MethodPost, d.sbPath(id, "/timeout"), nil, map[string]any{"idle_ttl_seconds": want}, nil); err != nil {
			return sandboxoperator.Instance{}, err
		}
	}
	return sandboxoperator.Instance{ID: id}, nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	return d.remove(ctx, inst.ID)
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	sb, err := d.fork(ctx, inst.ID)
	if err != nil {
		return "", err
	}
	if err := d.stop(ctx, sb.ID); err != nil {
		d.cleanup(sb.ID)
		return "", err
	}
	return sb.ID, nil
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	return d.remove(ctx, externalID)
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	var out struct {
		Sandboxes []sandbox `json:"sandboxes"`
	}
	if err := d.call(ctx, http.MethodGet, "/api/sandboxes", nil, nil, &out); err != nil {
		return nil, err
	}
	live := map[string]time.Time{}
	for _, sb := range out.Sandboxes {
		if sb.Status != "deleted" && sb.Status != "deleting" {
			live[sb.ID] = sb.LastActiveAt
		}
	}
	return live, nil
}

type exitEvent struct {
	Type       string `json:"type"`
	ProcessID  string `json:"process_id"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code"`
	ExitReason string `json:"exit_reason"`
	Error      string `json:"error"`
	Message    string `json:"message"`
}

func (d *Provider) dial(ctx context.Context, id string) (*websocket.Conn, error) {
	var conn struct {
		URL string `json:"url"`
	}
	if err := d.call(ctx, http.MethodPost, d.sbPath(id, "/connections"), nil, nil, &conn); err != nil {
		return nil, err
	}
	ws, _, err := d.ws.DialContext(ctx, conn.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("archil: process connection: %w", err)
	}
	return ws, nil
}

func (d *Provider) run(ctx context.Context, id, cmd string, stdin []byte, cwd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	if timeout <= 0 || timeout > maxExecTimeout {
		timeout = maxExecTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	ws, err := d.dial(ctx, id)
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	defer ws.Close()
	defer context.AfterFunc(ctx, func() { ws.Close() })()
	start := map[string]any{"type": "start", "command": cmd, "cwd": cwd, "env": map[string]string{}, "timeout_seconds": max(1, int(math.Ceil(timeout.Seconds())))}
	if err := ws.WriteJSON(start); err != nil {
		return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec: %w", err)
	}
	var stdout, stderr bytes.Buffer
	started := false
	for {
		kind, msg, err := ws.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return sandboxoperator.CommandOutput{}, ctx.Err()
			}
			return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec stream: %w", err)
		}
		if kind == websocket.BinaryMessage {
			if len(msg) < 9 {
				continue
			}
			if msg[0] == 1 {
				stdout.Write(msg[9:])
			} else {
				stderr.Write(msg[9:])
			}
			continue
		}
		var ev exitEvent
		if err := json.Unmarshal(msg, &ev); err != nil {
			return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec event: %w", err)
		}
		switch ev.Type {
		case "started":
			started = true
			for off := 0; off < len(stdin); off += stdinChunk {
				if err := ws.WriteMessage(websocket.BinaryMessage, stdin[off:min(off+stdinChunk, len(stdin))]); err != nil {
					return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec stdin: %w", err)
				}
			}
			if err := ws.WriteJSON(map[string]string{"type": "close_stdin"}); err != nil {
				return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec stdin: %w", err)
			}
		case "exit":
			out := sandboxoperator.CommandOutput{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: 1}
			switch {
			case ev.ExitCode != nil:
				out.ExitCode = *ev.ExitCode
			case strings.Contains(ev.Status+ev.ExitReason, "time"):
				out.ExitCode = timeoutExitCode
				out.Stderr += fmt.Sprintf("\ncommand timed out after %s", timeout)
			default:
				out.Stderr += "\nprocess " + firstNonEmpty(ev.ExitReason, ev.Status)
			}
			return out, nil
		case "error":
			return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec: %s: %s", ev.Error, ev.Message)
		default:
			if !started {
				return sandboxoperator.CommandOutput{}, fmt.Errorf("archil: exec: unexpected %q before start", ev.Type)
			}
		}
	}
}

func (d *Provider) Exec(ctx context.Context, inst sandboxoperator.Instance, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	return d.run(ctx, inst.ID, cmd, nil, d.cfg.Workdir, timeout)
}

func (d *Provider) abs(p string) string {
	return shellfs.Quote(strings.TrimRight(d.cfg.Workdir, "/") + "/" + strings.TrimPrefix(p, "./"))
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	out, err := d.run(ctx, inst.ID, fmt.Sprintf("head -c %d -- %s", maxBytes+1, d.abs(p)), nil, d.cfg.Workdir, time.Minute)
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		if strings.Contains(out.Stderr, "No such file") {
			return nil, sandboxoperator.ErrNotFound
		}
		return nil, fmt.Errorf("archil: read %s: %s", p, strings.TrimSpace(out.Stderr))
	}
	if int64(len(out.Stdout)) > maxBytes {
		return nil, fmt.Errorf("archil: %s is larger than %d bytes", p, maxBytes)
	}
	return []byte(out.Stdout), nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	target := d.abs(p)
	cmd := fmt.Sprintf("set -e; mkdir -p -- \"$(dirname -- %s)\"; t=$(mktemp); cat > \"$t\"; mv -f -- \"$t\" %s", target, target)
	out, err := d.run(ctx, inst.ID, cmd, data, d.cfg.Workdir, 5*time.Minute)
	if err != nil {
		return err
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("archil: write %s: %s", p, strings.TrimSpace(out.Stderr))
	}
	return nil
}

func (d *Provider) shell(inst sandboxoperator.Instance) shellfs.Exec {
	return func(ctx context.Context, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
		return d.Exec(ctx, inst, cmd, timeout)
	}
}

func (d *Provider) Stat(ctx context.Context, inst sandboxoperator.Instance, p string) (sandboxoperator.Entry, error) {
	return shellfs.Stat(ctx, d.shell(inst), d.cfg.Workdir, p)
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	return shellfs.List(ctx, d.shell(inst), d.cfg.Workdir, p, depth)
}
