package modal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
)

func init() {
	sandboxoperator.RegisterProvider(enums.V1SandboxProviderKindMODAL, New)
}

const (
	defaultApp      = "hatchet-sandboxes"
	defaultImage    = "debian:bookworm-slim"
	defaultWorkdir  = "/workspace"
	managedTag      = "hatchet.managed"
	timeoutExitCode = 124
	maxLifetime     = 24 * time.Hour
	snapshotTimeout = 10 * time.Minute
)

type config struct {
	TokenID     string `json:"tokenId"`
	App         string `json:"app"`
	Environment string `json:"environment"`
	Template    string `json:"template"`
	Workdir     string `json:"workdir"`
}

type Provider struct {
	client *modal.Client
	cfg    config
	l      *zerolog.Logger
}

func New(apiKey string, raw json.RawMessage, _ safeclient.Dialer, l *zerolog.Logger) (sandboxoperator.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("modal: api key (token secret) is required")
	}
	cfg := config{App: defaultApp, Template: defaultImage, Workdir: defaultWorkdir}
	if len(raw) > 0 {
		var in config
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("modal: config: %w", err)
		}
		cfg.TokenID, cfg.Environment = in.TokenID, in.Environment
		if in.App != "" {
			cfg.App = in.App
		}
		if in.Template != "" {
			cfg.Template = in.Template
		}
		if in.Workdir != "" {
			cfg.Workdir = in.Workdir
		}
	}
	if cfg.TokenID == "" {
		return nil, errors.New("modal: tokenId is required in the provider config")
	}
	client, err := modal.NewClientWithOptions(&modal.ClientParams{TokenID: cfg.TokenID, TokenSecret: apiKey, Environment: cfg.Environment})
	if err != nil {
		return nil, fmt.Errorf("modal: %w", err)
	}
	return &Provider{client: client, cfg: cfg, l: l}, nil
}

func (d *Provider) Workdir() string { return d.cfg.Workdir }

func isNotFound(err error) bool {
	var nf modal.NotFoundError
	var fnf modal.SandboxFilesystemNotFoundError
	return errors.As(err, &nf) || errors.As(err, &fnf)
}

func (d *Provider) handle(ctx context.Context, id string) (*modal.Sandbox, error) {
	sb, err := d.client.Sandboxes.FromID(ctx, id, nil)
	if err != nil {
		if isNotFound(err) {
			return nil, sandboxoperator.ErrGone
		}
		return nil, err
	}
	return sb, nil
}

func (d *Provider) app(ctx context.Context) (*modal.App, error) {
	app, err := d.client.Apps.FromName(ctx, d.cfg.App, &modal.AppFromNameParams{CreateIfMissing: true})
	if err != nil {
		return nil, fmt.Errorf("modal: app %s: %w", d.cfg.App, err)
	}
	return app, nil
}

func (d *Provider) image(ctx context.Context, ref string) (*modal.Image, error) {
	if strings.HasPrefix(ref, "im-") {
		return d.client.Images.FromID(ctx, ref, nil)
	}
	return d.client.Images.FromRegistry(ref, nil), nil
}

func (d *Provider) Create(ctx context.Context, opts sandboxoperator.CreateOpts) (sandboxoperator.Instance, error) {
	template := opts.FromSnapshot
	if template == "" {
		template = opts.Template
	}
	if template == "" {
		template = d.cfg.Template
	}
	params := &modal.SandboxCreateParams{Timeout: maxLifetime, IdleTimeout: opts.IdleTTL, Workdir: d.cfg.Workdir, Tags: map[string]string{managedTag: "true"}, Env: opts.Env}
	maps.Copy(params.Tags, opts.Metadata)
	if r := opts.Resources; r != nil {
		if r.DiskMib > 0 {
			return sandboxoperator.Instance{}, sandboxoperator.ResourcesError("modal", r, errors.New("Modal has no disk size setting"))
		}
		params.CPU, params.MemoryMiB = float64(r.Vcpu), int(r.MemoryMib)
	}
	if e := opts.Egress; e != nil {
		switch {
		case e.DenyAll():
			params.BlockNetwork = true
		case e.AllowAll():
		case e.Allow != nil:
			cidrs, domains := e.Split()
			if len(cidrs) > 0 {
				params.OutboundCIDRAllowlist = &modal.Allowlist{Entries: cidrs}
			}
			if len(domains) > 0 {
				params.OutboundDomainAllowlist = &modal.Allowlist{Entries: domains}
			}
		default:
			return sandboxoperator.Instance{}, sandboxoperator.EgressError("modal", e, errors.New("Modal has no deny list, use an allow list or deny-all"))
		}
	}
	app, err := d.app(ctx)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	img, err := d.image(ctx, template)
	if err != nil {
		return sandboxoperator.Instance{}, fmt.Errorf("modal: image %s: %w", template, err)
	}
	sb, err := d.client.Sandboxes.Create(ctx, app, img, params)
	if err != nil {
		return sandboxoperator.Instance{}, fmt.Errorf("modal: create sandbox: %w", err)
	}
	if err := sb.Filesystem.MakeDirectory(ctx, d.cfg.Workdir, nil); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, derr := sb.Terminate(cleanupCtx, nil); derr != nil {
			d.l.Warn().Err(derr).Str("sandbox", sb.SandboxID).Msg("modal sandbox left behind after a failed create")
		}
		return sandboxoperator.Instance{}, fmt.Errorf("modal: prepare workdir: %w", err)
	}
	return sandboxoperator.Instance{ID: sb.SandboxID}, nil
}

func (d *Provider) Connect(ctx context.Context, id string, _ time.Duration) (sandboxoperator.Instance, error) {
	sb, err := d.handle(ctx, id)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	exit, err := sb.Poll(ctx, nil)
	if err != nil {
		return sandboxoperator.Instance{}, err
	}
	if exit != nil {
		return sandboxoperator.Instance{}, sandboxoperator.ErrGone
	}
	return sandboxoperator.Instance{ID: id}, nil
}

func (d *Provider) Destroy(ctx context.Context, inst sandboxoperator.Instance) error {
	sb, err := d.handle(ctx, inst.ID)
	if errors.Is(err, sandboxoperator.ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := sb.Terminate(ctx, nil); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (d *Provider) Snapshot(ctx context.Context, inst sandboxoperator.Instance) (string, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return "", err
	}
	img, err := sb.SnapshotFilesystem(ctx, &modal.SandboxSnapshotFilesystemParams{Timeout: snapshotTimeout, TTL: modal.NoExpiryTTL})
	if err != nil {
		return "", fmt.Errorf("modal: snapshot: %w", err)
	}
	return img.ImageID, nil
}

func (d *Provider) DeleteSnapshot(ctx context.Context, externalID string) error {
	err := d.client.Images.Delete(ctx, externalID, nil)
	if err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (d *Provider) Live(ctx context.Context) (map[string]time.Time, error) {
	app, err := d.app(ctx)
	if err != nil {
		return nil, err
	}
	seq, err := d.client.Sandboxes.List(ctx, &modal.SandboxListParams{AppID: app.AppID, Tags: map[string]string{managedTag: "true"}})
	if err != nil {
		return nil, err
	}
	live := map[string]time.Time{}
	for sb, err := range seq {
		if err != nil {
			return nil, err
		}
		live[sb.SandboxID] = time.Time{}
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
	p, err := sb.Exec(ctx, []string{"sh", "-c", cmd}, &modal.SandboxExecParams{Stdout: modal.Pipe, Stderr: modal.Pipe, Workdir: d.cfg.Workdir, Timeout: timeout})
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	errc := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(p.Stderr)
		errc <- b
	}()
	stdout, _ := io.ReadAll(p.Stdout)
	stderr := <-errc
	code, err := p.Wait(ctx, nil)
	var timedOut modal.ExecTimeoutError
	if errors.As(err, &timedOut) {
		return sandboxoperator.CommandOutput{Stdout: string(stdout), Stderr: string(stderr) + fmt.Sprintf("\ncommand timed out after %s", timeout), ExitCode: timeoutExitCode}, nil
	}
	if err != nil {
		return sandboxoperator.CommandOutput{}, err
	}
	return sandboxoperator.CommandOutput{Stdout: string(stdout), Stderr: string(stderr), ExitCode: code}, nil
}

func (d *Provider) Read(ctx context.Context, inst sandboxoperator.Instance, p string, maxBytes int64) ([]byte, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	info, err := sb.Filesystem.Stat(ctx, d.abs(p), nil)
	if err != nil {
		if isNotFound(err) {
			return nil, sandboxoperator.ErrNotFound
		}
		return nil, err
	}
	if info.Size > maxBytes {
		return nil, fmt.Errorf("modal: %s is larger than %d bytes", p, maxBytes)
	}
	b, err := sb.Filesystem.ReadBytes(ctx, d.abs(p), nil)
	if err != nil {
		if isNotFound(err) {
			return nil, sandboxoperator.ErrNotFound
		}
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("modal: %s is larger than %d bytes", p, maxBytes)
	}
	return b, nil
}

func (d *Provider) Write(ctx context.Context, inst sandboxoperator.Instance, p string, data []byte) error {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return err
	}
	return sb.Filesystem.WriteBytes(ctx, data, d.abs(p), nil)
}

func (d *Provider) toEntry(f modal.FileInfo, full string) sandboxoperator.Entry {
	rel := full
	if full == d.cfg.Workdir {
		rel = "."
	} else if strings.HasPrefix(full, d.cfg.Workdir+"/") {
		rel = strings.TrimPrefix(full, d.cfg.Workdir+"/")
	}
	e := sandboxoperator.Entry{Name: f.Name, Path: rel, Type: "file", Size: f.Size, Mode: f.Mode, Permissions: f.Permissions}
	if e.Name == "" {
		e.Name = path.Base(full)
	}
	if f.Type == modal.FileTypeDirectory {
		e.Type = "dir"
	}
	if f.ModifiedTime > 0 {
		t := time.Unix(int64(f.ModifiedTime), 0).UTC()
		e.ModifiedTime = &t
	}
	return e
}

func (d *Provider) List(ctx context.Context, inst sandboxoperator.Instance, p string, depth int) ([]sandboxoperator.Entry, error) {
	sb, err := d.handle(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	return d.walk(ctx, sb, d.abs(p), max(depth, 1))
}

func (d *Provider) walk(ctx context.Context, sb *modal.Sandbox, dir string, depth int) ([]sandboxoperator.Entry, error) {
	files, err := sb.Filesystem.ListFiles(ctx, dir, nil)
	if err != nil {
		if isNotFound(err) {
			return nil, sandboxoperator.ErrNotFound
		}
		return nil, err
	}
	entries := make([]sandboxoperator.Entry, 0, len(files))
	for _, f := range files {
		full := path.Join(dir, f.Name)
		entries = append(entries, d.toEntry(f, full))
		if f.Type == modal.FileTypeDirectory && depth > 1 {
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
	info, err := sb.Filesystem.Stat(ctx, d.abs(p), nil)
	if err != nil {
		if isNotFound(err) {
			return sandboxoperator.Entry{}, sandboxoperator.ErrNotFound
		}
		return sandboxoperator.Entry{}, err
	}
	return d.toEntry(*info, d.abs(p)), nil
}
