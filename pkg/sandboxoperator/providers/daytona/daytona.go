package daytona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/daytonaio/daytona/libs/sdk-go/pkg/daytona"
	dterrors "github.com/daytonaio/daytona/libs/sdk-go/pkg/errors"
	"github.com/daytonaio/daytona/libs/sdk-go/pkg/options"
	"github.com/daytonaio/daytona/libs/sdk-go/pkg/types"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindDAYTONA, New)
}

const (
	defaultWorkdir  = "/home/daytona"
	managedLabel    = "hatchet.managed"
	stderrMarker    = "__HATCHET_STDERR_7f3a__"
	timeoutExitCode = 124
	pollInterval    = time.Second
	waitTimeout     = 5 * time.Minute
	snapshotTimeout = 10 * time.Minute
	toolboxTimeout  = time.Minute
)

type config struct {
	Template string `json:"template"`
	Workdir  string `json:"workdir"`
}

type Provider struct {
	client *daytona.Client
	http   *http.Client
	cfg    config
	l      *zerolog.Logger
	mu     sync.Mutex
	cache  map[string]*daytona.Sandbox
}

func New(apiKey string, raw json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (sandboxoperator.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("daytona: api key is required")
	}
	cfg := config{Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("daytona: config: %w", err)
		}
		if in.Template != "" {
			cfg.Template = in.Template
		}
		if in.Workdir != "" {
			cfg.Workdir = in.Workdir
		}
	}
	client, err := daytona.NewClientWithConfig(&types.DaytonaConfig{APIKey: apiKey})
	if err != nil {
		return nil, fmt.Errorf("daytona: %w", err)
	}
	return &Provider{client: client, http: sandboxoperator.NewHTTPClient(dialer, toolboxTimeout), cfg: cfg, l: l, cache: map[string]*daytona.Sandbox{}}, nil
}

func (d *Provider) Workdir() string { return d.cfg.Workdir }

func (d *Provider) CloseIdleConnections() { d.http.CloseIdleConnections() }

func isNotFound(err error) bool {
	var nf *dterrors.DaytonaNotFoundError
	return errors.As(err, &nf)
}

func (d *Provider) handle(ctx context.Context, id string) (*daytona.Sandbox, error) {
	d.mu.Lock()
	sb, ok := d.cache[id]
	d.mu.Unlock()
	if ok {
		return sb, nil
	}
	sb, err := d.client.Get(ctx, id)
	if isNotFound(err) {
		return nil, sandboxoperator.ErrGone
	}
	if err != nil {
		return nil, err
	}
	d.remember(sb)
	return sb, nil
}

// remember must see every new handle before its first toolbox call and before it is shared. The
// SDK has no option for the toolbox HTTP client, so the one using the configured dialer is set here.
func (d *Provider) remember(sb *daytona.Sandbox) {
	sb.ToolboxClient.GetConfig().HTTPClient = d.http
	d.mu.Lock()
	d.cache[sb.ID] = sb
	d.mu.Unlock()
}

func (d *Provider) forget(id string) {
	d.mu.Lock()
	delete(d.cache, id)
	d.mu.Unlock()
}

var settledStates = []daytona.SandboxState{
	daytona.SandboxStateStarted, daytona.SandboxStateStopped, daytona.SandboxStateArchived, daytona.SandboxState("paused"),
	daytona.SandboxStateDestroyed, daytona.SandboxStateDestroying, daytona.SandboxStateError, daytona.SandboxStateBuildFailed,
}

func transitional(state daytona.SandboxState) bool {
	return !slices.Contains(settledStates, state)
}

func (d *Provider) settle(ctx context.Context, sb *daytona.Sandbox) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		if err := sb.RefreshData(ctx); err != nil {
			if isNotFound(err) {
				return sandboxoperator.ErrGone
			}
			return err
		}
		if !transitional(sb.State) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daytona: sandbox %s still %s after %s", sb.ID, sb.State, waitTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Provider) ensureStarted(ctx context.Context, sb *daytona.Sandbox) error {
	if err := d.settle(ctx, sb); err != nil {
		return err
	}
	switch {
	case sb.State == daytona.SandboxStateStarted:
		return nil
	case slices.Contains([]daytona.SandboxState{daytona.SandboxStateStopped, daytona.SandboxStateArchived, daytona.SandboxState("paused")}, sb.State):
		if err := sb.StartWithTimeout(ctx, waitTimeout); err != nil {
			return err
		}
		return sb.RefreshData(ctx)
	case sb.State == daytona.SandboxStateDestroyed || sb.State == daytona.SandboxStateDestroying:
		return sandboxoperator.ErrGone
	case sb.State == daytona.SandboxStateError || sb.State == daytona.SandboxStateBuildFailed:
		reason := ""
		if sb.ErrorReason != nil {
			reason = *sb.ErrorReason
		}
		return fmt.Errorf("daytona: sandbox %s is in state %s: %s", sb.ID, sb.State, reason)
	}
	return fmt.Errorf("daytona: sandbox %s is in state %s", sb.ID, sb.State)
}

func idleMinutes(ttl time.Duration) int {
	return max(int((ttl+time.Minute-1)/time.Minute), 1)
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	template := opts.FromSnapshot
	if template == "" {
		template = opts.Template
	}
	if template == "" {
		template = d.cfg.Template
	}
	labels := map[string]string{managedLabel: "true"}
	maps.Copy(labels, opts.Metadata)
	autoStop, autoDelete := idleMinutes(opts.IdleTTL), -1
	base := types.SandboxBaseParams{Labels: labels, AutoStopInterval: &autoStop, AutoDeleteInterval: &autoDelete, EnvVars: opts.Env}
	if e := opts.Egress; e != nil {
		switch {
		case e.DenyAll():
			base.NetworkBlockAll = true
		case e.AllowAll():
		case e.Allow != nil:
			cidrs, domains := e.Split()
			if len(cidrs) > 0 && len(domains) > 0 {
				return sandboxoperator.Instance{}, sandboxoperator.EgressError("daytona", e, errors.New("Daytona takes either CIDRs or domains in one allow list, not both"))
			}
			if len(cidrs) > 0 {
				s := strings.Join(cidrs, ",")
				base.NetworkAllowList = &s
			}
			if len(domains) > 0 {
				s := strings.Join(domains, ",")
				base.DomainAllowList = &s
			}
		default:
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("daytona", e, errors.New("Daytona has no deny list, use an allow list or deny-all"))
		}
	}
	sb, err := d.client.Create(ctx, types.SnapshotParams{Snapshot: template, SandboxBaseParams: base}, options.WithTimeout(waitTimeout))
	if err != nil {
		if opts.Egress != nil {
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("daytona", opts.Egress, err)
		}
		return sandboxoperator.Instance{}, fmt.Errorf("daytona: create sandbox: %w", err)
	}
	d.remember(sb)
	fail := func(step string, err error) (sandboxoperator.Instance, error) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if derr := d.Destroy(cleanupCtx, sandboxoperator.Instance{ID: sb.ID}); derr != nil {
			d.l.Warn().Err(derr).Str("sandbox", sb.ID).Msg("daytona sandbox left behind after a failed create")
		}
		if step == "" {
			return sandboxoperator.Instance{}, err
		}
		return sandboxoperator.Instance{}, fmt.Errorf("daytona: %s: %w", step, err)
	}
	if r := opts.Resources; r != nil {
		size := &types.Resources{CPU: r.Vcpu, Memory: sandboxoperator.CeilGiB(r.MemoryMib), Disk: sandboxoperator.CeilGiB(r.DiskMib)}
		if err := sb.ResizeWithTimeout(ctx, size, waitTimeout); err != nil {
			var notFound *dterrors.DaytonaNotFoundError
			if errors.As(err, &notFound) {
				err = errors.New("resizing is not enabled for this Daytona organization; ask support@daytona.io to enable it, or use a snapshot built with the size you need")
			}
			return fail("", sandboxoperator.ResourcesError("daytona", r, err))
		}
	}
	if err := sb.FileSystem.CreateFolder(ctx, d.cfg.Workdir); err != nil {
		return fail("prepare workdir", err)
	}
	return sandboxoperator.Instance{ID: sb.ID}, nil
}

func (d *Provider) Connect(ctx context.Context, id string, _ time.Duration) (sandboxoperator.Instance, error) {
	sb, err := d.handle(ctx, id)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if err := d.ensureStarted(ctx, sb); err != nil {
		return sandboxoperator.Instance{}, err
	}
	return sandboxoperator.Instance{ID: sb.ID}, nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	defer d.forget(inst.ID)
	sb, err := d.handle(ctx, inst.ID)
	if errors.Is(err, sandboxoperator.ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := sb.Delete(ctx); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return "", err
	}
	if err := d.settle(ctx, sb); err != nil {
		return "", err
	}
	if sb.State == daytona.SandboxStateStarted {
		if err := sb.StopWithTimeout(ctx, snapshotTimeout, false); err != nil {
			return "", err
		}
	} else if sb.State != daytona.SandboxStateStopped {
		if err := sb.WaitForStop(ctx, snapshotTimeout); err != nil {
			return "", err
		}
	}
	name := fmt.Sprintf("hatchet-%s-%d", strings.ToLower(inst.ID), time.Now().UnixNano())
	if err := sb.ExperimentalCreateSnapshotWithTimeout(ctx, name, snapshotTimeout); err != nil {
		return "", err
	}
	deadline := time.Now().Add(snapshotTimeout)
	for {
		snap, err := d.client.Snapshot.Get(ctx, name)
		if err != nil && !isNotFound(err) {
			return "", err
		}
		if snap != nil {
			switch snap.State {
			case "active":
				return snap.ID, nil
			case "error", "build_failed":
				reason := ""
				if snap.ErrorReason != nil {
					reason = *snap.ErrorReason
				}
				return "", fmt.Errorf("daytona: snapshot %s failed: %s", name, reason)
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("daytona: snapshot %s not active after %s", name, snapshotTimeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	snap, err := d.client.Snapshot.Get(ctx, externalID)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := d.client.Snapshot.Delete(ctx, snap); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	live := map[string]time.Time{}
	for sb, err := range d.client.ListSeq(ctx, &daytona.ListSandboxesQuery{Labels: map[string]string{managedLabel: "true"}}) {
		if err != nil {
			return nil, err
		}
		if sb.State == daytona.SandboxStateDestroyed || sb.State == daytona.SandboxStateDestroying {
			continue
		}
		var t time.Time
		if sb.LastActivityAt != nil {
			t, _ = time.Parse(time.RFC3339, *sb.LastActivityAt)
		}
		live[sb.ID] = t
	}
	return live, nil
}

func (d *Provider) abs(p string) string {
	return path.Join(d.cfg.Workdir, p)
}

func (d *Provider) Exec(ctx context.Context, inst sandboxoperator.Instance, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	if timeout < time.Second {
		timeout = time.Second
	}
	script := `f=$(mktemp); sh -c ` + shellQuote(cmd) + ` 2>"$f"; c=$?; printf '\n` + stderrMarker + `'; cat "$f"; rm -f "$f"; exit $c`
	res, err := sb.Process.ExecuteCommand(ctx, "sh -c "+shellQuote(script), options.WithCwd(d.cfg.Workdir), options.WithExecuteTimeout(timeout))
	var timedOut *dterrors.DaytonaTimeoutError
	var apiErr *dterrors.DaytonaError
	if errors.As(err, &timedOut) || (errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusRequestTimeout) {
		return sandboxoperator.CommandOutput{ExitCode: timeoutExitCode, Stderr: fmt.Sprintf("command timed out after %s", timeout)}, nil
	}
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	stdout, stderr, found := strings.Cut(res.Result, "\n"+stderrMarker)
	if !found {
		return sandboxoperator.CommandOutput{Stdout: res.Result, ExitCode: res.ExitCode}, nil
	}
	return sandboxoperator.CommandOutput{Stdout: stdout, Stderr: stderr, ExitCode: res.ExitCode}, nil
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	b, err := sb.FileSystem.DownloadFile(ctx, d.abs(p), nil)
	if isNotFound(err) {
		return nil, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("daytona: %s is larger than %d bytes", p, maxBytes)
	}
	return b, nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return err
	}
	return sb.FileSystem.UploadFile(ctx, data, d.abs(p))
}

func (d *Provider) toEntry(f *types.FileInfo, full string) sandboxoperator.Entry {
	rel := full
	if full == d.cfg.Workdir {
		rel = "."
	} else if strings.HasPrefix(full, d.cfg.Workdir+"/") {
		rel = strings.TrimPrefix(full, d.cfg.Workdir+"/")
	}
	e := sandboxoperator.Entry{Name: f.Name, Path: rel, Type: "file", Size: f.Size, Permissions: f.Mode}
	if e.Name == "" {
		e.Name = path.Base(full)
	}
	if f.IsDirectory {
		e.Type = "dir"
	}
	if !f.ModifiedTime.IsZero() {
		t := f.ModifiedTime
		e.ModifiedTime = &t
	}
	return e
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	if depth < 1 {
		depth = 1
	}
	return d.walk(ctx, sb, d.abs(p), depth)
}

func (d *Provider) walk(ctx context.Context, sb *daytona.Sandbox, dir string, depth int) ([]sandboxoperator.Entry, error) {
	files, err := sb.FileSystem.ListFiles(ctx, dir)
	if isNotFound(err) {
		return nil, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	entries := make([]sandboxoperator.Entry, 0, len(files))
	for _, f := range files {
		full := path.Join(dir, f.Name)
		entries = append(entries, d.toEntry(f, full))
		if f.IsDirectory && depth > 1 {
			children, err := d.walk(ctx, sb, full, depth-1)
			if err != nil {
				return nil, err
			}
			entries = append(entries, children...)
		}
	}
	return entries, nil
}

func (d *Provider) Stat(ctx context.Context, inst sandboxoperator.Instance, p string) (sandboxoperator.Entry, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return sandboxoperator.Entry{}, err
	}
	info, err := sb.FileSystem.GetFileInfo(ctx, d.abs(p))
	if isNotFound(err) {
		return sandboxoperator.Entry{}, sandboxoperator.ErrNotFound
	}
	if err != nil {
		return sandboxoperator.Entry{}, err
	}
	return d.toEntry(info, d.abs(p)), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
