package sandboxoperator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/config/loader/loaderutils"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type providerEntry struct {
	row               *sqlcv1.V1SandboxProvider
	provider          Provider
	snapshotEveryTurn bool
}

type providerSet struct {
	byID   map[uuid.UUID]*providerEntry
	byName map[string]*providerEntry
}

type turnRunner struct {
	tenantId  uuid.UUID
	repo      repository.SandboxRepository
	tokens    repository.APITokenRepository
	jwt       token.JWTManager
	analytics analytics.Analytics
	cfg       Config
	l         *zerolog.Logger

	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	providers *providerSet
}

func newTurnRunner(tenantId uuid.UUID, deps Deps, l *zerolog.Logger) *turnRunner {
	return &turnRunner{tenantId: tenantId, repo: deps.Repo, tokens: deps.Tokens, jwt: deps.JWTManager, analytics: deps.Analytics, cfg: deps.Config, l: l, locks: map[string]*sync.Mutex{}, providers: &providerSet{byID: map[uuid.UUID]*providerEntry{}, byName: map[string]*providerEntry{}}}
}

func (r *turnRunner) setProviders(ps *providerSet) {
	r.mu.Lock()
	r.providers = ps
	r.mu.Unlock()
}

func (r *turnRunner) providerSet() *providerSet {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providers
}

func (r *turnRunner) lock(sandboxID string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	mu, ok := r.locks[sandboxID]
	if !ok {
		mu = &sync.Mutex{}
		r.locks[sandboxID] = mu
	}
	return mu
}

var sandboxIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (r *turnRunner) pickProvider(ps *providerSet, name string) (*providerEntry, error) {
	if name != "" {
		p, ok := ps.byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown sandbox provider %q: create it in the dashboard first", name)
		}
		if !p.row.Enabled {
			return nil, fmt.Errorf("sandbox provider %q is disabled", name)
		}
		return p, nil
	}
	var enabled []*providerEntry
	for _, p := range ps.byID {
		if p.row.Enabled {
			enabled = append(enabled, p)
		}
	}
	switch len(enabled) {
	case 0:
		return nil, errors.New("the tenant has no enabled sandbox provider")
	case 1:
		return enabled[0], nil
	}
	return nil, errors.New("the tenant has several sandbox providers: name one with metadata.provider")
}

func resumable(sb *sqlcv1.V1Sandbox) bool {
	return !sb.ExternalID.Valid && (sb.Status == enums.V1SandboxStatusCREATING || sb.Status == enums.V1SandboxStatusFAILED)
}

func mutates(fn string) bool {
	switch fn {
	case CommandFn, FsPrefix + "write", FsPrefix + "mkdir", FsPrefix + "rename", FsPrefix + "copy", FsPrefix + "remove", FsPrefix + "upload":
		return true
	}
	return false
}

func (r *turnRunner) run(ctx context.Context, runID, parentRunID string, input TurnInput, log func(string)) (TurnResult, error) {
	if input.Fn == ListFn {
		return r.list(ctx, input)
	}
	sandboxID := input.SandboxID
	if input.Fn == CreateFn {
		if sandboxID == "" {
			sandboxID = runID
		} else if !sandboxIDRe.MatchString(sandboxID) {
			return TurnResult{}, fmt.Errorf("invalid sandbox id %q: use lowercase letters, digits, and hyphens, up to 63 characters", sandboxID)
		}
	} else if sandboxID == "" {
		return TurnResult{}, errors.New("sandboxId is required: create or connect the sandbox first")
	}

	mu := r.lock(sandboxID)
	mu.Lock()
	defer mu.Unlock()

	var stored *TurnResult
	if turn, err := r.repo.GetTurn(ctx, r.tenantId, runID); err == nil {
		var done TurnResult
		if err := json.Unmarshal(turn.Result, &done); err != nil {
			return TurnResult{}, fmt.Errorf("decode stored result of turn %s: %w", runID, err)
		}
		stored = &done
	} else if !errors.Is(err, repository.ErrSandboxNotFound) {
		return TurnResult{}, fmt.Errorf("read result of turn %s: %w", runID, err)
	}
	if stored != nil && (len(stored.Output) == 0 || string(stored.Output) == "null") {
		return TurnResult{}, fmt.Errorf("turn %s: %w", runID, ErrLostResult)
	}
	if stored != nil && input.Fn != DestroyFn && (stored.SnapshotID != "" || !mutates(input.Fn)) {
		log("turn already ran: returning its stored result")
		return *stored, nil
	}

	ps := r.providerSet()
	var (
		sb       *sqlcv1.V1Sandbox
		provider *providerEntry
		err      error
		runToken string
	)
	if input.Grant != nil {
		if input.Fn != CreateFn {
			return TurnResult{}, errors.New("grant can only be set on create")
		}
		if err := input.Grant.validate(); err != nil {
			return TurnResult{}, err
		}
		if _, err := uuid.Parse(parentRunID); err != nil {
			return TurnResult{}, errNoOwningRun
		}
	}
	switch input.Fn {
	case CreateFn:
		existing, err := r.repo.GetSandbox(ctx, r.tenantId, sandboxID)
		if errors.Is(err, repository.ErrSandboxNotFound) {
			existing = nil
		} else if err != nil {
			return TurnResult{}, err
		}
		if existing != nil && !resumable(existing) {
			return TurnResult{}, fmt.Errorf("sandbox %s already exists: use connect to continue it, or a new id", sandboxID)
		}
		metadata := input.Metadata
		if existing != nil {
			var ok bool
			if provider, ok = ps.byID[existing.ProviderID]; !ok {
				return TurnResult{}, fmt.Errorf("the provider of sandbox %s was deleted: delete the sandbox, or create one under a new id", sandboxID)
			}
			if !provider.row.Enabled {
				return TurnResult{}, fmt.Errorf("sandbox provider %q is disabled", provider.row.Name)
			}
		} else if input.SnapshotID != "" {
			snap, err := r.repo.GetSnapshot(ctx, r.tenantId, input.SnapshotID)
			if err != nil {
				return TurnResult{}, fmt.Errorf("snapshot %s: %w", input.SnapshotID, err)
			}
			source, err := r.repo.GetSandboxIncludingDeleted(ctx, r.tenantId, snap.SandboxID)
			if err != nil {
				return TurnResult{}, fmt.Errorf("snapshot %s: the sandbox %s that made it is unknown", input.SnapshotID, snap.SandboxID)
			}
			var ok bool
			if provider, ok = ps.byID[source.ProviderID]; !ok {
				return TurnResult{}, fmt.Errorf("snapshot %s: the provider that holds it was deleted", input.SnapshotID)
			}
			if name := input.Metadata["provider"]; name != "" && name != provider.row.Name {
				return TurnResult{}, fmt.Errorf("snapshot %s lives on provider %q, not %q", input.SnapshotID, provider.row.Name, name)
			}
			if !provider.row.Enabled {
				return TurnResult{}, fmt.Errorf("sandbox provider %q is disabled", provider.row.Name)
			}
			if input.InheritMetadata {
				metadata = map[string]string{}
				_ = json.Unmarshal(source.Metadata, &metadata)
				maps.Copy(metadata, input.Metadata)
			}
		} else if provider, err = r.pickProvider(ps, input.Metadata["provider"]); err != nil {
			return TurnResult{}, err
		}
		ttl := time.Duration(input.IdleTTLMs) * time.Millisecond
		maxTTL := time.Duration(provider.row.MaxIdleTtlSeconds) * time.Second
		if ttl > maxTTL {
			return TurnResult{}, fmt.Errorf("idle ttl %s exceeds the provider maximum %s", ttl, maxTTL)
		}
		if ttl == 0 {
			ttl = maxTTL
		}
		var egress []byte
		if input.Egress != nil {
			if err := input.Egress.validate(); err != nil {
				return TurnResult{}, err
			}
			if egress, err = json.Marshal(input.Egress); err != nil {
				return TurnResult{}, err
			}
		}
		if existing != nil {
			sb = existing
			if !bytes.Equal(sb.Egress, egress) {
				if err := r.repo.SetSandboxEgress(ctx, r.tenantId, sb.ID, egress); err != nil {
					return TurnResult{}, fmt.Errorf("record egress of sandbox %s: %w", sb.ID, err)
				}
				sb.Egress = egress
			}
		} else if sb, err = r.repo.CreateSandbox(ctx, r.tenantId, repository.CreateSandboxOpts{ID: sandboxID, ProviderID: provider.row.ID, Template: input.Image, Metadata: withProviderMetadata(provider, metadata), IdleTTL: ttl, FromSnapshot: input.SnapshotID, Egress: egress, MaxActive: r.cfg.MaxLiveSandboxesPerTenant}); errors.Is(err, repository.ErrSandboxLimit) {
			return TurnResult{}, err
		} else if err != nil {
			return TurnResult{}, fmt.Errorf("record sandbox %s: %w", sandboxID, err)
		}
		if input.Grant != nil {
			if runToken, err = r.issueRunToken(ctx, sb, parentRunID, input.Grant.runContext()); err != nil {
				return TurnResult{}, err
			}
		}
	default:
		if input.Fn == DeleteFn || input.Fn == DestroyFn {
			sb, err = r.repo.GetSandboxIncludingDeleted(ctx, r.tenantId, sandboxID)
		} else {
			sb, err = r.repo.GetSandbox(ctx, r.tenantId, sandboxID)
		}
		if errors.Is(err, repository.ErrSandboxNotFound) {
			return TurnResult{}, fmt.Errorf("unknown sandbox %s: it was not created on this tenant", sandboxID)
		}
		if err != nil {
			return TurnResult{}, fmt.Errorf("read sandbox %s: %w", sandboxID, err)
		}
		if sb.DeletedAt.Valid {
			return TurnResult{Output: json.RawMessage(`{"deleted":true}`), SandboxID: sb.ID}, nil
		}
		var ok bool
		if provider, ok = ps.byID[sb.ProviderID]; !ok {
			if input.Fn == DeleteFn || input.Fn == DestroyFn {
				return r.deleteOrphan(ctx, sb, runID, log)
			}
			return TurnResult{}, fmt.Errorf("the provider of sandbox %s was deleted: delete the sandbox, or create one under a new id", sandboxID)
		}
		if !provider.row.Enabled && input.Fn != DestroyFn && input.Fn != DeleteFn {
			return TurnResult{}, fmt.Errorf("sandbox provider %q is disabled", provider.row.Name)
		}
	}

	if input.Fn == DeleteFn {
		return r.delete(ctx, provider, sb, runID, log)
	}

	d := provider.provider
	prev := sb.LatestSnapshotID.String
	needsSnapshot := input.Fn == DestroyFn || (provider.snapshotEveryTurn && mutates(input.Fn))
	if stored != nil && (stored.SnapshotID != "" || !needsSnapshot) {
		if input.Fn == DestroyFn && sb.ExternalID.Valid && sb.Status != enums.V1SandboxStatusDESTROYED {
			if err := d.Destroy(ctx, Instance{ID: sb.ExternalID.String}); err != nil {
				return TurnResult{}, fmt.Errorf("destroy sandbox %s: %w", sandboxID, err)
			}
			if err := r.repo.SetSandboxInstance(ctx, r.tenantId, sandboxID, "", enums.V1SandboxStatusDESTROYED, ""); err != nil {
				return TurnResult{}, err
			}
			r.revokeRunToken(ctx, sb)
		}
		log("turn already ran: returning its stored result")
		return *stored, nil
	}

	log(fmt.Sprintf("turn start: fn=%s provider=%s sandbox=%s snapshot=%s", input.Fn, provider.row.Name, sandboxID, orNone(prev)))
	started := time.Now()
	inst, fresh, err := r.ensureInstance(ctx, provider, sb, input, parentRunID, runToken, log)
	if err != nil {
		r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindSANDBOXCREATEFAILED, userMessage(err))
		return TurnResult{}, err
	}
	if fresh {
		r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindSANDBOXCREATED, "sandbox instance "+inst.ID+" created")
		r.count(analytics.Create, provider,
			"from_snapshot", sb.LatestSnapshotID.Valid,
			"has_resources", input.Resources != nil,
			"has_egress", len(sb.Egress) > 0,
			"has_grant", sb.RunTokenID != nil,
		)
	}

	var done TurnResult
	if stored != nil {
		if fresh {
			return TurnResult{}, fmt.Errorf("sandbox %s lost its instance before the snapshot of turn %s was taken", sandboxID, runID)
		}
		done = *stored
		log("turn already ran its command: taking the snapshot it still owes")
	} else {
		timings := map[string]int64{"claim": time.Since(started).Milliseconds()}
		if mutates(input.Fn) {
			if err := r.putTurn(ctx, runID, sandboxID, prev, TurnResult{SandboxID: sandboxID}); err != nil {
				return TurnResult{}, err
			}
		}
		started = time.Now()
		var output any
		switch {
		case input.Fn == CreateFn || input.Fn == ConnectFn:
			output = map[string]any{"created": fresh, "provider": provider.row.Name, "metadata": sandboxMetadata(sb)}
		case input.Fn == DestroyFn:
			output = map[string]any{}
		case input.Fn == CommandFn:
			var in CommandInput
			if err := json.Unmarshal(input.Input, &in); err != nil {
				return TurnResult{}, err
			}
			if output, err = d.Exec(ctx, inst, in.Cmd, time.Duration(in.TimeoutMs)*time.Millisecond); err != nil {
				r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindTURNFAILED, userMessage(err))
				return TurnResult{}, err
			}
		case len(input.Fn) > len(FsPrefix) && input.Fn[:len(FsPrefix)] == FsPrefix:
			if output, _, err = fsTurn(ctx, d, inst, input.Fn, input.Input, r.cfg.MaxFileBytes); err != nil {
				r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindTURNFAILED, userMessage(err))
				return TurnResult{}, err
			}
		default:
			return TurnResult{}, fmt.Errorf("unknown sandbox fn %q", input.Fn)
		}
		timings["exec"] = time.Since(started).Milliseconds()
		done = TurnResult{SandboxID: sandboxID, Timings: timings}
		if done.Output, err = json.Marshal(output); err != nil {
			return TurnResult{}, err
		}
		if err := r.putTurn(ctx, runID, sandboxID, prev, done); err != nil {
			return TurnResult{}, err
		}
	}

	if needsSnapshot {
		started = time.Now()
		external, err := d.Snapshot(ctx, inst)
		if err != nil {
			r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindSNAPSHOTFAILED, userMessage(err))
			return TurnResult{}, fmt.Errorf("snapshot sandbox %s: %w", sandboxID, err)
		}
		if done.Timings == nil {
			done.Timings = map[string]int64{}
		}
		done.Timings["checkpoint"] = time.Since(started).Milliseconds()
		done.SnapshotID = runID
		result, err := json.Marshal(done)
		if err != nil {
			return TurnResult{}, err
		}
		if err := r.repo.FinishTurnSnapshot(ctx, r.tenantId, runID, sandboxID, prev, external, result); err != nil {
			return TurnResult{}, fmt.Errorf("record snapshot %s: %w", runID, err)
		}
		log(fmt.Sprintf("snapshot %s stored (%s)", runID, external))
	}
	if input.Fn == DestroyFn {
		if err := d.Destroy(ctx, inst); err != nil {
			return TurnResult{}, fmt.Errorf("destroy sandbox %s: %w", sandboxID, err)
		}
		if err := r.repo.SetSandboxInstance(ctx, r.tenantId, sandboxID, "", enums.V1SandboxStatusDESTROYED, ""); err != nil {
			return TurnResult{}, err
		}
		r.revokeRunToken(ctx, sb)
		r.event(ctx, provider.row.ID, sandboxID, enums.V1SandboxEventKindSANDBOXDESTROYED, "sandbox instance "+inst.ID+" destroyed")
		r.count(analytics.Delete, provider)
	} else if err := r.repo.TouchSandbox(ctx, r.tenantId, sandboxID); err != nil {
		return TurnResult{}, err
	}
	r.count(analytics.Turn, provider, "fn", analyticsFn(input.Fn))
	log(fmt.Sprintf("turn done: snapshot=%s", orNone(done.SnapshotID)))
	return done, nil
}

func (r *turnRunner) putTurn(ctx context.Context, runID, sandboxID, prev string, done TurnResult) error {
	result, err := json.Marshal(done)
	if err != nil {
		return err
	}
	if err := r.repo.PutTurn(ctx, r.tenantId, runID, sandboxID, prev, result); err != nil {
		return fmt.Errorf("record result of turn %s: %w", runID, err)
	}
	return nil
}

func (r *turnRunner) delete(ctx context.Context, provider *providerEntry, sb *sqlcv1.V1Sandbox, runID string, log func(string)) (TurnResult, error) {
	d := provider.provider
	if sb.ExternalID.Valid && sb.Status != enums.V1SandboxStatusDESTROYED {
		if err := d.Destroy(ctx, Instance{ID: sb.ExternalID.String}); err != nil {
			return TurnResult{}, fmt.Errorf("delete sandbox %s: destroy instance %s: %w", sb.ID, sb.ExternalID.String, err)
		}
		if err := r.repo.SetSandboxInstance(ctx, r.tenantId, sb.ID, sb.ExternalID.String, enums.V1SandboxStatusDESTROYED, ""); err != nil {
			return TurnResult{}, fmt.Errorf("delete sandbox %s: record destroyed instance: %w", sb.ID, err)
		}
	}
	snaps, err := r.repo.ListUnreferencedSnapshots(ctx, r.tenantId, sb.ID)
	if err != nil {
		return TurnResult{}, err
	}
	for _, s := range snaps {
		if err := d.DeleteSnapshot(ctx, s.ExternalID); err != nil {
			r.event(ctx, provider.row.ID, sb.ID, enums.V1SandboxEventKindSNAPSHOTFAILED, fmt.Sprintf("snapshot %s was not deleted at the vendor: %s", s.ExternalID, userMessage(err)))
			return TurnResult{}, fmt.Errorf("delete sandbox %s: delete snapshot %s: %w", sb.ID, s.ExternalID, err)
		}
	}
	done := TurnResult{Output: json.RawMessage(`{"deleted":true}`), SandboxID: sb.ID}
	result, err := json.Marshal(done)
	if err != nil {
		return TurnResult{}, err
	}
	r.revokeRunToken(ctx, sb)
	if err := r.repo.DeleteSandbox(ctx, r.tenantId, sb.ID, runID, sb.LatestSnapshotID.String, result); err != nil {
		return TurnResult{}, fmt.Errorf("delete sandbox %s: %w", sb.ID, err)
	}
	r.event(ctx, provider.row.ID, sb.ID, enums.V1SandboxEventKindSANDBOXDESTROYED, fmt.Sprintf("sandbox %s deleted with %d snapshots", sb.ID, len(snaps)))
	r.count(analytics.Delete, provider)
	log(fmt.Sprintf("sandbox %s deleted with %d snapshots", sb.ID, len(snaps)))
	return done, nil
}

func (r *turnRunner) deleteOrphan(ctx context.Context, sb *sqlcv1.V1Sandbox, runID string, log func(string)) (TurnResult, error) {
	done := TurnResult{Output: json.RawMessage(`{"deleted":true}`), SandboxID: sb.ID}
	result, err := json.Marshal(done)
	if err != nil {
		return TurnResult{}, err
	}
	r.revokeRunToken(ctx, sb)
	if err := r.repo.DeleteSandbox(ctx, r.tenantId, sb.ID, runID, sb.LatestSnapshotID.String, result); err != nil {
		return TurnResult{}, fmt.Errorf("delete sandbox %s: %w", sb.ID, err)
	}
	r.event(ctx, sb.ProviderID, sb.ID, enums.V1SandboxEventKindSANDBOXDESTROYED, fmt.Sprintf("sandbox %s deleted without a vendor call because its provider no longer exists", sb.ID))
	log(fmt.Sprintf("sandbox %s deleted without a vendor call because its provider no longer exists", sb.ID))
	return done, nil
}

func (r *turnRunner) ensureInstance(ctx context.Context, provider *providerEntry, sb *sqlcv1.V1Sandbox, input TurnInput, parentRunID, runToken string, log func(string)) (Instance, bool, error) {
	d := provider.provider
	ttl := time.Duration(sb.IdleTtlMs) * time.Millisecond
	if ttl == 0 {
		ttl = time.Duration(provider.row.MaxIdleTtlSeconds) * time.Second
	}
	if sb.ExternalID.Valid && sb.Status != enums.V1SandboxStatusDESTROYED {
		inst, err := d.Connect(ctx, sb.ExternalID.String, ttl)
		if err == nil {
			return inst, false, nil
		}
		if !errors.Is(err, ErrGone) {
			return Instance{}, false, fmt.Errorf("connect to sandbox instance %s: %w", sb.ExternalID.String, err)
		}
		log(fmt.Sprintf("instance %s is gone; starting a new one", sb.ExternalID.String))
	}
	if input.Fn == DestroyFn {
		return Instance{}, false, fmt.Errorf("sandbox %s has no running instance", sb.ID)
	}
	opts := CreateOpts{Template: input.Image, IdleTTL: ttl, Metadata: vendorMetadata(r.tenantId, sb)}
	if input.Fn == CreateFn && input.Resources != nil {
		if err := input.Resources.validate(); err != nil {
			return Instance{}, false, err
		}
		opts.Resources = input.Resources
	}
	if len(sb.Egress) > 0 {
		var egress Egress
		if err := json.Unmarshal(sb.Egress, &egress); err != nil {
			return Instance{}, false, fmt.Errorf("read egress of sandbox %s: %w", sb.ID, err)
		}
		opts.Egress = &egress
	}
	if opts.Template == "" {
		opts.Template = sb.Template.String
	}
	if opts.Template == "" {
		opts.Template = provider.row.DefaultTemplate.String
	}
	if runToken == "" && sb.RunTokenID != nil {
		previous, err := r.tokens.GetAPITokenById(ctx, *sb.RunTokenID)
		if err != nil {
			return Instance{}, false, fmt.Errorf("read run token of sandbox %s: %w", sb.ID, err)
		}
		var rc authz.RunContext
		if err := json.Unmarshal(previous.RunContext, &rc); err != nil {
			return Instance{}, false, fmt.Errorf("decode run token of sandbox %s: %w", sb.ID, err)
		}
		if runToken, err = r.issueRunToken(ctx, sb, parentRunID, rc); err != nil {
			return Instance{}, false, err
		}
		log("run token re-issued for the new instance")
	}
	if runToken != "" {
		opts.Env = map[string]string{"HATCHET_CLIENT_TOKEN": runToken}
		conf, err := loaderutils.GetConfFromJWT(runToken)
		if err != nil {
			return Instance{}, false, fmt.Errorf("read run token of sandbox %s: %w", sb.ID, err)
		}
		opts.Egress = opts.Egress.withHost(conf.GrpcBroadcastAddress)
	}
	if sb.LatestSnapshotID.Valid {
		snap, err := r.repo.GetSnapshot(ctx, r.tenantId, sb.LatestSnapshotID.String)
		if err != nil {
			return Instance{}, false, fmt.Errorf("read snapshot %s: %w", sb.LatestSnapshotID.String, err)
		}
		opts.FromSnapshot = snap.ExternalID
		log(fmt.Sprintf("restoring from snapshot %s (%s)", snap.ID, snap.ExternalID))
	}
	if sb.Status != enums.V1SandboxStatusCREATING {
		if err := r.repo.ReserveSandboxInstance(ctx, r.tenantId, sb.ID, r.cfg.MaxLiveSandboxesPerTenant); err != nil {
			return Instance{}, false, err
		}
	}
	inst, err := d.Create(ctx, opts)
	if err != nil {
		_ = r.repo.SetSandboxInstance(context.WithoutCancel(ctx), r.tenantId, sb.ID, "", enums.V1SandboxStatusFAILED, userMessage(err))
		return Instance{}, false, fmt.Errorf("create sandbox instance: %w", err)
	}
	if err := r.repo.SetSandboxInstance(ctx, r.tenantId, sb.ID, inst.ID, enums.V1SandboxStatusRUNNING, ""); err != nil {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if derr := d.Destroy(dctx, inst); derr != nil {
			log(fmt.Sprintf("instance %s was not destroyed after its id could not be saved: %s", inst.ID, userMessage(derr)))
		}
		return Instance{}, false, fmt.Errorf("record instance %s of sandbox %s: %w", inst.ID, sb.ID, err)
	}
	return inst, true, nil
}

const runTokenExpiry = 10 * 365 * 24 * time.Hour

var errNoOwningRun = errors.New("grant needs sandbox.create to be called from inside a task run, with a token that has the worker capability; the sandbox's access ends with that run")

func (r *turnRunner) issueRunToken(ctx context.Context, sb *sqlcv1.V1Sandbox, parentRunID string, rc authz.RunContext) (string, error) {
	if r.jwt == nil || r.tokens == nil {
		return "", errors.New("this sandbox operator cannot mint run tokens")
	}
	ownerID, err := uuid.Parse(parentRunID)
	if err != nil {
		return "", errNoOwningRun
	}
	rc.RunID = ownerID
	rc.SandboxID = sb.ID
	expires := time.Now().Add(runTokenExpiry)
	minted, err := r.jwt.GenerateTenantToken(ctx, r.tenantId, "sandbox "+sb.ID, true, false, &expires, token.WithRunContext(rc))
	if err != nil {
		return "", fmt.Errorf("mint run token for sandbox %s: %w", sb.ID, err)
	}
	if err := r.repo.SetSandboxRunToken(ctx, r.tenantId, sb.ID, minted.TokenId); err != nil {
		_ = r.tokens.RevokeAPIToken(ctx, r.tenantId, minted.TokenId)
		return "", fmt.Errorf("record run token of sandbox %s: %w", sb.ID, err)
	}
	r.revokeRunToken(ctx, sb)
	sb.RunTokenID = &minted.TokenId
	return minted.Token, nil
}

func (r *turnRunner) revokeRunToken(ctx context.Context, sb *sqlcv1.V1Sandbox) {
	if sb.RunTokenID == nil || r.tokens == nil {
		return
	}
	if err := r.tokens.RevokeAPIToken(ctx, r.tenantId, *sb.RunTokenID); err != nil {
		r.l.Warn().Err(err).Str("sandbox", sb.ID).Msg("run token was not revoked")
	}
}

func (r *turnRunner) list(ctx context.Context, input TurnInput) (TurnResult, error) {
	var in ListInput
	if len(input.Input) > 0 {
		if err := json.Unmarshal(input.Input, &in); err != nil {
			return TurnResult{}, err
		}
	}
	rows, err := r.repo.ListSandboxes(ctx, r.tenantId, in.SandboxID, in.Metadata)
	if err != nil {
		return TurnResult{}, err
	}
	ps := r.providerSet()
	live := map[uuid.UUID]map[string]time.Time{}
	for id, p := range ps.byID {
		m, err := p.provider.Live(ctx)
		if err != nil {
			r.l.Warn().Err(err).Str("provider", p.row.Name).Msg("could not list live sandboxes")
			continue
		}
		live[id] = m
	}
	infos := []SandboxInfo{}
	for _, row := range rows {
		info := SandboxInfo{SandboxID: row.ID, CreatedAt: row.CreatedAt.Time, LatestSnapshot: row.LatestSnapshotID.String}
		_ = json.Unmarshal(row.Metadata, &info.Metadata)
		if row.LastUsedAt.Valid {
			t := row.LastUsedAt.Time
			info.LastUsed = &t
		}
		if row.ExternalID.Valid {
			if _, ok := live[row.ProviderID][row.ExternalID.String]; ok {
				info.Live = true
			}
		}
		infos = append(infos, info)
	}
	out, err := json.Marshal(map[string]any{"sandboxes": infos})
	if err != nil {
		return TurnResult{}, err
	}
	return TurnResult{Output: out}, nil
}

func (r *turnRunner) event(ctx context.Context, providerId uuid.UUID, sandboxID string, kind enums.V1SandboxEventKind, message string) {
	if err := r.repo.InsertEvent(context.WithoutCancel(ctx), r.tenantId, providerId, sandboxID, kind, message, nil); err != nil {
		r.l.Warn().Err(err).Msg("could not record sandbox event")
	}
}

func (r *turnRunner) count(action analytics.Action, provider *providerEntry, kvs ...interface{}) {
	ctx := context.WithValue(context.Background(), analytics.TenantIDKey, r.tenantId)
	r.analytics.Count(ctx, analytics.Sandbox, action, analytics.Props(append([]interface{}{"provider_kind", string(provider.row.Kind)}, kvs...)...))
}

func analyticsFn(fn string) string {
	if !strings.HasPrefix(fn, FsPrefix) {
		return fn
	}
	switch strings.TrimPrefix(fn, FsPrefix) {
	case "read", "write", "list", "stat", "mkdir", "rename", "copy", "remove", "download", "upload", "presign":
		return fn
	}
	return FsPrefix + "unknown"
}

func withProviderMetadata(provider *providerEntry, own map[string]string) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal(provider.row.Labels, &m)
	maps.Copy(m, own)
	return m
}

func sandboxMetadata(sb *sqlcv1.V1Sandbox) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal(sb.Metadata, &m)
	return m
}

func vendorMetadata(tenantId uuid.UUID, sb *sqlcv1.V1Sandbox) map[string]string {
	m := sandboxMetadata(sb)
	maps.DeleteFunc(m, func(k, _ string) bool { return strings.HasPrefix(k, "hatchet.") })
	m["hatchet.tenant"] = tenantId.String()
	m["hatchet.sandbox"] = sb.ID
	return m
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
