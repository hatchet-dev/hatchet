package e2b

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/shellfs"
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindE2B, New)
}

const (
	defaultAPIURL   = "https://api.e2b.app"
	defaultDomain   = "e2b.app"
	defaultTemplate = "base"
	defaultWorkdir  = "/home/user"
	envdPort        = "49983"
	managedLabel    = "hatchet.managed"
	maxExecTimeout  = 300 * time.Second
)

type config struct {
	APIURL   string `json:"apiUrl"`
	Template string `json:"template"`
	Workdir  string `json:"workdir"`
}

type Provider struct {
	apiKey string
	cfg    config
	http   *http.Client
	l      *zerolog.Logger
}

func New(apiKey string, raw json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (sandboxoperator.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("e2b: api key is required")
	}
	cfg := config{APIURL: defaultAPIURL, Template: defaultTemplate, Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("e2b: config: %w", err)
		}
		if in.APIURL != "" {
			if err := safeclient.ValidateEndpoint(in.APIURL); err != nil {
				return nil, fmt.Errorf("e2b: apiUrl: %w", err)
			}
			cfg.APIURL = strings.TrimRight(in.APIURL, "/")
		}
		if in.Template != "" {
			cfg.Template = in.Template
		}
		if in.Workdir != "" {
			cfg.Workdir = in.Workdir
		}
	}
	return &Provider{apiKey: apiKey, cfg: cfg, http: sandboxoperator.NewHTTPClient(dialer, 10*time.Minute), l: l}, nil
}

func (d *Provider) Workdir() string { return d.cfg.Workdir }

func (d *Provider) CloseIdleConnections() { d.http.CloseIdleConnections() }

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("e2b: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

func (d *Provider) send(req *http.Request) (*http.Response, error) {
	res, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s %s: %w", req.Method, req.URL.Path, err)
	}
	if res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Message
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return nil, &apiError{Status: res.StatusCode, Message: msg}
	}
	return res, nil
}

func (d *Provider) api(ctx context.Context, method, p string, q url.Values, in, out any) (http.Header, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	u := d.cfg.APIURL + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", d.apiKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.send(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if out != nil && len(data) > 0 {
		return res.Header, json.Unmarshal(data, out)
	}
	return res.Header, nil
}

type sandbox struct {
	SandboxID       string  `json:"sandboxID"`
	EnvdAccessToken string  `json:"envdAccessToken"`
	Domain          *string `json:"domain"`
}

func (s sandbox) instance() sandboxoperator.Instance {
	domain := defaultDomain
	if s.Domain != nil && *s.Domain != "" {
		domain = *s.Domain
	}
	return sandboxoperator.Instance{ID: s.SandboxID, Token: s.EnvdAccessToken, Domain: domain}
}

func (d *Provider) idleSeconds(ttl time.Duration) int {
	return max(int(ttl/time.Second), 1)
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	if opts.Resources != nil {
		return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("e2b", opts.Resources, errors.New("sandbox size is fixed by the template; build a template with cpuCount and memoryMB and set it as the sandbox template"))
	}
	template := opts.FromSnapshot
	if template == "" {
		template = opts.Template
	}
	if template == "" {
		template = d.cfg.Template
	}
	metadata := map[string]string{managedLabel: "true"}
	maps.Copy(metadata, opts.Metadata)
	var sb sandbox
	body := map[string]any{"templateID": template, "timeout": d.idleSeconds(opts.IdleTTL), "autoPause": true, "metadata": metadata}
	if len(opts.Env) > 0 {
		body["envVars"] = opts.Env
	}
	if e := opts.Egress; e != nil {
		switch {
		case e.DenyAll():
			body["allow_internet_access"] = false
		case e.AllowAll():
		case e.Allow != nil:
			body["network"] = map[string]any{"denyOut": []string{"0.0.0.0/0"}, "allowOut": e.Allow}
		default:
			if _, domains := e.Split(); len(domains) > 0 {
				return sandboxoperator.Instance{}, sandboxoperator.EgressError("e2b", e, errors.New("E2B deny lists take IPs and CIDRs only"))
			}
			body["network"] = map[string]any{"denyOut": e.Deny}
		}
	}
	if _, err := d.api(ctx, http.MethodPost, "/v2/sandboxes", nil, body, &sb); err != nil {
		if opts.Egress != nil && isStatus(err, http.StatusBadRequest) {
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("e2b", opts.Egress, err)
		}
		return sandboxoperator.Instance{}, err
	}
	inst := sb.instance()
	if d.cfg.Workdir != defaultWorkdir {
		if out, err := d.exec(ctx, inst, "mkdir -p -- "+shellfs.Quote(d.cfg.Workdir), "/", time.Minute); err != nil || out.ExitCode != 0 {
			d.cleanup(inst)
			return sandboxoperator.Instance{}, fmt.Errorf("e2b: prepare workdir: %v %s", err, out.Stderr)
		}
	}
	return inst, nil
}

func (d *Provider) cleanup(inst sandboxoperator.Instance) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d.Destroy(ctx, inst); err != nil {
		d.l.Warn().Err(err).Str("sandbox", inst.ID).Msg("e2b sandbox left behind after a failed create")
	}
}

func (d *Provider) Connect(ctx context.Context, id string, idleTTL time.Duration) (sandboxoperator.Instance, error) {
	var sb sandbox
	_, err := d.api(ctx, http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect", nil, map[string]any{"timeout": d.idleSeconds(idleTTL)}, &sb)
	if isStatus(err, http.StatusNotFound) {
		return sandboxoperator.Instance{}, sandboxoperator.ErrGone
	}
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	return sb.instance(), nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	_, err := d.api(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(inst.ID), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	var out struct {
		SnapshotID string `json:"snapshotID"`
	}
	if _, err := d.api(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(inst.ID)+"/snapshots", nil, map[string]any{"memory": false}, &out); err != nil {
		return "", err
	}
	if out.SnapshotID == "" {
		return "", errors.New("e2b: snapshot response has no snapshotID")
	}
	return out.SnapshotID, nil
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	_, err := d.api(ctx, http.MethodDelete, "/templates/"+url.PathEscape(externalID), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	live := map[string]time.Time{}
	q := url.Values{"metadata": {managedLabel + "=true"}, "state": {"running,paused"}, "limit": {"100"}}
	for {
		var page []struct {
			SandboxID string    `json:"sandboxID"`
			StartedAt time.Time `json:"startedAt"`
		}
		h, err := d.api(ctx, http.MethodGet, "/v2/sandboxes", q, nil, &page)
		if err != nil {
			return nil, err
		}
		for _, s := range page {
			live[s.SandboxID] = s.StartedAt
		}
		next := h.Get("X-Next-Token")
		if next == "" || len(page) == 0 {
			return live, nil
		}
		q.Set("nextToken", next)
	}
}

func (d *Provider) envd(ctx context.Context, inst sandboxoperator.Instance, method, p string, q url.Values, body io.Reader, contentType string) (*http.Response, error) {
	u := "https://sandbox." + inst.Domain + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("E2b-Sandbox-Id", inst.ID)
	req.Header.Set("E2b-Sandbox-Port", envdPort)
	req.Header.Set("X-Access-Token", inst.Token)
	req.Header.Set("Connect-Protocol-Version", "1")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return d.send(req)
}

func frame(payload []byte) ([]byte, error) {
	n := len(payload)
	if n > math.MaxUint32 {
		return nil, errors.New("e2b: request too large for a connect frame")
	}
	out := make([]byte, 5+n)
	binary.BigEndian.PutUint32(out[1:5], uint32(n))
	copy(out[5:], payload)
	return out, nil
}

type processEvent struct {
	Event struct {
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode *int    `json:"exitCode"`
			Status   string  `json:"status"`
			Error    *string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

func (d *Provider) Exec(ctx context.Context, inst sandboxoperator.Instance, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	return d.exec(ctx, inst, cmd, d.cfg.Workdir, timeout)
}

func (d *Provider) exec(ctx context.Context, inst sandboxoperator.Instance, cmd, cwd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	if timeout <= 0 || timeout > maxExecTimeout {
		timeout = maxExecTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	secs := strconv.FormatFloat(math.Max(timeout.Seconds(), 0.001), 'f', -1, 64)
	start, _ := json.Marshal(map[string]any{"process": map[string]any{"cmd": "timeout", "args": []string{secs, "/bin/sh", "-c", cmd}, "cwd": cwd}})
	body, err := frame(start)
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	res, err := d.envd(ctx, inst, http.MethodPost, "/process.Process/Start", nil, bytes.NewReader(body), "application/connect+json")
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	defer res.Body.Close()
	var stdout, stderr bytes.Buffer
	exit := -1
	for {
		var head [5]byte
		if _, err := io.ReadFull(res.Body, head[:]); err != nil {
			if err == io.EOF && exit >= 0 {
				break
			}
			return sandboxoperator.CommandOutput{}, fmt.Errorf("e2b: exec stream: %w", err)
		}
		payload := make([]byte, binary.BigEndian.Uint32(head[1:5]))
		if _, err := io.ReadFull(res.Body, payload); err != nil {
			return sandboxoperator.CommandOutput{}, fmt.Errorf("e2b: exec stream: %w", err)
		}
		if head[0]&2 != 0 {
			var end struct {
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(payload, &end)
			if end.Error != nil {
				return sandboxoperator.CommandOutput{}, fmt.Errorf("e2b: exec: %s: %s", end.Error.Code, end.Error.Message)
			}
			break
		}
		var ev processEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			return sandboxoperator.CommandOutput{}, fmt.Errorf("e2b: exec event: %w", err)
		}
		if ev.Event.Data != nil {
			stdout.Write(ev.Event.Data.Stdout)
			stderr.Write(ev.Event.Data.Stderr)
		}
		if ev.Event.End != nil {
			exit = 0
			if ev.Event.End.ExitCode != nil {
				exit = *ev.Event.End.ExitCode
			}
			if ev.Event.End.ExitCode == nil && ev.Event.End.Error != nil && *ev.Event.End.Error != "" {
				stderr.WriteString("\n" + *ev.Event.End.Error)
				exit = 1
			}
		}
	}
	if exit < 0 {
		return sandboxoperator.CommandOutput{}, errors.New("e2b: exec stream ended without an exit event")
	}
	if exit == 124 {
		fmt.Fprintf(&stderr, "\ncommand timed out after %s", timeout)
	}
	return sandboxoperator.CommandOutput{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exit}, nil
}

func (d *Provider) abs(p string) string {
	return path.Join(d.cfg.Workdir, p)
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	res, err := d.envd(ctx, inst, http.MethodGet, "/files", url.Values{"path": {d.abs(p)}}, nil, "")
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
		return nil, fmt.Errorf("e2b: %s is larger than %d bytes", p, maxBytes)
	}
	return b, nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	res, err := d.envd(ctx, inst, http.MethodPost, "/files", url.Values{"path": {d.abs(p)}}, bytes.NewReader(data), "application/octet-stream")
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

func (d *Provider) run(inst sandboxoperator.Instance) shellfs.Exec {
	return func(ctx context.Context, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
		return d.Exec(ctx, inst, cmd, timeout)
	}
}

func (d *Provider) Stat(ctx context.Context, inst sandboxoperator.Instance, p string) (sandboxoperator.Entry, error) {
	return shellfs.Stat(ctx, d.run(inst), d.cfg.Workdir, p)
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	return shellfs.List(ctx, d.run(inst), d.cfg.Workdir, p, depth)
}
