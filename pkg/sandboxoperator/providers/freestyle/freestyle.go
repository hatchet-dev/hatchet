package freestyle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindFREESTYLE, New)
}

const (
	defaultAPIURL   = "https://api.freestyle.sh"
	defaultWorkdir  = "/workspace"
	managedLabel    = "hatchet.managed"
	timeoutExitCode = 124
	maxExecTimeout  = 300 * time.Second
	pollInterval    = time.Second
	waitTimeout     = 5 * time.Minute
)

type config struct {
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
		return nil, errors.New("freestyle: api key is required")
	}
	cfg := config{Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("freestyle: config: %w", err)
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

func (e *apiError) Error() string { return fmt.Sprintf("freestyle: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

func (d *Provider) do(ctx context.Context, method, p string, q url.Values, body io.Reader, contentType string) (*http.Response, error) {
	u := defaultAPIURL + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("freestyle: %s %s: %w", method, p, err)
	}
	if res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return nil, &apiError{Status: res.StatusCode, Message: msg}
	}
	return res, nil
}

func (d *Provider) call(ctx context.Context, method, p string, q url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}
	res, err := d.do(ctx, method, p, q, body, contentType)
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

type vm struct {
	ID                  string  `json:"id"`
	State               string  `json:"state"`
	IdleTimeoutSeconds  *int    `json:"idleTimeoutSeconds"`
	LastNetworkActivity *string `json:"lastNetworkActivity"`
}

func (d *Provider) vmPath(id, suffix string) string {
	return "/v5/vms/" + url.PathEscape(id) + suffix
}

func (d *Provider) get(ctx context.Context, id string) (vm, error) {
	var v vm
	err := d.call(ctx, http.MethodGet, d.vmPath(id, ""), nil, nil, &v)
	if isStatus(err, http.StatusNotFound) {
		return vm{}, sandboxoperator.ErrGone
	}
	return v, err
}

func (d *Provider) waitRunning(ctx context.Context, id string) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		v, err := d.get(ctx, id)
		if err != nil {
			return err
		}
		switch v.State {
		case "running":
			return nil
		case "paused", "stopped":
			if err := d.call(ctx, http.MethodPost, d.vmPath(id, "/start"), nil, nil, nil); err != nil && !isStatus(err, http.StatusConflict) {
				return err
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("freestyle: vm %s still %s after %s", id, v.State, waitTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func idleSeconds(ttl time.Duration) int {
	return max(int(ttl/time.Second), 1)
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	if len(opts.Env) > 0 {
		return sandboxoperator.Instance{}, sandboxoperator.EnvError("freestyle", errors.New("environment variables at create are not supported on this provider yet"))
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
	fw, err := firewall(opts.Egress)
	if err != nil {
		return sandboxoperator.Instance{}, sandboxoperator.EgressError("freestyle", opts.Egress, err)
	}
	body := map[string]any{"metadata": metadata, "idleTimeoutSeconds": idleSeconds(opts.IdleTTL), "firewall": fw}
	if template != "" {
		body["snapshotId"] = template
	}
	var v vm
	if err := d.call(ctx, http.MethodPost, "/v5/vms", nil, body, &v); err != nil {
		return sandboxoperator.Instance{}, err
	}
	if err := d.waitRunning(ctx, v.ID); err != nil {
		d.cleanup(v.ID)
		return sandboxoperator.Instance{}, err
	}
	if r := opts.Resources; r != nil {
		size := map[string]any{}
		if r.Vcpu > 0 {
			size["cpu"] = r.Vcpu
		}
		if r.MemoryMib > 0 {
			size["memory"] = r.MemoryMib
		}
		if r.DiskMib > 0 {
			size["storage"] = r.DiskMib
		}
		if err := d.call(ctx, http.MethodPost, d.vmPath(v.ID, "/resize"), nil, size, nil); err != nil {
			d.cleanup(v.ID)
			return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("freestyle", r, err)
		}
		if err := d.waitRunning(ctx, v.ID); err != nil {
			d.cleanup(v.ID)
			return sandboxoperator.Instance{}, err
		}
	}
	if err := d.call(ctx, http.MethodPost, d.vmPath(v.ID, "/fs/mkdir"), nil, map[string]string{"path": d.cfg.Workdir}, nil); err != nil && !isStatus(err, http.StatusConflict) {
		d.cleanup(v.ID)
		return sandboxoperator.Instance{}, fmt.Errorf("freestyle: prepare workdir: %w", err)
	}
	inst := sandboxoperator.Instance{ID: v.ID}
	out, err := d.Exec(ctx, inst, `[ -w . ] || sudo -n chown "$(id -u):$(id -g)" .`, time.Minute)
	if err != nil || out.ExitCode != 0 {
		d.cleanup(v.ID)
		return sandboxoperator.Instance{}, fmt.Errorf("freestyle: the workdir %s is not writable by the command user: %v %s", d.cfg.Workdir, err, strings.TrimSpace(out.Stderr))
	}
	return inst, nil
}

func allowRule(destination map[string]any) map[string]any {
	return map[string]any{"action": "allow", "source": map[string]any{}, "destination": destination}
}

func firewall(e *sandboxoperator.Egress) (map[string]any, error) {
	rules := []any{}
	switch {
	case e == nil || e.DenyAll():
	case e.AllowAll():
		rules = append(rules, allowRule(map[string]any{"public": true}))
	case e.Allow != nil:
		cidrs, domains := e.Split()
		if len(domains) > 0 {
			return nil, errors.New("Freestyle firewalls match IPs and CIDRs, not domains")
		}
		for _, c := range cidrs {
			rules = append(rules, allowRule(map[string]any{"cidr": c}))
		}
	default:
		return nil, errors.New("Freestyle firewalls only have allow rules, use an allow list or deny-all")
	}
	return map[string]any{"rules": rules}, nil
}

func (d *Provider) cleanup(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d.Destroy(ctx, sandboxoperator.Instance{ID: id}); err != nil {
		d.l.Warn().Err(err).Str("vm", id).Msg("freestyle vm left behind after a failed create")
	}
}

func (d *Provider) Connect(ctx context.Context, id string, idleTTL time.Duration) (sandboxoperator.Instance, error) {
	v, err := d.get(ctx, id)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if err := d.waitRunning(ctx, id); err != nil {
		return sandboxoperator.Instance{}, err
	}
	if want := idleSeconds(idleTTL); v.IdleTimeoutSeconds == nil || *v.IdleTimeoutSeconds != want {
		if err := d.call(ctx, http.MethodPatch, d.vmPath(id, ""), nil, map[string]any{"idleTimeoutSeconds": want}, nil); err != nil {
			return sandboxoperator.Instance{}, err
		}
	}
	return sandboxoperator.Instance{ID: id}, nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	err := d.call(ctx, http.MethodDelete, d.vmPath(inst.ID, ""), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	var out struct {
		SnapshotID string `json:"snapshotId"`
	}
	if err := d.call(ctx, http.MethodPost, d.vmPath(inst.ID, "/snapshot"), nil, map[string]any{}, &out); err != nil {
		return "", err
	}
	if out.SnapshotID == "" {
		return "", errors.New("freestyle: snapshot response has no snapshotId")
	}
	return out.SnapshotID, nil
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	err := d.call(ctx, http.MethodDelete, "/v5/snapshots/"+url.PathEscape(externalID), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	live := map[string]time.Time{}
	const limit = 100
	for offset := 0; ; offset += limit {
		var page struct {
			VMs []vm `json:"vms"`
		}
		q := url.Values{"metadata": {managedLabel + ":true"}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
		if err := d.call(ctx, http.MethodGet, "/v5/vms", q, nil, &page); err != nil {
			return nil, err
		}
		for _, v := range page.VMs {
			var t time.Time
			if v.LastNetworkActivity != nil {
				t, _ = time.Parse(time.RFC3339, *v.LastNetworkActivity)
			}
			live[v.ID] = t
		}
		if len(page.VMs) < limit {
			return live, nil
		}
	}
}

func (d *Provider) abs(p string) string {
	return path.Join(d.cfg.Workdir, p)
}

func (d *Provider) Exec(ctx context.Context, inst sandboxoperator.Instance, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	if timeout <= 0 || timeout > maxExecTimeout {
		timeout = maxExecTimeout
	}
	var out struct {
		StatusCode *int   `json:"statusCode"`
		Stdout     string `json:"stdout"`
		Stderr     string `json:"stderr"`
	}
	err := d.call(ctx, http.MethodPost, d.vmPath(inst.ID, "/exec-await"), nil, map[string]any{
		"command":   "cd " + shellQuote(d.cfg.Workdir) + " && " + cmd,
		"timeoutMs": timeout.Milliseconds(),
	}, &out)
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	if out.StatusCode == nil {
		return sandboxoperator.CommandOutput{Stdout: out.Stdout, Stderr: out.Stderr + fmt.Sprintf("\ncommand timed out after %s", timeout), ExitCode: timeoutExitCode}, nil
	}
	return sandboxoperator.CommandOutput{Stdout: out.Stdout, Stderr: out.Stderr, ExitCode: *out.StatusCode}, nil
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	res, err := d.do(ctx, http.MethodGet, d.vmPath(inst.ID, "/fs/read"), url.Values{"path": {d.abs(p)}}, nil, "")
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
		return nil, fmt.Errorf("freestyle: %s is larger than %d bytes", p, maxBytes)
	}
	return b, nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	res, err := d.do(ctx, http.MethodPut, d.vmPath(inst.ID, "/fs/write"), url.Values{"path": {d.abs(p)}}, bytes.NewReader(data), "application/octet-stream")
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

type statInfo struct {
	IsDirectory bool   `json:"isDirectory"`
	Modified    string `json:"modified"`
	Permissions string `json:"permissions"`
	Size        int64  `json:"size"`
}

func (d *Provider) rel(full string) string {
	if full == d.cfg.Workdir {
		return "."
	}
	return strings.TrimPrefix(full, d.cfg.Workdir+"/")
}

func (d *Provider) Stat(ctx context.Context, inst sandboxoperator.Instance, p string) (sandboxoperator.Entry, error) {
	full := d.abs(p)
	var info statInfo
	err := d.call(ctx, http.MethodGet, d.vmPath(inst.ID, "/fs/stat"), url.Values{"path": {full}}, nil, &info)
	if isStatus(err, http.StatusNotFound) {
		return sandboxoperator.Entry{}, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return sandboxoperator.Entry{}, err
	}
	e := sandboxoperator.Entry{Name: path.Base(full), Path: d.rel(full), Type: "file", Size: info.Size, Permissions: info.Permissions}
	if info.IsDirectory {
		e.Type = "dir"
	}
	if mode, err := strconv.ParseUint(strings.TrimPrefix(info.Permissions, "0"), 8, 32); err == nil {
		e.Mode = uint32(mode)
	}
	if t, err := time.Parse(time.RFC3339, info.Modified); err == nil {
		e.ModifiedTime = &t
	}
	return e, nil
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	if depth < 1 {
		depth = 1
	}
	return d.walk(ctx, inst, d.abs(p), depth)
}

func (d *Provider) walk(ctx context.Context, inst sandboxoperator.Instance, dir string, depth int) ([]sandboxoperator.Entry, error) {
	var out struct {
		Entries []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"entries"`
	}
	err := d.call(ctx, http.MethodGet, d.vmPath(inst.ID, "/fs/dir"), url.Values{"path": {dir}}, nil, &out)
	if isStatus(err, http.StatusNotFound) {
		return nil, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	entries := make([]sandboxoperator.Entry, 0, len(out.Entries))
	for _, f := range out.Entries {
		full := path.Join(dir, f.Name)
		e := sandboxoperator.Entry{Name: f.Name, Path: d.rel(full), Type: "file"}
		if f.Kind == "directory" {
			e.Type = "dir"
		}
		entries = append(entries, e)
		if e.Type == "dir" && depth > 1 {
			children, err := d.walk(ctx, inst, full, depth-1)
			if err != nil {
				return nil, err
			}
			entries = append(entries, children...)
		}
	}
	return entries, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
