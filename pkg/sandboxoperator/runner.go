package sandboxoperator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/pkg/client/operatorclient"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/serverlessoperator/lease"
)

const (
	actionID         = repository.SandboxActionId
	turnRetries      = 2
	reopenBackoffMax = 30 * time.Second
)

type runner struct {
	deps Deps

	mu      sync.Mutex
	tenants map[uuid.UUID]*tenantSession
	units   map[lease.Unit]struct{}
}

func newRunner(deps Deps) *runner {
	return &runner{deps: deps, tenants: map[uuid.UUID]*tenantSession{}, units: map[lease.Unit]struct{}{}}
}

func (r *runner) UnitsGained(_ context.Context, units []lease.Unit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range units {
		r.units[u] = struct{}{}
		if _, ok := r.tenants[u.TenantId]; ok {
			continue
		}
		ts := newTenantSession(r.deps, u.TenantId)
		r.tenants[u.TenantId] = ts
		go ts.run()
	}
}

func (r *runner) UnitsLost(_ context.Context, units []lease.Unit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range units {
		delete(r.units, u)
	}
	for tenantId, ts := range r.tenants {
		remaining := false
		for u := range r.units {
			if u.TenantId == tenantId {
				remaining = true
				break
			}
		}
		if !remaining {
			delete(r.tenants, tenantId)
			go ts.stop() // #nosec G118 -- the session must drain and close after the lease change that dropped it, bounded by DrainTimeout
		}
	}
}

func (r *runner) InFlight(unit lease.Unit) int {
	r.mu.Lock()
	ts := r.tenants[unit.TenantId]
	r.mu.Unlock()
	if ts == nil {
		return 0
	}
	return ts.inFlightCount()
}

func (r *runner) Shutdown() {
	r.mu.Lock()
	tenants := r.tenants
	r.tenants = map[uuid.UUID]*tenantSession{}
	r.units = map[lease.Unit]struct{}{}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, ts := range tenants {
		wg.Add(1)
		go func(ts *tenantSession) {
			defer wg.Done()
			ts.stop()
		}(ts)
	}
	wg.Wait()
}

type tenantSession struct {
	deps     Deps
	tenantId uuid.UUID
	l        zerolog.Logger
	runner   *turnRunner

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	session  operator.Session
	inFlight map[string]context.CancelFunc
	wg       sync.WaitGroup
	known    map[uuid.UUID]time.Time
}

func newTenantSession(deps Deps, tenantId uuid.UUID) *tenantSession {
	l := deps.Logger.With().Str("tenant_id", tenantId.String()).Logger()
	ctx, cancel := context.WithCancel(context.Background())
	return &tenantSession{
		deps:     deps,
		tenantId: tenantId,
		l:        l,
		runner:   newTurnRunner(tenantId, deps, &l),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		inFlight: map[string]context.CancelFunc{},
		known:    map[uuid.UUID]time.Time{},
	}
}

func (ts *tenantSession) run() {
	defer close(ts.done)
	backoff := time.Second
	for ts.ctx.Err() == nil {
		ts.refreshProviders()
		session, err := ts.open()
		if err != nil {
			ts.l.Error().Err(err).Dur("retry_in", backoff).Msg("could not open sandbox operator session")
			select {
			case <-ts.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, reopenBackoffMax)
			continue
		}
		backoff = time.Second
		ts.l.Info().Str("worker_id", session.Registration().WorkerId.String()).Msg("sandbox operator session open")
		ts.serve(session)
		if ts.ctx.Err() == nil {
			ts.l.Warn().Err(session.Err()).Msg("sandbox operator session ended; reopening")
		}
	}
}

func (ts *tenantSession) open() (operator.Session, error) {
	ctx, cancel := context.WithTimeout(ts.ctx, 30*time.Second)
	defer cancel()
	session, err := ts.deps.Host.Open(ctx, operator.Identity{TenantId: ts.tenantId, Name: ts.deps.Config.OperatorName}, operator.OpenOpts{
		Handler:    ts,
		Actions:    []string{actionID},
		SlotConfig: map[string]int32{"default": ts.deps.Config.DefaultSlots},
		WorkerName: ts.deps.Config.WorkerName,
	})
	if err != nil {
		return nil, err
	}
	workflow := &operatorclient.CreateWorkflowVersionRequest{
		Name: TaskName,
		Tasks: []*operatorclient.CreateTaskOpts{{
			ReadableId: TaskName,
			Action:     actionID,
			Timeout:    ts.deps.Config.TurnTimeout.String(),
			Retries:    turnRetries,
		}},
	}
	actions, err := session.PutWorkflow(ctx, workflow)
	if err == nil {
		err = session.AddActions(ctx, actions)
	}
	if err == nil {
		err = session.Flush(ctx)
	}
	if err != nil {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelClose()
		_ = session.Close(closeCtx)
		return nil, fmt.Errorf("register %s: %w", TaskName, err)
	}
	ts.mu.Lock()
	ts.session = session
	ts.mu.Unlock()
	return session, nil
}

func (ts *tenantSession) serve(session operator.Session) {
	ticker := time.NewTicker(ts.deps.Config.ProviderRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ts.ctx.Done():
			return
		case <-session.Done():
			ts.mu.Lock()
			ts.session = nil
			ts.mu.Unlock()
			return
		case <-ticker.C:
			ts.refreshProviders()
		}
	}
}

func (ts *tenantSession) refreshProviders() {
	ctx, cancel := context.WithTimeout(ts.ctx, 30*time.Second)
	defer cancel()
	rows, err := ts.deps.Repo.ListProvidersForUnits(ctx, []uuid.UUID{ts.tenantId}, []int32{0})
	if err != nil {
		ts.l.Error().Err(err).Msg("could not load sandbox providers")
		return
	}
	prev := ts.runner.providerSet()
	ps := &providerSet{byID: map[uuid.UUID]*providerEntry{}, byName: map[string]*providerEntry{}}
	seen := map[uuid.UUID]bool{}
	for _, row := range rows {
		seen[row.ID] = true
		changed := !ts.known[row.ID].Equal(row.UpdatedAt.Time)
		if prev != nil {
			if old := prev.byID[row.ID]; old != nil && !changed && row.Healthy != nil && *row.Healthy {
				ps.byID[row.ID] = old
				ps.byName[row.Name] = old
				continue
			}
		}
		entry, err := ts.buildProvider(row)
		if err != nil {
			if changed {
				ts.l.Warn().Err(err).Str("provider", row.Name).Msg("sandbox provider unusable")
				_ = ts.deps.Repo.SetProviderStatus(ctx, row.ID, false, userMessage(err))
				_ = ts.deps.Repo.InsertEvent(ctx, ts.tenantId, row.ID, "", enums.V1SandboxEventKindUNHEALTHY, userMessage(err), nil)
			}
			ts.known[row.ID] = row.UpdatedAt.Time
			continue
		}
		if changed || (row.Healthy == nil || !*row.Healthy) {
			if _, err := entry.provider.Live(ctx); err != nil {
				ts.l.Warn().Err(err).Str("provider", row.Name).Msg("sandbox provider credential check failed")
				_ = ts.deps.Repo.SetProviderStatus(ctx, row.ID, false, userMessage(err))
				_ = ts.deps.Repo.InsertEvent(ctx, ts.tenantId, row.ID, "", enums.V1SandboxEventKindHEALTHCHECKFAILED, userMessage(err), nil)
			} else {
				_ = ts.deps.Repo.SetProviderStatus(ctx, row.ID, true, "")
				_ = ts.deps.Repo.InsertEvent(ctx, ts.tenantId, row.ID, "", enums.V1SandboxEventKindHEALTHY, "provider credentials verified", nil)
			}
			ts.known[row.ID] = row.UpdatedAt.Time
		}
		ps.byID[row.ID] = entry
		ps.byName[row.Name] = entry
	}
	for id := range ts.known {
		if !seen[id] {
			delete(ts.known, id)
		}
	}
	ts.runner.setProviders(ps)
	if prev != nil {
		for id, old := range prev.byID {
			if ps.byID[id] != old {
				if c, ok := old.provider.(interface{ CloseIdleConnections() }); ok {
					c.CloseIdleConnections()
				}
			}
		}
	}
}

type providerConfig struct {
	SnapshotEveryTurn bool `json:"snapshotEveryTurn"`
}

func (ts *tenantSession) buildProvider(row *sqlcv1.V1SandboxProvider) (*providerEntry, error) {
	apiKey, err := ts.deps.Encryption.DecryptString(row.ApiKeyEnc, ApiKeyEncryptionDataID)
	if err != nil {
		ts.l.Error().Err(err).Str("provider", row.Name).Msg("could not decrypt the provider api key")
		return nil, errors.New(internalErrorMessage)
	}
	var pc providerConfig
	if len(row.Config) > 0 {
		if err := json.Unmarshal(row.Config, &pc); err != nil {
			return nil, fmt.Errorf("provider config: %w", err)
		}
	}
	l := ts.l.With().Str("provider", row.Name).Logger()
	provider, err := NewProvider(row.Kind, apiKey, row.Config, ts.deps.Dialer, &l)
	if err != nil {
		return nil, err
	}
	return &providerEntry{row: row, provider: provider, snapshotEveryTurn: pc.SnapshotEveryTurn}, nil
}

func (ts *tenantSession) stop() {
	ts.cancel()
	ts.mu.Lock()
	session := ts.session
	ts.mu.Unlock()
	if session != nil {
		pauseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = session.Pause(pauseCtx)
		cancel()
	}
	drained := make(chan struct{})
	go func() {
		ts.wg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(ts.deps.Config.DrainTimeout):
		ts.l.Warn().Msg("drain timeout reached; cancelling in-flight turns")
		ts.mu.Lock()
		for _, cancel := range ts.inFlight {
			cancel()
		}
		ts.mu.Unlock()
		<-drained
	}
	if session != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = session.Close(closeCtx)
		cancel()
	}
	<-ts.done
}

func (ts *tenantSession) inFlightCount() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.inFlight)
}

func (ts *tenantSession) HandleAction(_ context.Context, action *operatorclient.AssignedAction) error {
	switch action.ActionType {
	case operatorclient.ActionTypeStartStepRun:
		ts.wg.Add(1)
		go ts.execute(action) // #nosec G118 -- a turn outlives the dispatch call that delivered it and is cancelled through ts.inFlight
	case operatorclient.ActionTypeCancelStepRun:
		ts.mu.Lock()
		cancel, ok := ts.inFlight[action.TaskRunExternalId]
		ts.mu.Unlock()
		if ok {
			cancel()
		}
	case operatorclient.ActionTypeStartGetGroupKey, operatorclient.ActionTypeStartBatch:
	}
	return nil
}

// owningRunID is empty for a turn no worker requested: a parent does not show who did, since a DAG step has one too.
func owningRunID(action *operatorclient.AssignedAction) string {
	if !repository.SandboxTurnTriggeredByWorker([]byte(action.GetAdditionalMetadata())) {
		return ""
	}
	return action.GetParentWorkflowRunId()
}

func (ts *tenantSession) execute(action *operatorclient.AssignedAction) {
	defer ts.wg.Done()
	tctx, cancel := context.WithTimeout(context.Background(), ts.deps.Config.TurnTimeout)
	ts.mu.Lock()
	ts.inFlight[action.TaskRunExternalId] = cancel
	ts.mu.Unlock()
	defer func() {
		ts.mu.Lock()
		delete(ts.inFlight, action.TaskRunExternalId)
		ts.mu.Unlock()
		cancel()
	}()

	ts.sendEvent(action, operatorclient.StepEventTypeStarted, "", nil)
	var payload struct {
		Input TurnInput `json:"input"`
	}
	if err := json.Unmarshal([]byte(action.ActionPayload), &payload); err != nil {
		noRetry := true
		ts.sendEvent(action, operatorclient.StepEventTypeFailed, fmt.Sprintf("decode turn input: %v", err), &noRetry)
		return
	}
	l := ts.l.With().Str("run_id", action.TaskRunExternalId).Logger()
	log := func(msg string) { l.Info().Msg(msg) }
	result, err := ts.runner.run(tctx, action.TaskRunExternalId, owningRunID(action), payload.Input, log)
	if err != nil {
		if tctx.Err() != nil {
			ts.sendEvent(action, operatorclient.StepEventTypeCancelled, "cancelled", nil)
			return
		}
		l.Warn().Err(err).Msg("turn failed")
		var notImpl ErrProviderNotImplemented
		noRetry := errors.As(err, &notImpl) || errors.Is(err, ErrLostResult)
		ts.sendEvent(action, operatorclient.StepEventTypeFailed, userMessage(err), &noRetry)
		return
	}
	out, err := json.Marshal(result)
	if err != nil {
		l.Error().Err(err).Msg("could not encode the turn result")
		ts.sendEvent(action, operatorclient.StepEventTypeFailed, internalErrorMessage, nil)
		return
	}
	ts.sendEvent(action, operatorclient.StepEventTypeCompleted, string(out), nil)
}

func (ts *tenantSession) sendEvent(action *operatorclient.AssignedAction, eventType operatorclient.StepActionEventType, payload string, shouldNotRetry *bool) {
	ts.mu.Lock()
	session := ts.session
	ts.mu.Unlock()
	if session == nil {
		ts.l.Error().Str("run_id", action.TaskRunExternalId).Msg("no session to report the turn on")
		return
	}
	retryCount := action.RetryCount
	event := &operatorclient.StepActionEvent{
		JobId:             action.JobId,
		JobRunId:          action.JobRunId,
		TaskId:            action.TaskId,
		TaskRunExternalId: action.TaskRunExternalId,
		ActionId:          action.ActionId,
		EventTimestamp:    timestamppb.Now(),
		EventType:         eventType,
		EventPayload:      payload,
		RetryCount:        &retryCount,
		ShouldNotRetry:    shouldNotRetry,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := session.SendStepActionEvent(ctx, event); err != nil {
		ts.l.Error().Err(err).Str("run_id", action.TaskRunExternalId).Msgf("send %s failed", eventType)
	}
}
