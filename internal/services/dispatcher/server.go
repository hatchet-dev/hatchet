package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	telemetry_codes "go.opentelemetry.io/otel/codes"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	"github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"

	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
)

func (s *DispatcherImpl) Register(ctx context.Context, request *contracts.WorkerRegisterRequest) (*contracts.WorkerRegisterResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if s.isV2(ctx, tenant) {
		return s.v2.Register(ctx, tenantId, request)
	}

	s.l.Debug().Ctx(ctx).Msgf("Received register request from ID %s with actions %v", request.WorkerName, request.Actions)

	svcs := request.Services

	if len(svcs) == 0 {
		svcs = []string{"default"}
	}

	opts := &v1.CreateWorkerOpts{
		DispatcherId: s.dispatcherId,
		Name:         request.WorkerName,
		Actions:      request.Actions,
		Services:     svcs,
	}

	if request.RuntimeInfo != nil {
		opts.RuntimeInfo = &v1.RuntimeInfo{
			SdkVersion:      request.RuntimeInfo.SdkVersion,
			Language:        request.RuntimeInfo.Language,
			LanguageVersion: request.RuntimeInfo.LanguageVersion,
			Os:              request.RuntimeInfo.Os,
			Extra:           request.RuntimeInfo.Extra,
		}
	}

	if len(request.SlotConfig) > 0 {
		opts.SlotConfig = request.SlotConfig
	} else {
		// default to 100 slots
		opts.SlotConfig = map[string]int32{v1.SlotTypeDefault: 100}
	}

	// fixme: deprecated remove in a future release feb6 2026
	if request.Slots != nil {
		if len(request.SlotConfig) > 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("either slot_config or slots (deprecated) must be provided, not both"))
		}

		opts.SlotConfig = map[string]int32{v1.SlotTypeDefault: *request.Slots}
	}

	if apiErrors, err := s.v.ValidateAPI(opts); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", apiErrors.String()))
	}

	// create a worker in the database
	worker, err := s.repov1.Workers().CreateNewWorker(ctx, tenantId, opts)

	if err == v1.ErrResourceExhausted {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("resource exhausted: tenant worker limit or concurrency limit exceeded"))
	}

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("could not create worker for tenant %s", tenantId)
		return nil, err
	}

	workerId := worker.ID.String()

	if request.Labels != nil {
		_, err = s.upsertLabels(ctx, tenantId, worker.ID, request.Labels)

		if err != nil {
			return nil, err
		}
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Register, analytics.Props(
		"worker_name", request.WorkerName,
		"runtime_language", strings.ToLower(request.GetRuntimeInfo().GetLanguage().String()),
		"runtime_sdk_version", request.GetRuntimeInfo().GetSdkVersion(),
		"runtime_language_version", request.GetRuntimeInfo().GetLanguageVersion(),
		"runtime_os", request.GetRuntimeInfo().GetOs(),
		"runtime_extra", request.GetRuntimeInfo().GetExtra(),
		"has_labels", len(request.Labels) > 0,
		"has_webhook_id", request.WebhookId != nil,
		"has_runtime_info", request.RuntimeInfo != nil,
		"has_slot_config", len(request.SlotConfig) > 0,
		"has_custom_slots", request.Slots != nil,
		"has_services", len(request.Services) > 0,
	))

	return &contracts.WorkerRegisterResponse{
		TenantId:   tenantId.String(),
		WorkerId:   workerId,
		WorkerName: worker.Name,
	}, nil
}

func (s *DispatcherImpl) UpsertWorkerLabels(ctx context.Context, request *contracts.UpsertWorkerLabelsRequest) (*contracts.UpsertWorkerLabelsResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if s.isV2(ctx, tenant) {
		return s.v2.UpsertWorkerLabels(ctx, tenant.ID, request)
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Create)
	workerId, err := uuid.Parse(request.WorkerId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	// Confirm the worker belongs to the auth-tenant before mutating its labels.
	if _, err := s.repov1.Workers().GetWorkerForEngine(ctx, tenant.ID, workerId); err != nil { //nolint
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", request.WorkerId))
		}
		return nil, err
	}

	_, err = s.upsertLabels(ctx, tenant.ID, workerId, request.Labels)

	if err != nil {
		return nil, err
	}

	return &contracts.UpsertWorkerLabelsResponse{
		TenantId: tenant.ID.String(),
		WorkerId: request.WorkerId,
	}, nil
}

func (s *DispatcherImpl) upsertLabels(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, request map[string]*contracts.WorkerLabels) ([]*sqlcv1.WorkerLabel, error) {
	affinities := make([]v1.UpsertWorkerLabelOpts, 0, len(request))

	for key, config := range request {

		err := s.v.Validate(config)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid affinity config: %s", err.Error()))
		}

		affinities = append(affinities, v1.UpsertWorkerLabelOpts{
			Key:      key,
			IntValue: config.IntValue,
			StrValue: config.StrValue,
		})
	}

	res, err := s.repov1.Workers().UpsertWorkerLabels(ctx, tenantId, workerId, affinities)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("could not upsert worker affinities for worker %s", workerId.String())
		return nil, err
	}

	return res, nil
}

// Subscribe handles a subscribe request from a client
func (s *DispatcherImpl) Listen(ctx context.Context, request *contracts.WorkerListenRequest, connectStream *connect.ServerStream[contracts.AssignedAction]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.AssignedAction](ctx, connectStream)
	defer stream.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if s.isV2(ctx, tenant) {
		return s.v2.Listen(ctx, tenantId, request, stream.Send)
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Listen)
	sessionId := uuid.New()
	workerId, err := uuid.Parse(request.WorkerId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("invalid worker ID format: %s", request.WorkerId)
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	s.l.Debug().Ctx(ctx).Msgf("Received subscribe request from ID: %s", request.WorkerId)

	worker, err := s.repov1.Workers().GetWorkerForEngine(ctx, tenantId, workerId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("could not get worker %s", request.WorkerId)
		return err
	}

	shouldUpdateDispatcherId := worker.DispatcherId == nil || (worker.DispatcherId != nil && *worker.DispatcherId != s.dispatcherId)

	// check the worker's dispatcher against the current dispatcher. if they don't match, then update the worker
	if shouldUpdateDispatcherId {
		_, err = s.repov1.Workers().UpdateWorker(ctx, tenantId, workerId, &v1.UpdateWorkerOpts{
			DispatcherId: &s.dispatcherId,
		})

		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}

			s.l.Error().Ctx(ctx).Err(err).Msgf("could not update worker %s dispatcher", request.WorkerId)
			return err
		}

		s.NotifyWorkerDispatcherChanged(ctx, tenant, workerId)
	}

	// Activation records this session's id on the worker; deactivation below only succeeds
	// while that id is still the one on the row, so a session superseded by a newer listener
	// can never mark the live session's worker inactive.
	_, err = s.repov1.Workers().ActivateWorkerListener(ctx, tenantId, workerId, sessionId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}

		s.l.Error().Ctx(ctx).Err(err).Msgf("could not activate worker %s for listener session %s", request.WorkerId, sessionId)
		return err
	}

	fin := make(chan bool)

	s.workers.Add(workerId, sessionId, newGRPCSubscribedWorker(stream, fin, workerId, s.defaultMaxWorkerLockAcquisitionTime, s.pubBuffer))

	defer func() {
		// non-blocking send
		select {
		case fin <- true:
		default:
		}

		s.workers.DeleteForSession(workerId, sessionId)
	}()

	// legacy SDK clients do not call Heartbeat, so the worker's heartbeat is written here every
	// 4 seconds for as long as the stream is open
	go func() {
		timer := time.NewTicker(100 * time.Millisecond)

		// set the last heartbeat to 6 seconds ago so the first heartbeat is sent immediately
		lastHeartbeat := time.Now().UTC().Add(-6 * time.Second)
		defer timer.Stop()

		for {
			select {
			case <-ctx.Done():
				s.l.Debug().Ctx(ctx).Msgf("worker id %s has disconnected", request.WorkerId)
				return
			case <-fin:
				s.l.Debug().Ctx(ctx).Msgf("closing stream for worker id: %s", request.WorkerId)
				return
			case <-timer.C:
				if now := time.Now().UTC(); lastHeartbeat.Add(4 * time.Second).Before(now) {
					s.l.Debug().Ctx(ctx).Msgf("updating worker %s heartbeat", request.WorkerId)

					if err := s.repov1.Workers().UpdateWorkerHeartbeat(ctx, tenantId, workerId, now); err != nil {
						s.l.Error().Ctx(ctx).Err(err).Msgf("could not update worker %s heartbeat", request.WorkerId)
						return
					}

					lastHeartbeat = time.Now().UTC()
				}
			}
		}
	}()

	// Keep the connection alive for sending messages
	for {
		select {
		case <-fin:
			s.l.Debug().Ctx(ctx).Msgf("closing stream for worker id: %s", request.WorkerId)

			return s.deactivateWorkerListener(ctx, tenantId, workerId, sessionId, "worker stream closing")
		case <-ctx.Done():
			s.l.Debug().Ctx(ctx).Msgf("worker id %s has disconnected", request.WorkerId)

			// The stream context is already done, so the deactivation runs on a detached
			// context with its own deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			return s.deactivateWorkerListener(ctx, tenantId, workerId, sessionId, "worker disconnecting")
		}
	}
}

// ListenV2 is like Listen, but implementation does not include heartbeats. This should only used by SDKs
// against engine version v0.18.1+
func (s *DispatcherImpl) ListenV2(ctx context.Context, request *contracts.WorkerListenRequest, connectStream *connect.ServerStream[contracts.AssignedAction]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.AssignedAction](ctx, connectStream)
	defer stream.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if s.isV2(ctx, tenant) {
		return s.v2.Listen(ctx, tenantId, request, stream.Send)
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Listen)
	sessionId := uuid.New()
	workerId, err := uuid.Parse(request.WorkerId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("invalid worker ID format: %s", request.WorkerId)
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	s.l.Debug().Ctx(ctx).Msgf("Received subscribe request from ID: %s", request.WorkerId)

	worker, err := s.repov1.Workers().GetWorkerForEngine(ctx, tenantId, workerId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("could not get worker %s", request.WorkerId)
		return err
	}

	shouldUpdateDispatcherId := worker.DispatcherId == nil || (worker.DispatcherId != nil && *worker.DispatcherId != s.dispatcherId)

	// check the worker's dispatcher against the current dispatcher. if they don't match, then update the worker
	if shouldUpdateDispatcherId {
		_, err = s.repov1.Workers().UpdateWorker(ctx, tenantId, workerId, &v1.UpdateWorkerOpts{
			DispatcherId: &s.dispatcherId,
		})

		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}

			s.l.Error().Ctx(ctx).Err(err).Msgf("could not update worker %s dispatcher", request.WorkerId)
			return err
		}

		s.NotifyWorkerDispatcherChanged(ctx, tenant, workerId)
	}

	// Activation records this session's id on the worker; deactivation below only succeeds
	// while that id is still the one on the row, so a session that has been superseded by a
	// newer listener can never mark the live session's worker inactive.
	_, err = s.repov1.Workers().ActivateWorkerListener(ctx, tenantId, workerId, sessionId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}

		s.l.Error().Ctx(ctx).Err(err).Msgf("could not activate worker %s for listener session %s", request.WorkerId, sessionId)
		return err
	}

	fin := make(chan bool)

	s.workers.Add(workerId, sessionId, newGRPCSubscribedWorker(stream, fin, workerId, s.defaultMaxWorkerLockAcquisitionTime, s.pubBuffer))

	defer func() {
		// non-blocking send
		select {
		case fin <- true:
		default:
		}

		s.workers.DeleteForSession(workerId, sessionId)
	}()

	// Keep the connection alive for sending messages
	for {
		select {
		case <-fin:
			s.l.Debug().Ctx(ctx).Msgf("closing stream for worker id: %s", request.WorkerId)

			return s.deactivateWorkerListener(ctx, tenantId, workerId, sessionId, "worker stream closing")
		case <-ctx.Done():
			s.l.Debug().Ctx(ctx).Msgf("worker id %s has disconnected", request.WorkerId)

			// The stream context is already done, so the deactivation runs on a detached
			// context with its own deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			return s.deactivateWorkerListener(ctx, tenantId, workerId, sessionId, "worker disconnecting")
		}
	}
}

// deactivateWorkerListener marks the worker inactive on behalf of the given listener
// session. A superseded session (one whose id is no longer recorded on the worker) has
// nothing to do, because the newer session owns the worker's active flag.
func (s *DispatcherImpl) deactivateWorkerListener(ctx context.Context, tenantId, workerId, sessionId uuid.UUID, reason string) error {
	_, err := s.repov1.Workers().DeactivateWorkerListener(ctx, tenantId, workerId, sessionId)

	if err == nil {
		return nil
	}

	if errors.Is(err, pgx.ErrNoRows) {
		s.l.Debug().Ctx(ctx).Msgf("listener session %s for worker %s was superseded by a newer session, leaving worker active (%s)", sessionId, workerId, reason)
		return nil
	}

	s.l.Error().Ctx(ctx).Err(err).Msgf("could not deactivate worker %s for listener session %s due to %s", workerId, sessionId, reason)
	return err
}

const HeartbeatInterval = 4 * time.Second

// Heartbeat is used to update the last heartbeat time for a worker
func (s *DispatcherImpl) Heartbeat(ctx context.Context, req *contracts.HeartbeatRequest) (*contracts.HeartbeatResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "update-worker-heartbeat")
	defer span.End()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if s.isV2(ctx, tenant) {
		return s.v2.Heartbeat(ctx, tenantId, req)
	}

	workerId, err := uuid.Parse(req.WorkerId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msgf("invalid worker ID format: %s", req.WorkerId)
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", req.WorkerId))
	}

	heartbeatAt := time.Now().UTC()

	s.l.Debug().Ctx(ctx).Msgf("Received heartbeat request from ID: %s", req.WorkerId)

	// if heartbeat time is greater than expected heartbeat interval, show a warning
	if req.HeartbeatAt.AsTime().Before(heartbeatAt.Add(-1 * HeartbeatInterval)) {
		s.l.Warn().Ctx(ctx).Msgf("heartbeat time is greater than expected heartbeat interval")
	}

	worker, err := s.repov1.Workers().GetWorkerForEngine(ctx, tenantId, workerId)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(telemetry_codes.Error, "could not get worker")
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", req.WorkerId))
		}

		return nil, err
	}

	err = s.repov1.Workers().UpdateWorkerHeartbeat(ctx, tenantId, workerId, heartbeatAt)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(telemetry_codes.Error, "could not update worker heartbeat")
		if errors.Is(err, pgx.ErrNoRows) {
			s.l.Error().Ctx(ctx).Msgf("could not update worker heartbeat: worker %s not found", req.WorkerId)
			return nil, err
		}

		return nil, err
	}

	// If the worker's listen stream is down, tell it to reconnect — but only after
	// recording the heartbeat above. The process is alive and still executing its
	// in-flight tasks, so a stale stream must not cause those tasks to be reassigned
	// (reassignment triggers on lastHeartbeatAt). New work is independently gated on
	// isActive = true, so a fresh heartbeat here cannot route tasks to a streamless
	// worker.
	if worker.LastListenerEstablished.Valid && !worker.IsActive {
		span.SetStatus(telemetry_codes.Error, "worker stream is not active")
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("Heartbeat rejected: worker stream is not active: %s", req.WorkerId))
	}

	// if the worker doesn't have a previous heartbeat or hasn't heartbeat in 30 seconds, notify downstream components that a
	// new worker is available
	if !worker.LastHeartbeatAt.Valid || worker.LastHeartbeatAt.Time.Before(heartbeatAt.Add(-30*time.Second)) {
		s.NotifyNewWorker(ctx, tenant, worker.ID)
	}

	return &contracts.HeartbeatResponse{}, nil
}

func (s *DispatcherImpl) ReleaseSlot(ctx context.Context, req *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if s.isV2(ctx, tenant) {
		return s.v2.ReleaseSlot(ctx, tenant.ID, req)
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Release)
	return s.releaseSlot(ctx, tenant, req)
}

func (s *DispatcherImpl) RestoreEvictedTask(ctx context.Context, req *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if s.isV2(ctx, tenant) {
		return s.v2.RestoreEvictedTask(ctx, tenant.ID, req)
	}

	s.analytics.Count(ctx, analytics.DurableTask, analytics.Restore)

	return s.restoreEvictedTask(ctx, tenant, req)
}

func (s *DispatcherImpl) SubscribeToWorkflowEvents(ctx context.Context, request *contracts.SubscribeToWorkflowEventsRequest, connectStream *connect.ServerStream[contracts.WorkflowEvent]) error {
	if tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant); ok && s.isV2(ctx, tenant) {
		return s.v2.SubscribeToWorkflowEvents(ctx, tenant.ID, request, connectStream.Send)
	}

	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.WorkflowEvent](ctx, connectStream)
	defer stream.Close()

	if _, ok := ctx.Value("tenant").(*sqlcv1.Tenant); ok {
		s.analytics.Count(ctx, analytics.WorkflowRun, analytics.Subscribe)
	}
	return s.subscribeToWorkflowEventsV1(ctx, request, stream)
}

// map of workflow run ids to whether the workflow runs are finished and have sent a message
// that the workflow run is finished
type workflowRunAcks struct {
	acks map[uuid.UUID]bool
	mu   sync.RWMutex
}

func (w *workflowRunAcks) addWorkflowRun(id uuid.UUID) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.acks[id] = false
}

func (w *workflowRunAcks) getNonAckdWorkflowRuns() []uuid.UUID {
	w.mu.RLock()
	defer w.mu.RUnlock()

	ids := make([]uuid.UUID, 0, len(w.acks))

	for id := range w.acks {
		if !w.acks[id] {
			ids = append(ids, id)
		}
	}

	return ids
}

func (w *workflowRunAcks) ackWorkflowRun(id uuid.UUID) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.acks, id)
}

func (w *workflowRunAcks) hasWorkflowRun(id uuid.UUID) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()

	return enumerables.HasKey(w.acks, id)
}

func (d *DispatcherImpl) cleanResults(results []*contracts.StepRunResult) []*contracts.StepRunResult {
	totalSize, sizeOfOutputs, _ := calculateResultsSize(results)

	if totalSize < d.payloadSizeThreshold {
		return results
	}

	if sizeOfOutputs >= d.payloadSizeThreshold {
		return nil
	}

	// otherwise, attempt to clean the results by removing large error fields
	cleanedResults := make([]*contracts.StepRunResult, 0, len(results))

	fieldThreshold := (d.payloadSizeThreshold - sizeOfOutputs) / len(results) // how much overhead we'd have per result or error field, in the worst case

	for _, result := range results {
		if result == nil {
			continue
		}

		// we only try to clean the error field at the moment, as modifying the output is more risky
		if result.Error != nil && len(*result.Error) > fieldThreshold {
			result.Error = v1.StringPtr("Error is too large to send over the Hatchet stream.")
		}

		cleanedResults = append(cleanedResults, result)
	}

	// if we are still over the limit, we just return nil
	if totalSize, _, _ := calculateResultsSize(cleanedResults); totalSize > d.payloadSizeThreshold {
		return nil
	}

	return cleanedResults
}

func calculateResultsSize(results []*contracts.StepRunResult) (totalSize int, sizeOfOutputs int, sizeOfErrors int) {
	for _, result := range results {
		if result != nil && result.Output != nil {
			totalSize += (len(*result.Output))
			sizeOfOutputs += (len(*result.Output))
		}

		if result != nil && result.Error != nil {
			totalSize += (len(*result.Error))
			sizeOfErrors += (len(*result.Error))
		}
	}

	return
}

func (s *DispatcherImpl) SubscribeToWorkflowRuns(ctx context.Context, connectStream *connect.BidiStream[contracts.SubscribeToWorkflowRunsRequest, contracts.WorkflowRunEvent]) error {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.SubscribeToWorkflowRuns(ctx, tenant.ID, connectStream.Receive, connectStream.Send)
	}

	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.WorkflowRunEvent](ctx, connectStream)
	defer stream.Close()

	s.analytics.Count(ctx, analytics.WorkflowRun, analytics.Subscribe)
	return s.subscribeToWorkflowRunsV1(ctx, connectStream.Receive, stream)
}

// mayReadRun is true for every principal but a run token, and for a run token only when the run
// carries its auth context, whether it is a single task or a DAG. A run that does not exist yet passes, since the rows land after the
// trigger returns and the client subscribes in between, so sendEvent checks again before sending.
func (s *DispatcherImpl) mayReadRun(ctx context.Context, tenantId, workflowRunId uuid.UUID) bool {
	principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal)

	if !ok || principal.Kind != pkgauthz.RunToken {
		return true
	}

	if runtoken.CheckOwningRun(ctx, s.repov1, principal) != nil {
		return false
	}

	tasks, err := s.repov1.Tasks().FlattenExternalIds(ctx, tenantId, []uuid.UUID{workflowRunId})

	if err != nil {
		return false
	}

	if len(tasks) == 0 {
		return true
	}

	return principal.MayReadRun(tasks[0].AuthContext)
}

func waitFor(wg *sync.WaitGroup, timeout time.Duration, l *zerolog.Logger) {
	done := make(chan struct{})

	go func() {
		wg.Wait()
		defer close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		l.Error().Msg("timed out waiting for wait group")
	}
}

func (s *DispatcherImpl) SendStepActionEvent(ctx context.Context, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.SendStepActionEvent(ctx, tenant.ID, request)
	}

	return s.sendStepActionEventV1(ctx, request)
}

func (s *DispatcherImpl) SendBatchActionEvent(ctx context.Context, request *contracts.BatchActionEvent) (*contracts.ActionEventResponse, error) {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.SendBatchActionEvent(ctx, tenant.ID, request)
	}

	return s.sendBatchActionEventV1(ctx, request)
}

func (s *DispatcherImpl) SendGroupKeyActionEvent(ctx context.Context, request *contracts.GroupKeyActionEvent) (*contracts.ActionEventResponse, error) {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.SendGroupKeyActionEvent(ctx, tenant.ID, request)
	}

	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("SendGroupKeyActionEvent is not implemented in engine version v1"))
}

func (s *DispatcherImpl) PutOverridesData(ctx context.Context, request *contracts.OverridesData) (*contracts.OverridesDataResponse, error) {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.PutOverridesData(ctx, tenant.ID, request)
	}

	return &contracts.OverridesDataResponse{}, nil
}

func (s *DispatcherImpl) Unsubscribe(ctx context.Context, request *contracts.WorkerUnsubscribeRequest) (*contracts.WorkerUnsubscribeResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if s.isV2(ctx, tenant) {
		return s.v2.Unsubscribe(ctx, tenantId, request)
	}

	s.analytics.Count(ctx, analytics.Worker, analytics.Delete)

	workerId, err := uuid.Parse(request.WorkerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	// Confirm the worker belongs to the auth-tenant before unsubscribing.
	if _, err := s.repov1.Workers().GetWorkerForEngine(ctx, tenant.ID, workerId); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", request.WorkerId))
		}
		return nil, err
	}

	// remove the worker from the connection pool
	s.workers.Delete(workerId)

	return &contracts.WorkerUnsubscribeResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}, nil
}

func (d *DispatcherImpl) RefreshTimeout(ctx context.Context, request *contracts.RefreshTimeoutRequest) (*contracts.RefreshTimeoutResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if d.isV2(ctx, tenant) {
		return d.v2.RefreshTimeout(ctx, tenant.ID, request)
	}

	return d.refreshTimeoutV1(ctx, tenant, request)
}

func UnmarshalPayload[T any](payload interface{}) (T, error) {
	var result T

	// Convert the payload to JSON
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return result, fmt.Errorf("failed to marshal payload: %w", err)
	}

	// Unmarshal JSON into the desired type
	err = json.Unmarshal(jsonData, &result)
	if err != nil {
		return result, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	return result, nil
}

func (s *DispatcherImpl) GetVersion(ctx context.Context, req *contracts.GetVersionRequest) (*contracts.GetVersionResponse, error) {
	if tenant := ctx.Value("tenant").(*sqlcv1.Tenant); s.isV2(ctx, tenant) {
		return s.v2.GetVersion(ctx, tenant.ID, req)
	}

	return &contracts.GetVersionResponse{
		Version: s.version,
	}, nil
}

type timeoutEvent struct {
	timeoutAt time.Time
	events    []*contracts.WorkflowEvent
}

type StreamEventBuffer struct {
	ctx                       context.Context
	stepRunIdToWorkflowEvents map[uuid.UUID][]*contracts.WorkflowEvent
	stepRunIdToExpectedIndex  map[uuid.UUID]int64
	stepRunIdToLastSeenTime   map[uuid.UUID]time.Time
	stepRunIdToCompletionTime map[uuid.UUID]time.Time
	eventsChan                chan *contracts.WorkflowEvent
	timedOutEventProducer     chan timeoutEvent
	cancel                    context.CancelFunc
	timeoutDuration           time.Duration
	gracePeriod               time.Duration
	hangupQuietPeriod         time.Duration
	hangupMaxWait             time.Duration
	pendingHangup             *contracts.WorkflowEvent
	hangupReceivedAt          time.Time
	lastStreamTime            time.Time
	mu                        sync.Mutex
}

const defaultHangupQuietPeriod = 500 * time.Millisecond

func NewStreamEventBuffer(timeout time.Duration) *StreamEventBuffer {
	ctx, cancel := context.WithCancel(context.Background())

	buffer := &StreamEventBuffer{
		stepRunIdToWorkflowEvents: make(map[uuid.UUID][]*contracts.WorkflowEvent),
		stepRunIdToExpectedIndex:  make(map[uuid.UUID]int64),
		stepRunIdToLastSeenTime:   make(map[uuid.UUID]time.Time),
		stepRunIdToCompletionTime: make(map[uuid.UUID]time.Time),
		timeoutDuration:           timeout,
		gracePeriod:               2 * time.Second, // Wait 2 seconds after completion for late events
		hangupQuietPeriod:         defaultHangupQuietPeriod,
		hangupMaxWait:             timeout,
		eventsChan:                make(chan *contracts.WorkflowEvent, 100),
		timedOutEventProducer:     make(chan timeoutEvent, 100),
		ctx:                       ctx,
		cancel:                    cancel,
	}

	go buffer.processTimeoutEvents()
	go buffer.periodicCleanup()
	go buffer.hangupDrainLoop()

	return buffer
}

func isTerminalEvent(event *contracts.WorkflowEvent) bool {
	if event == nil {
		return false
	}

	return event.ResourceType == contracts.ResourceType_RESOURCE_TYPE_STEP_RUN &&
		(event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_COMPLETED ||
			event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_FAILED ||
			event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_CANCELLED)
}

func isWorkflowRunHangup(event *contracts.WorkflowEvent) bool {
	if event == nil {
		return false
	}

	if event.ResourceType != contracts.ResourceType_RESOURCE_TYPE_WORKFLOW_RUN {
		return false
	}

	if event.Hangup {
		return true
	}

	return event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_COMPLETED ||
		event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_FAILED ||
		event.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_CANCELLED
}

func sortByEventIndex(a, b *contracts.WorkflowEvent) int {
	if a.EventIndex == nil && b.EventIndex == nil {
		if a.EventTimestamp.AsTime().Before(b.EventTimestamp.AsTime()) {
			return -1
		}

		if a.EventTimestamp.AsTime().After(b.EventTimestamp.AsTime()) {
			return 1
		}

		return 0
	}

	if a.EventIndex == nil {
		return -1
	}

	if b.EventIndex == nil {
		return 1
	}

	if *a.EventIndex < *b.EventIndex {
		return -1
	}

	if *a.EventIndex > *b.EventIndex {
		return 1
	}

	return 0
}

func (b *StreamEventBuffer) processTimeoutEvents() {
	for {
		select {
		case <-b.ctx.Done():
			return
		case timedOut := <-b.timedOutEventProducer:
			timer := time.NewTimer(time.Until(timedOut.timeoutAt))

			select {
			case <-b.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				b.mu.Lock()
				for _, event := range timedOut.events {
					stepRunId := uuid.MustParse(event.ResourceId)

					if bufferedEvents, exists := b.stepRunIdToWorkflowEvents[stepRunId]; exists {
						for _, e := range bufferedEvents {
							select {
							case b.eventsChan <- e:
								b.lastStreamTime = time.Now()
							case <-b.ctx.Done():
								b.mu.Unlock()
								return
							}
						}

						delete(b.stepRunIdToWorkflowEvents, stepRunId)
						delete(b.stepRunIdToLastSeenTime, stepRunId)
						b.stepRunIdToExpectedIndex[stepRunId] = -1
					}
				}
				b.mu.Unlock()
			}
		}
	}
}

func (b *StreamEventBuffer) Events() <-chan *contracts.WorkflowEvent {
	return b.eventsChan
}

// Close stops the buffer's background goroutines. The channels are deliberately not
// closed: in-flight AddEvent/timeout sends race a close (send on a closed channel
// panics even inside a select), and every sender and consumer already exits via
// context cancellation.
func (b *StreamEventBuffer) Close() {
	b.cancel()
}

func (b *StreamEventBuffer) sendEventLocked(event *contracts.WorkflowEvent) bool {
	select {
	case b.eventsChan <- event:
		return true
	case <-b.ctx.Done():
		return false
	}
}

func (b *StreamEventBuffer) bufferedStreamCountLocked() int {
	n := 0
	for _, events := range b.stepRunIdToWorkflowEvents {
		n += len(events)
	}
	return n
}

func (b *StreamEventBuffer) flushBufferedStreamEventsLocked() {
	for stepRunId, events := range b.stepRunIdToWorkflowEvents {
		if len(events) == 0 {
			continue
		}

		slices.SortFunc(events, sortByEventIndex)

		for _, e := range events {
			if !b.sendEventLocked(e) {
				return
			}
		}

		delete(b.stepRunIdToWorkflowEvents, stepRunId)
		delete(b.stepRunIdToLastSeenTime, stepRunId)
		b.stepRunIdToExpectedIndex[stepRunId] = -1
	}
}

func (b *StreamEventBuffer) hangupDrainLoop() {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.maybeReleaseHangup()
		}
	}
}

func (b *StreamEventBuffer) maybeReleaseHangup() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.pendingHangup == nil {
		return
	}

	now := time.Now()
	sinceHangup := now.Sub(b.hangupReceivedAt)
	bufferEmpty := b.bufferedStreamCountLocked() == 0

	if !bufferEmpty {
		if sinceHangup < b.hangupMaxWait {
			return
		}
	} else {
		anchor := b.hangupReceivedAt
		if !b.lastStreamTime.IsZero() && b.lastStreamTime.After(b.hangupReceivedAt) {
			anchor = b.lastStreamTime
		}

		if now.Sub(anchor) < b.hangupQuietPeriod && sinceHangup < b.hangupMaxWait {
			return
		}
	}

	b.flushBufferedStreamEventsLocked()
	hangup := b.pendingHangup
	b.pendingHangup = nil
	b.sendEventLocked(hangup)
}

func (b *StreamEventBuffer) periodicCleanup() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			now := time.Now()

			for stepRunId, completionTime := range b.stepRunIdToCompletionTime {
				if now.Sub(completionTime) > b.gracePeriod {
					// flush leftovers instead of discarding them: buffered
					// events here are real chunks the client never saw
					if events, exists := b.stepRunIdToWorkflowEvents[stepRunId]; exists && len(events) > 0 {
						slices.SortFunc(events, sortByEventIndex)

						for _, e := range events {
							if !b.sendEventLocked(e) {
								b.mu.Unlock()
								return
							}
						}
					}

					delete(b.stepRunIdToWorkflowEvents, stepRunId)
					delete(b.stepRunIdToExpectedIndex, stepRunId)
					delete(b.stepRunIdToLastSeenTime, stepRunId)
					delete(b.stepRunIdToCompletionTime, stepRunId)
				}
			}

			b.mu.Unlock()
		}
	}
}

func (b *StreamEventBuffer) AddEvent(event *contracts.WorkflowEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now()

	if isWorkflowRunHangup(event) {
		if b.pendingHangup == nil {
			b.pendingHangup = event
			b.hangupReceivedAt = now
		}
		return
	}

	stepRunId := uuid.MustParse(event.ResourceId)

	if event.ResourceType != contracts.ResourceType_RESOURCE_TYPE_STEP_RUN ||
		event.EventType != contracts.ResourceEventType_RESOURCE_EVENT_TYPE_STREAM {

		if isTerminalEvent(event) {
			// The terminal event can leapfrog late stream chunks (they ride
			// separate per-msgId flush buffers), so don't flush buffered
			// chunks past a hole here and don't reset the expected index:
			// the straggler usually arrives moments later, fills the hole,
			// and the buffer drains in order. The hangup drain (which holds
			// the hangup until buffers are empty) and periodicCleanup (which
			// flushes leftovers after the grace period) cover chunks that
			// never arrive.
			b.stepRunIdToCompletionTime[stepRunId] = now
		}

		select {
		case b.eventsChan <- event:
		case <-b.ctx.Done():
			return
		}
		return
	}

	b.stepRunIdToLastSeenTime[stepRunId] = now
	b.lastStreamTime = now

	if _, exists := b.stepRunIdToExpectedIndex[stepRunId]; !exists {
		// IMPORTANT: Events are zero-indexed
		b.stepRunIdToExpectedIndex[stepRunId] = 0
	}

	// If EventIndex is nil, don't buffer - just release the event immediately
	if event.EventIndex == nil {
		select {
		case b.eventsChan <- event:
		case <-b.ctx.Done():
			return
		}
		return
	}

	expectedIndex := b.stepRunIdToExpectedIndex[stepRunId]

	// IMPORTANT: if expected index is -1, it means we're starting fresh after a timeout
	if expectedIndex == -1 && event.EventIndex != nil {
		b.stepRunIdToExpectedIndex[stepRunId] = *event.EventIndex
		expectedIndex = *event.EventIndex
	}

	// For stream events: if this event is the next expected one, send it immediately
	// Only buffer if it's out of order
	if *event.EventIndex == expectedIndex {
		if bufferedEvents, exists := b.stepRunIdToWorkflowEvents[stepRunId]; exists && len(bufferedEvents) > 0 {
			b.stepRunIdToWorkflowEvents[stepRunId] = append(bufferedEvents, event)
			slices.SortFunc(b.stepRunIdToWorkflowEvents[stepRunId], sortByEventIndex)

			b.sendReadyEvents(stepRunId)
		} else {
			b.stepRunIdToExpectedIndex[stepRunId] = expectedIndex + 1
			select {
			case b.eventsChan <- event:
			case <-b.ctx.Done():
				return
			}
		}
		return
	}

	if _, exists := b.stepRunIdToWorkflowEvents[stepRunId]; !exists {
		b.stepRunIdToWorkflowEvents[stepRunId] = make([]*contracts.WorkflowEvent, 0)
	}

	b.stepRunIdToWorkflowEvents[stepRunId] = append(b.stepRunIdToWorkflowEvents[stepRunId], event)
	slices.SortFunc(b.stepRunIdToWorkflowEvents[stepRunId], sortByEventIndex)

	b.sendReadyEvents(stepRunId)

	b.scheduleTimeoutIfNeeded(stepRunId, now)
}

func (b *StreamEventBuffer) scheduleTimeoutIfNeeded(stepRunId uuid.UUID, eventTime time.Time) {
	if events, exists := b.stepRunIdToWorkflowEvents[stepRunId]; exists && len(events) > 0 {
		timeoutAt := eventTime.Add(b.timeoutDuration)

		newTimeout := timeoutEvent{
			events:    append([]*contracts.WorkflowEvent{}, events...),
			timeoutAt: timeoutAt,
		}

		select {
		case b.timedOutEventProducer <- newTimeout:
		case <-b.ctx.Done():
			return
		default:
			// If the channel is full, we skip this timeout scheduling
		}
	}
}

func (b *StreamEventBuffer) sendReadyEvents(stepRunId uuid.UUID) {
	events := b.stepRunIdToWorkflowEvents[stepRunId]
	expectedIdx := b.stepRunIdToExpectedIndex[stepRunId]

	for len(events) > 0 && events[0].EventIndex != nil && *events[0].EventIndex == expectedIdx {
		select {
		case b.eventsChan <- events[0]:
		case <-b.ctx.Done():
			return
		}
		events = events[1:]
		expectedIdx++
	}

	if len(events) == 0 {
		// delete rather than store an empty slice: processTimeoutEvents treats a present
		// entry as "events still buffered" and would reset the expected index
		delete(b.stepRunIdToWorkflowEvents, stepRunId)
	} else {
		b.stepRunIdToWorkflowEvents[stepRunId] = events
	}

	b.stepRunIdToExpectedIndex[stepRunId] = expectedIdx
}

// subscribeToWorkflowRunsV1 runs a SubscribeToWorkflowRuns session over the two halves of the
// stream: receive yields the client's subscriptions (io.EOF or a Canceled code when the client
// is done), sender takes the run events. It is shared by the gRPC handler and the channel-backed
// RegisterRunStream.
func (s *DispatcherImpl) subscribeToWorkflowRunsV1(
	ctx context.Context,
	receive func() (*contracts.SubscribeToWorkflowRunsRequest, error),
	sender *rpcstream.Sender[contracts.WorkflowRunEvent],
) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	s.l.Debug().Ctx(ctx).Msgf("Received subscribe request for tenant: %s", tenantId)

	acks := &workflowRunAcks{
		acks: make(map[uuid.UUID]bool),
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := s.streamSessions.Register(cancel)
	defer deregister()

	wg := sync.WaitGroup{}
	sendMu := sync.Mutex{}
	ringIndex := 0
	ringMu := sync.Mutex{}

	sendEvent := func(ctx context.Context, e *contracts.WorkflowRunEvent) error {
		_, sendEventSpan := telemetry.NewSpan(ctx, "subscribe_to_workflow_runs_v1.send_event")
		defer sendEventSpan.End()

		results := s.cleanResults(e.Results)

		if results == nil {
			s.l.Warn().Ctx(ctx).Msgf("results size for workflow run %s exceeds 3MB and cannot be reduced", e.WorkflowRunId)
			e.Results = nil
		}

		sendMu.Lock()
		defer sendMu.Unlock()

		workflowRunId, err := uuid.Parse(e.WorkflowRunId)

		if err != nil {
			s.l.Error().Ctx(ctx).Err(err).Msgf("could not parse workflow run id %s", e.WorkflowRunId)
			return err
		}

		// only send if it has not been concurrently sent by another process
		shouldSend := acks.hasWorkflowRun(workflowRunId) && s.mayReadRun(ctx, tenantId, workflowRunId)

		if shouldSend {
			err := sender.Send(e)

			if err != nil {
				s.l.Error().Ctx(ctx).Err(err).Msgf("could not send workflow event for run %s", e.WorkflowRunId)
				return err
			}
		}

		acks.ackWorkflowRun(workflowRunId)

		return nil
	}

	iter := func(workflowRunIds []uuid.UUID) error {
		if len(workflowRunIds) == 0 {
			return nil
		}

		iterCtx, iterSpan := telemetry.NewSpan(ctx, "subscribe_to_workflow_runs_v1.iter")
		defer iterSpan.End()

		bufferSize := s.workflowRunBufferSize

		if len(workflowRunIds) > bufferSize {
			ringMu.Lock()

			start := ringIndex % len(workflowRunIds)

			if start+bufferSize <= len(workflowRunIds) {
				workflowRunIds = workflowRunIds[start : start+bufferSize]
				ringIndex = start + bufferSize
			} else {
				end := (start + bufferSize) % len(workflowRunIds)
				workflowRunIds = append(workflowRunIds[start:], workflowRunIds[:end]...)
				ringIndex = end
			}

			if ringIndex >= len(workflowRunIds) {
				ringIndex = 0
			}

			ringMu.Unlock()
		}

		start := time.Now()

		finalizedWorkflowRuns, err := s.repov1.Tasks().ListFinalizedWorkflowRuns(iterCtx, tenantId, workflowRunIds)

		if err != nil {
			logger.ShutdownAware(ctx, s.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not list finalized workflow runs")

			return err
		}

		events, err := s.taskEventsToWorkflowRunEvent(iterCtx, tenantId, finalizedWorkflowRuns)

		// Release the reference to finalizedWorkflowRuns so GC can reclaim the large
		// payload byte slices while we're sending events (which can be slow due to
		// sendMu serialization). The event data has already been copied to strings.
		finalizedWorkflowRuns = nil // nolint: ineffassign

		if err != nil {
			logger.ShutdownAware(ctx, s.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not convert task events to workflow run events")

			return err
		}

		if time.Since(start) > 100*time.Millisecond {
			s.l.Warn().Ctx(ctx).Msgf("list finalized workflow runs for %d workflows took %s", len(workflowRunIds), time.Since(start))
		}

		for _, event := range events {
			err := sendEvent(iterCtx, event)

			if err != nil {
				return err
			}
		}

		return nil
	}

	f := func(msg *msgqueue.Message) error {
		wg.Add(1)
		defer wg.Done()

		if matchedWorkflowRunIds, ok := isMatchingWorkflowRunV1(msg, acks); ok {
			if err := iter(matchedWorkflowRunIds); err != nil {
				logger.ShutdownAware(ctx, s.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not iterate over workflow runs")
			}
		}

		return nil
	}

	// subscribe to the task queue for the tenant
	cleanupQueue, err := s.sharedNonBufferedReaderv1.Subscribe(tenantId, f)

	if err != nil {
		return err
	}

	// start a new goroutine to handle client-side streaming
	go func() {
		for {
			req, err := receive()

			if err != nil {
				cancel()
				if errors.Is(err, io.EOF) || connect.CodeOf(err) == connect.CodeCanceled {
					return
				}

				s.l.Error().Ctx(ctx).Err(err).Msg("could not receive message from client")
				return
			}

			workflowRunId, err := uuid.Parse(req.WorkflowRunId)

			if err != nil {
				s.l.Warn().Ctx(ctx).Err(err).Msg("invalid workflow run id")
				continue
			}

			if !s.mayReadRun(ctx, tenantId, workflowRunId) {
				s.l.Warn().Ctx(ctx).Msgf("run token may not subscribe to run %s", workflowRunId)
				continue
			}

			acks.addWorkflowRun(workflowRunId)
		}
	}()

	// new goroutine to poll every second for finished workflow runs which are not ackd
	go func() {
		ticker := time.NewTicker(1 * time.Second)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				workflowRunIds := acks.getNonAckdWorkflowRuns()

				if len(workflowRunIds) == 0 {
					continue
				}

				if err := iter(workflowRunIds); err != nil {
					logger.ShutdownAware(ctx, s.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not iterate over workflow runs")
				}
			}
		}
	}()

	<-ctx.Done()

	if err := cleanupQueue(); err != nil {
		return fmt.Errorf("could not cleanup queue: %w", err)
	}

	waitFor(&wg, 60*time.Second, s.l)

	return nil
}

func (s *DispatcherImpl) taskEventsToWorkflowRunEvent(ctx context.Context, tenantId uuid.UUID, finalizedWorkflowRuns []*v1.ListFinalizedWorkflowRunsResponse) ([]*contracts.WorkflowRunEvent, error) {
	res := make([]*contracts.WorkflowRunEvent, 0)

	leafResult := func(event *v1.TaskOutputEvent) *contracts.StepRunResult {
		switch event.EventType {
		case sqlcv1.V1TaskEventTypeCOMPLETED:
			out := string(event.Output)
			return &contracts.StepRunResult{
				TaskRunExternalId: event.TaskExternalId.String(),
				TaskName:          event.StepReadableID,
				JobRunId:          event.TaskExternalId.String(),
				Output:            &out,
			}
		case sqlcv1.V1TaskEventTypeFAILED:
			return &contracts.StepRunResult{
				TaskRunExternalId: event.TaskExternalId.String(),
				TaskName:          event.StepReadableID,
				JobRunId:          event.TaskExternalId.String(),
				Error:             &event.ErrorMessage,
			}
		case sqlcv1.V1TaskEventTypeCANCELLED:
			//FIXME: this should be more specific for schedule timeouts
			return &contracts.StepRunResult{
				TaskRunExternalId: event.TaskExternalId.String(),
				TaskName:          event.StepReadableID,
				JobRunId:          event.TaskExternalId.String(),
				Error:             &event.ErrorMessage,
			}
		case sqlcv1.V1TaskEventTypeSIGNALCREATED, sqlcv1.V1TaskEventTypeSIGNALCOMPLETED:
			return nil
		}
		return nil
	}

	for _, wr := range finalizedWorkflowRuns {
		status := contracts.WorkflowRunEventType_WORKFLOW_RUN_EVENT_TYPE_FINISHED
		stepRunResults := make([]*contracts.StepRunResult, 0)

		for _, event := range wr.OutputEvents {
			if event.IsDagOrchestrator {
				if event.EventType == sqlcv1.V1TaskEventTypeCOMPLETED {
					var stepOutputs map[string]json.RawMessage
					if err := json.Unmarshal(event.Output, &stepOutputs); err == nil {
						for stepName, stepOutput := range stepOutputs {
							out := string(stepOutput)
							stepRunResults = append(stepRunResults, &contracts.StepRunResult{
								TaskRunExternalId: event.TaskExternalId.String(),
								TaskName:          stepName,
								JobRunId:          event.TaskExternalId.String(),
								Output:            &out,
							})
						}
						continue
					}
				} else {
					childEvents, err := s.repov1.Tasks().ListDurableOrchestratorChildOutputEvents(ctx, tenantId, event.TaskExternalId)
					if err != nil {
						return nil, fmt.Errorf("failed to list orchestrator child output events: %w", err)
					}

					if len(childEvents) > 0 {
						for _, ce := range childEvents {
							if r := leafResult(ce); r != nil {
								stepRunResults = append(stepRunResults, r)
							}
						}
						continue
					}
				}
			}

			if r := leafResult(event); r != nil {
				stepRunResults = append(stepRunResults, r)
			}
		}

		res = append(res, &contracts.WorkflowRunEvent{
			WorkflowRunId:  wr.WorkflowRunId.String(),
			EventType:      status,
			EventTimestamp: timestamppb.New(time.Now()),
			Results:        stepRunResults,
		})
	}

	return res, nil
}

func (s *DispatcherImpl) sendStepActionEventV1(ctx context.Context, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	// if there's no retry count, we need to read it from the task, so we can't skip the cache
	skipCache := request.RetryCount == nil

	taskExternalId, err := uuid.Parse(request.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s: %v", request.TaskRunExternalId, err))
	}

	task, err := s.repov1.Tasks().GetTaskByExternalId(ctx, tenant.ID, taskExternalId, skipCache)

	if err != nil {
		return nil, fmt.Errorf("failed to get task %s: %w", request.TaskRunExternalId, err)
	}

	retryCount := task.RetryCount

	if request.RetryCount != nil {
		retryCount = *request.RetryCount
	} else {
		s.l.Warn().Ctx(ctx).Msg("retry count is nil, using task's current retry count")
	}

	if request.EventType == contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED {
		if validationErr := v1.ValidateJSONB([]byte(request.EventPayload), "taskOutput"); validationErr != nil {
			request.EventPayload = validationErr.Error()
			request.EventType = contracts.StepActionEventType_STEP_EVENT_TYPE_FAILED
		}
	}

	if request.EventType == contracts.StepActionEventType_STEP_EVENT_TYPE_FAILED {
		if isValidUnicode := v1.IsUnicodeValid([]byte(request.EventPayload)); !isValidUnicode {
			request.EventPayload = "error message contains invalid null character \\u0000. you likely need to either escape the character or strip it out of the error. this generally is the result of an LLM producing this unicode sequence in its output."
		}
	}

	var durableInvCount int32

	if task.IsDurable {
		invocationCounts, err := s.repov1.DurableEvents().GetDurableTaskInvocationCounts(ctx, tenant.ID, []v1.IdInsertedAt{
			{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()},
		})
		if err == nil {
			if count, ok := invocationCounts[v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()}]; ok && count != nil {
				durableInvCount = *count
			}
		}
	}

	switch request.EventType {
	case contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED:
		return s.handleTaskStarted(ctx, task, retryCount, durableInvCount, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_ACKNOWLEDGED:
		// TODO: IMPLEMENT
		tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
		return &contracts.ActionEventResponse{
			TenantId: tenant.ID.String(),
			WorkerId: request.WorkerId,
		}, nil
	case contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED:
		return s.handleTaskCompleted(ctx, task, retryCount, durableInvCount, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_FAILED:
		return s.handleTaskFailed(ctx, task, retryCount, durableInvCount, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_CANCELLED:
		return s.handleTaskCancelledEvent(ctx, task, retryCount, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_UNKNOWN:
	}

	return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s", request.TaskRunExternalId))
}

// sendTaskMessage hands a worker task event to the task controller's handlers: in-process through the
// direct task writer, or over the durable task queue when direct writes are turned off.
func (s *DispatcherImpl) sendTaskMessage(ctx context.Context, msg *msgqueue.Message) error {
	if s.directTaskWriter == nil {
		return s.mqv1.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg)
	}

	return s.directTaskWriter.Write(ctx, msg)
}

// sendTaskMessages sends messages for disjoint sets of tasks at once. Each direct write waits for its
// own flush, so sending them one after the other would make the caller wait for the sum.
func (s *DispatcherImpl) sendTaskMessages(ctx context.Context, msgs ...*msgqueue.Message) error {
	var sends errgroup.Group

	for _, msg := range msgs {
		sends.Go(func() error { return s.sendTaskMessage(ctx, msg) })
	}

	return sends.Wait()
}

// sendTenantTaskMessage is sendTaskMessage for events that the tenant's workflow-run streams also
// consume.
func (s *DispatcherImpl) sendTenantTaskMessage(ctx context.Context, msg *msgqueue.Message) error {
	if s.directTaskWriter == nil {
		return msgqueue.PubTenantMessage(ctx, s.l, s.mqv1, s.pubsub, msgqueue.TASK_PROCESSING_QUEUE, msg)
	}

	if err := s.directTaskWriter.Write(ctx, msg); err != nil {
		return err
	}

	// The event is already applied, so a failed stream publish is logged rather than returned, the same
	// way it is when the event goes over the task queue. The publish is detached from the RPC: the worker
	// may have gone while the event was applied, and the stream should still hear about it.
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), msgqueue.PUB_TIMEOUT)
	defer cancel()

	if err := msgqueue.PubTenantMessage(pubCtx, s.l, s.mqv1, s.pubsub, nil, msg); err != nil {
		s.l.Warn().Ctx(ctx).Err(err).Str("message_id", msg.ID).Msg("could not publish message to tenant stream")
	}

	return nil
}

// sendAckedTaskMessage sends a task-acked event without waiting for it to be applied, since the worker's
// STARTED event doesn't wait on it either way. Acks the direct writer has no slot for go through the
// publish buffer, which batches them and pushes back on the caller when the queue falls behind.
func (s *DispatcherImpl) sendAckedTaskMessage(ctx context.Context, msg *msgqueue.Message) error {
	if s.directTaskWriter != nil && s.directTaskWriter.TryWriteAsync(ctx, msg) {
		return nil
	}

	return s.pubBuffer.Pub(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg, false)
}

// handleTaskCancelledEvent processes a worker/operator-reported cancellation for a single
// task by publishing the same MsgIDCancelTasks message the batch path
// (handleBatchTaskCancelled) publishes, so the task cancellation state machine (owned by the
// tasks controller) runs identically regardless of which RPC reported it.
func (s *DispatcherImpl) handleTaskCancelledEvent(inputCtx context.Context, task *sqlcv1.FlattenExternalIdsRow, retryCount int32, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := inputCtx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCancelTasks,
		false,
		true,
		tasktypes.CancelTasksPayload{
			Tasks: []v1.TaskIdInsertedAtRetryCount{
				{
					Id:         task.ID,
					InsertedAt: task.InsertedAt,
					RetryCount: retryCount,
				},
			},
		},
	)

	if err != nil {
		return nil, err
	}

	// The cancel handler does no database work, it only publishes MsgIDTaskCancelled to the task
	// queue, so a direct write would hold a slot just to publish there anyway.
	if err := s.mqv1.SendMessage(inputCtx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, err
	}

	return &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}, nil
}

func (s *DispatcherImpl) handleTaskStarted(inputCtx context.Context, task *sqlcv1.FlattenExternalIdsRow, retryCount, durableInvocationCount int32, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := inputCtx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	ackedMsg, err := tasktypes.AckedTaskMessage(tenantId, task.ID, task.InsertedAt, retryCount)

	if err != nil {
		return nil, err
	}

	if err := s.sendAckedTaskMessage(inputCtx, ackedMsg); err != nil {
		return nil, fmt.Errorf("could not publish acked message for task %d: %w", task.ID, err)
	}

	msg, err := tasktypes.MonitoringEventMessageFromActionEvent(
		tenantId,
		task.ID,
		retryCount,
		durableInvocationCount,
		request,
		nil,
	)

	if err != nil {
		return nil, err
	}

	err = s.pubBuffer.Pub(inputCtx, msgqueue.OLAP_QUEUE, msg, false)

	if err != nil {
		return nil, err
	}

	return &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}, nil
}

// newOutputPayloadReferenceId returns the id the task controller stores a completion's payload under
// and the OLAP event points at. It is nil while OLAP still keeps its own copy of every task output,
// and for an empty output, which the payload store never stores and so could never be found by reference.
func (s *DispatcherImpl) newOutputPayloadReferenceId(output string) *uuid.UUID {
	if !s.repov1.Payloads().PayloadConsolidationEnabled() || v1.NewPayload[v1.TaskOutputShape]([]byte(output)).IsEmpty() {
		return nil
	}

	referenceId := v1.NewPayloadReferenceId()

	return &referenceId
}

func (s *DispatcherImpl) handleTaskCompleted(inputCtx context.Context, task *sqlcv1.FlattenExternalIdsRow, retryCount int32, durableInvocationCount int32, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	ctx := inputCtx
	tenant := inputCtx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	// if request.RetryCount == nil {
	// 	return nil, fmt.Errorf("retry count is required in v2")
	// }

	outputPayloadReferenceId := s.newOutputPayloadReferenceId(request.EventPayload)

	msg, err := tasktypes.CompletedTaskMessage(
		tenantId,
		task.ID,
		task.InsertedAt,
		task.ExternalID,
		task.WorkflowRunID,
		retryCount,
		[]byte(request.EventPayload),
		outputPayloadReferenceId,
	)

	if err != nil {
		return nil, err
	}

	err = s.sendTenantTaskMessage(inputCtx, msg)

	if err != nil {
		return nil, err
	}

	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	olapMsg, err := tasktypes.MonitoringEventMessageFromActionEvent(
		tenantId,
		task.ID,
		retryCount,
		durableInvocationCount,
		request,
		outputPayloadReferenceId,
	)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
		return resp, nil
	}

	err = s.pubBuffer.Pub(inputCtx, msgqueue.OLAP_QUEUE, olapMsg, false)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Msg("could not publish monitoring event message")
		return resp, nil
	}

	return resp, nil
}

func (s *DispatcherImpl) handleTaskFailed(inputCtx context.Context, task *sqlcv1.FlattenExternalIdsRow, retryCount int32, durableInvocationCount int32, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := inputCtx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	shouldNotRetry := false

	if request.ShouldNotRetry != nil {
		shouldNotRetry = *request.ShouldNotRetry
	}

	msg, err := tasktypes.FailedTaskMessage(
		tenantId,
		task.ID,
		task.InsertedAt,
		task.ExternalID,
		task.WorkflowRunID,
		retryCount,
		true,
		request.EventPayload,
		shouldNotRetry,
		request.RetryAfterMs,
	)

	if err != nil {
		return nil, err
	}

	err = s.sendTenantTaskMessage(inputCtx, msg)

	if err != nil {
		return nil, err
	}

	return &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}, nil
}

// CancelTaskWithReason reports a cancelled task with a custom cancellation reason on behalf of
// an engine-internal operator (operator.TaskEventWriter). It is not a gRPC handler: the tenant
// is an argument, not the one the auth middleware puts on a request context.
func (d *DispatcherImpl) CancelTaskWithReason(ctx context.Context, tenantId uuid.UUID, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	taskExternalId, err := uuid.Parse(request.TaskRunExternalId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s: %v", request.TaskRunExternalId, err))
	}

	task, err := d.repov1.Tasks().GetTaskByExternalId(ctx, tenantId, taskExternalId, false)
	if err != nil {
		return nil, fmt.Errorf("could not get task %s: %w", request.TaskRunExternalId, err)
	}

	retryCount := task.RetryCount
	if request.RetryCount != nil {
		retryCount = *request.RetryCount
	}

	msg, err := tasktypes.CancelledTaskMessage(
		tenantId,
		task.ID,
		task.InsertedAt,
		task.ExternalID,
		task.WorkflowRunID,
		retryCount,
		enums.V1EventTypeOlapCANCELLED,
		request.EventPayload,
		false,
	)
	if err != nil {
		return nil, err
	}

	if err := d.mqv1.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, err
	}

	return &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}, nil
}

// sendBatchActionEventV1 reports a single lifecycle event (STARTED, COMPLETED, FAILED, or CANCELLED)
// for every task in a batch in one call. It resolves all task external ids in bulk and then feeds the
// same per-kind message payloads/queues that the single-task handlers (handleTaskStarted,
// handleTaskCompleted, handleTaskFailed, and the CancelTasks flow) already use.
func (s *DispatcherImpl) sendBatchActionEventV1(ctx context.Context, request *contracts.BatchActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	if len(request.Items) == 0 {
		return resp, nil
	}

	externalIds := make([]uuid.UUID, 0, len(request.Items))
	itemsByExternalId := make(map[uuid.UUID]*contracts.BatchActionEventItem, len(request.Items))

	for _, item := range request.Items {
		id, err := uuid.Parse(item.TaskRunExternalId)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s: %v", item.TaskRunExternalId, err))
		}

		externalIds = append(externalIds, id)
		itemsByExternalId[id] = item
	}

	tasks, err := s.repov1.Tasks().FlattenExternalIds(ctx, tenantId, externalIds)

	if err != nil {
		return nil, err
	}

	switch request.EventType {
	case contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED:
		return s.handleBatchTaskStarted(ctx, tenantId, tasks, itemsByExternalId, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED:
		return s.handleBatchTaskCompleted(ctx, tenantId, tasks, itemsByExternalId, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_FAILED:
		return s.handleBatchTaskFailed(ctx, tenantId, tasks, itemsByExternalId, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_CANCELLED:
		return s.handleBatchTaskCancelled(ctx, tenantId, tasks, request)
	case contracts.StepActionEventType_STEP_EVENT_TYPE_UNKNOWN, contracts.StepActionEventType_STEP_EVENT_TYPE_ACKNOWLEDGED:
	}

	return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid batch action event type %s", request.EventType))
}

func (s *DispatcherImpl) handleBatchTaskStarted(
	inputCtx context.Context,
	tenantId uuid.UUID,
	tasks []*sqlcv1.FlattenExternalIdsRow,
	itemsByExternalId map[uuid.UUID]*contracts.BatchActionEventItem,
	request *contracts.BatchActionEvent,
) (*contracts.ActionEventResponse, error) {
	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	idInsertedAts := make([]v1.IdInsertedAt, 0, len(tasks))

	for _, task := range tasks {
		if !task.IsDurable {
			continue
		}

		idInsertedAts = append(idInsertedAts, v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()})
	}

	var durableInvocationCounts map[v1.IdInsertedAt]*int32

	if len(idInsertedAts) > 0 {
		durableInvocationCounts, _ = s.repov1.DurableEvents().GetDurableTaskInvocationCounts(inputCtx, tenantId, idInsertedAts)

		// intentionally swallow the error and continue
	}

	var workerId *uuid.UUID

	if parsedId, uuidErr := uuid.Parse(request.WorkerId); uuidErr == nil {
		workerId = &parsedId
	}

	payloads := make([]tasktypes.CreateMonitoringEventPayload, 0, len(tasks))
	ackedTasks := make([]v1.TaskIdInsertedAtRetryCount, 0, len(tasks))

	for _, task := range tasks {
		item, ok := itemsByExternalId[task.ExternalID]

		if !ok {
			continue
		}

		retryCount := task.RetryCount

		if item.RetryCount != nil {
			retryCount = *item.RetryCount
		}

		var durableInvocationCount int32

		if count, ok := durableInvocationCounts[v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()}]; ok && count != nil {
			durableInvocationCount = *count
		}

		ackedTasks = append(ackedTasks, v1.TaskIdInsertedAtRetryCount{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: retryCount,
		})

		payloads = append(payloads, tasktypes.CreateMonitoringEventPayload{
			TaskId:                 task.ID,
			RetryCount:             retryCount,
			DurableInvocationCount: durableInvocationCount,
			WorkerId:               workerId,
			EventType:              enums.V1EventTypeOlapSTARTED,
			EventTimestamp:         request.EventTimestamp.AsTime(),
			EventPayload:           item.EventPayload,
		})
	}

	if len(payloads) == 0 {
		return resp, nil
	}

	ackedMsg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDTaskAcked,
		false,
		true,
		ackedTasks...,
	)

	if err != nil {
		return nil, err
	}

	if err := s.sendAckedTaskMessage(inputCtx, ackedMsg); err != nil {
		return nil, fmt.Errorf("could not publish acked message for batch tasks: %w", err)
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCreateMonitoringEvent,
		false,
		true,
		payloads...,
	)

	if err != nil {
		return nil, err
	}

	if err := s.pubBuffer.Pub(inputCtx, msgqueue.OLAP_QUEUE, msg, false); err != nil {
		return nil, err
	}

	return resp, nil
}

// handleBatchTaskCompleted mirrors handleTaskCompleted for a whole batch: it validates each item's
// output payload (downgrading individual items to FAILED on invalid JSON, exactly like
// sendStepActionEventV1 does for a single task), then sends at most one bulk MsgIDTaskCompleted
// message, at most one bulk MsgIDTaskFailed message for any downgraded items, and one bulk OLAP
// monitoring event message covering every item.
func (s *DispatcherImpl) handleBatchTaskCompleted(
	inputCtx context.Context,
	tenantId uuid.UUID,
	tasks []*sqlcv1.FlattenExternalIdsRow,
	itemsByExternalId map[uuid.UUID]*contracts.BatchActionEventItem,
	request *contracts.BatchActionEvent,
) (*contracts.ActionEventResponse, error) {
	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	idInsertedAts := make([]v1.IdInsertedAt, 0, len(tasks))

	for _, task := range tasks {
		if !task.IsDurable {
			continue
		}

		idInsertedAts = append(idInsertedAts, v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()})
	}

	var durableInvocationCounts map[v1.IdInsertedAt]*int32

	if len(idInsertedAts) > 0 {
		durableInvocationCounts, _ = s.repov1.DurableEvents().GetDurableTaskInvocationCounts(inputCtx, tenantId, idInsertedAts)

		// intentionally swallow the error and continue
	}

	var workerId *uuid.UUID

	if parsedId, uuidErr := uuid.Parse(request.WorkerId); uuidErr == nil {
		workerId = &parsedId
	}

	completedPayloads := make([]tasktypes.CompletedTaskPayload, 0, len(tasks))
	failedPayloads := make([]tasktypes.FailedTaskPayload, 0)
	olapPayloads := make([]tasktypes.CreateMonitoringEventPayload, 0, len(tasks))

	for _, task := range tasks {
		item, ok := itemsByExternalId[task.ExternalID]

		if !ok {
			continue
		}

		retryCount := task.RetryCount

		if item.RetryCount != nil {
			retryCount = *item.RetryCount
		}

		eventPayload := item.EventPayload
		olapEventType := enums.V1EventTypeOlapFINISHED

		var outputPayloadReferenceId *uuid.UUID

		if validationErr := v1.ValidateJSONB([]byte(eventPayload), "taskOutput"); validationErr != nil {
			eventPayload = validationErr.Error()
			olapEventType = enums.V1EventTypeOlapFAILED

			failedPayloads = append(failedPayloads, tasktypes.FailedTaskPayload{
				TaskId:        task.ID,
				InsertedAt:    task.InsertedAt,
				ExternalId:    task.ExternalID,
				WorkflowRunId: task.WorkflowRunID,
				RetryCount:    retryCount,
				IsAppError:    true,
				ErrorMsg:      eventPayload,
			})
		} else {
			outputPayloadReferenceId = s.newOutputPayloadReferenceId(item.EventPayload)

			if outputPayloadReferenceId != nil {
				eventPayload = ""
			}

			completedPayloads = append(completedPayloads, tasktypes.CompletedTaskPayload{
				TaskId:             task.ID,
				InsertedAt:         task.InsertedAt,
				ExternalId:         task.ExternalID,
				WorkflowRunId:      task.WorkflowRunID,
				RetryCount:         retryCount,
				Output:             []byte(item.EventPayload),
				PayloadReferenceId: outputPayloadReferenceId,
			})
		}

		var durableInvocationCount int32

		if count, ok := durableInvocationCounts[v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()}]; ok && count != nil {
			durableInvocationCount = *count
		}

		olapPayloads = append(olapPayloads, tasktypes.CreateMonitoringEventPayload{
			TaskId:                 task.ID,
			RetryCount:             retryCount,
			DurableInvocationCount: durableInvocationCount,
			WorkerId:               workerId,
			EventType:              olapEventType,
			EventTimestamp:         request.EventTimestamp.AsTime(),
			EventPayload:           eventPayload,
			PayloadReferenceId:     outputPayloadReferenceId,
		})
	}

	var parts []*msgqueue.Message

	if len(completedPayloads) > 0 {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDTaskCompleted,
			false,
			true,
			completedPayloads...,
		)

		if err != nil {
			return nil, err
		}

		parts = append(parts, msg)
	}

	if len(failedPayloads) > 0 {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDTaskFailed,
			false,
			true,
			failedPayloads...,
		)

		if err != nil {
			return nil, err
		}

		parts = append(parts, msg)
	}

	if err := s.sendTaskMessages(inputCtx, parts...); err != nil {
		return nil, err
	}

	if len(olapPayloads) > 0 {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDCreateMonitoringEvent,
			false,
			true,
			olapPayloads...,
		)

		if err != nil {
			return nil, err
		}

		// The task writes are already applied, and failing the RPC would make the worker resend them and
		// write a second COMPLETED event, so a lost monitoring event is only logged, as handleTaskCompleted does.
		if err := s.pubBuffer.Pub(inputCtx, msgqueue.OLAP_QUEUE, msg, false); err != nil {
			s.l.Error().Ctx(inputCtx).Err(err).Msg("could not publish monitoring event message")
		}
	}

	return resp, nil
}

func (s *DispatcherImpl) handleBatchTaskFailed(
	inputCtx context.Context,
	tenantId uuid.UUID,
	tasks []*sqlcv1.FlattenExternalIdsRow,
	itemsByExternalId map[uuid.UUID]*contracts.BatchActionEventItem,
	request *contracts.BatchActionEvent,
) (*contracts.ActionEventResponse, error) {
	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	payloads := make([]tasktypes.FailedTaskPayload, 0, len(tasks))

	for _, task := range tasks {
		item, ok := itemsByExternalId[task.ExternalID]

		if !ok {
			continue
		}

		retryCount := task.RetryCount

		if item.RetryCount != nil {
			retryCount = *item.RetryCount
		}

		shouldNotRetry := false

		if item.ShouldNotRetry != nil {
			shouldNotRetry = *item.ShouldNotRetry
		}

		payloads = append(payloads, tasktypes.FailedTaskPayload{
			TaskId:         task.ID,
			InsertedAt:     task.InsertedAt,
			ExternalId:     task.ExternalID,
			WorkflowRunId:  task.WorkflowRunID,
			RetryCount:     retryCount,
			IsAppError:     true,
			ErrorMsg:       item.EventPayload,
			IsNonRetryable: shouldNotRetry,
			RetryAfterMs:   item.RetryAfterMs,
		})
	}

	if len(payloads) == 0 {
		return resp, nil
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDTaskFailed,
		false,
		true,
		payloads...,
	)

	if err != nil {
		return nil, err
	}

	if err := s.sendTaskMessage(inputCtx, msg); err != nil {
		return nil, err
	}

	return resp, nil
}

func (s *DispatcherImpl) handleBatchTaskCancelled(
	inputCtx context.Context,
	tenantId uuid.UUID,
	tasks []*sqlcv1.FlattenExternalIdsRow,
	request *contracts.BatchActionEvent,
) (*contracts.ActionEventResponse, error) {
	resp := &contracts.ActionEventResponse{
		TenantId: tenantId.String(),
		WorkerId: request.WorkerId,
	}

	tasksToCancel := make([]v1.TaskIdInsertedAtRetryCount, 0, len(tasks))

	for _, task := range tasks {
		tasksToCancel = append(tasksToCancel, v1.TaskIdInsertedAtRetryCount{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: task.RetryCount,
		})
	}

	if len(tasksToCancel) == 0 {
		return resp, nil
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCancelTasks,
		false,
		true,
		tasktypes.CancelTasksPayload{
			Tasks: tasksToCancel,
		},
	)

	if err != nil {
		return nil, err
	}

	// The cancel handler does no database work, it only publishes MsgIDTaskCancelled to the task
	// queue, so a direct write would hold a slot just to publish there anyway.
	if err := s.mqv1.SendMessage(inputCtx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, err
	}

	return resp, nil
}

func (d *DispatcherImpl) refreshTimeoutV1(ctx context.Context, tenant *sqlcv1.Tenant, request *contracts.RefreshTimeoutRequest) (*contracts.RefreshTimeoutResponse, error) {
	tenantId := tenant.ID
	taskExternalId, err := uuid.Parse(request.TaskRunExternalId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s: %v", request.TaskRunExternalId, err))
	}

	opts := v1.RefreshTimeoutBy{
		TaskExternalId:     taskExternalId,
		IncrementTimeoutBy: request.IncrementTimeoutBy,
	}

	if apiErrors, validationErr := d.v.ValidateAPI(opts); validationErr != nil {
		return nil, validationErr
	} else if apiErrors != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", apiErrors.String()))
	}

	increment, err := time.ParseDuration(request.IncrementTimeoutBy)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid increment timeout by %s: %v", request.IncrementTimeoutBy, err))
	}

	key := refreshTimeoutKey{
		tenantId:       tenantId,
		taskExternalId: taskExternalId,
	}
	d.refreshTimeoutBuf.add(key, increment)

	timeoutAt, err, _ := d.refreshTimeoutGroup.Do(key.String(), func() (interface{}, error) {
		return d.flushRefreshTimeout(ctx, key)
	})
	if err != nil {
		return nil, err
	}

	return &contracts.RefreshTimeoutResponse{
		TimeoutAt: timestamppb.New(timeoutAt.(time.Time)),
	}, nil
}

func (d *DispatcherImpl) flushRefreshTimeout(ctx context.Context, key refreshTimeoutKey) (time.Time, error) {
	if !d.refreshTimeoutBuf.shouldFlush(key) {
		if timeoutAt, ok := d.refreshTimeoutBuf.lastTimeout(key); ok {
			d.refreshTimeoutBuf.scheduleTrailingFlush(key, func(k refreshTimeoutKey) {
				flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()

				_, err, _ := d.refreshTimeoutGroup.Do(k.String(), func() (interface{}, error) {
					return d.flushRefreshTimeout(flushCtx, k)
				})
				if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
					d.l.Error().Err(err).Str("key", k.String()).Msg("failed to flush buffered refresh timeout")
				}
			})
			return timeoutAt, nil
		}
	}

	var timeoutAt time.Time

	for {
		sum, ok := d.refreshTimeoutBuf.take(key)
		if !ok {
			if !timeoutAt.IsZero() {
				return timeoutAt, nil
			}
			if cached, ok := d.refreshTimeoutBuf.lastTimeout(key); ok {
				return cached, nil
			}
			return time.Time{}, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", key.taskExternalId))
		}

		taskRuntime, err := d.repov1.Tasks().RefreshTimeoutBy(ctx, key.tenantId, v1.RefreshTimeoutBy{
			TaskExternalId:     key.taskExternalId,
			IncrementTimeoutBy: sum.String(),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Runtime is already gone (completed, cancelled, or timed out).
				return time.Time{}, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", key.taskExternalId))
			}

			// Put the failed sum back so a retry can flush it.
			d.refreshTimeoutBuf.add(key, sum)
			return time.Time{}, err
		}

		timeoutAt = taskRuntime.TimeoutAt.Time
		d.refreshTimeoutBuf.markFlushed(key, timeoutAt)

		msg, err := tasktypes.MonitoringEventMessageFromInternal(
			key.tenantId,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         taskRuntime.TaskID,
				RetryCount:     taskRuntime.RetryCount,
				WorkerId:       taskRuntime.WorkerID,
				EventTimestamp: time.Now(),
				EventType:      enums.V1EventTypeOlapTIMEOUTREFRESHED,
				EventMessage:   fmt.Sprintf("Timeout refreshed by %s", sum.String()),
			},
		)
		if err != nil {
			return time.Time{}, err
		}

		if err := d.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, msg, false); err != nil {
			return time.Time{}, err
		}

		if !d.refreshTimeoutBuf.hasPending(key) {
			return timeoutAt, nil
		}
	}
}

func (d *DispatcherImpl) releaseSlot(ctx context.Context, tenant *sqlcv1.Tenant, request *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	tenantId := tenant.ID
	stepRunId, err := uuid.Parse(request.TaskRunExternalId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s: %v", request.TaskRunExternalId, err))
	}

	releasedSlot, err := d.repov1.Tasks().ReleaseSlot(ctx, tenantId, stepRunId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", stepRunId))
		}

		return nil, err
	}

	workerId := releasedSlot.WorkerID

	// send to the OLAP repository
	msg, err := tasktypes.MonitoringEventMessageFromInternal(
		tenantId,
		tasktypes.CreateMonitoringEventPayload{
			TaskId:         releasedSlot.TaskID,
			RetryCount:     releasedSlot.RetryCount,
			WorkerId:       workerId,
			EventTimestamp: time.Now(),
			EventType:      enums.V1EventTypeOlapSLOTRELEASED,
		},
	)

	if err != nil {
		return nil, err
	}

	err = d.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, msg, false)

	if err != nil {
		return nil, err
	}

	return &contracts.ReleaseSlotResponse{}, nil
}

func (d *DispatcherImpl) restoreEvictedTask(ctx context.Context, tenant *sqlcv1.Tenant, request *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	tenantId := tenant.ID
	taskExternalId, err := uuid.Parse(request.TaskRunExternalId)
	if err != nil {
		return nil, fmt.Errorf("invalid task_run_external_id: %w", err)
	}

	msg, err := tasktypes.DurableRestoreTaskMessage(tenantId, taskExternalId, "Restore via dispatcher RPC")
	if err != nil {
		return nil, err
	}

	err = d.mqv1.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg)
	if err != nil {
		return nil, err
	}

	return &contracts.RestoreEvictedTaskResponse{Requeued: true}, nil
}

func (s *DispatcherImpl) subscribeToWorkflowEventsV1(ctx context.Context, request *contracts.SubscribeToWorkflowEventsRequest, stream *rpcstream.Sender[contracts.WorkflowEvent]) error {
	if request.WorkflowRunId != nil {
		workflowRunId, err := uuid.Parse(*request.WorkflowRunId)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid workflow run id %s: %v", *request.WorkflowRunId, err))
		}

		return s.subscribeToWorkflowEventsByWorkflowRunIdV1(ctx, workflowRunId, stream)
	} else if request.AdditionalMetaKey != nil && request.AdditionalMetaValue != nil {
		return s.subscribeToWorkflowEventsByAdditionalMetaV1(ctx, *request.AdditionalMetaKey, *request.AdditionalMetaValue, stream)
	}

	return connect.NewError(connect.CodeInvalidArgument, errors.New("either workflow run id or additional meta key-value must be provided"))
}

func (s *DispatcherImpl) subscribeToWorkflowEventsByWorkflowRunIdV1(ctx context.Context, workflowRunId uuid.UUID, stream *rpcstream.Sender[contracts.WorkflowEvent]) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := s.streamSessions.Register(cancel)
	defer deregister()

	ctx, span := telemetry.NewSpan(ctx, "subscribe-to-workflow-events-by-run-id")
	defer span.End()
	span.SetAttributes(attribute.String("workflow_run_id", workflowRunId.String()))

	wg := sync.WaitGroup{}
	var mu sync.Mutex     // Mutex to protect activeRunIds
	var sendMu sync.Mutex // Mutex to protect sending messages

	streamBuffer := NewStreamEventBuffer(s.streamEventBufferTimeout)

	// Handle events from the stream buffer
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-streamBuffer.Events():
				if !ok {
					return
				}
				ctx, span := telemetry.NewSpan(ctx, "send-streambuffer-events")
				span.SetAttributes(attribute.String("workflow_run_id", workflowRunId.String()))
				sendMu.Lock()
				err := stream.Send(event)
				sendMu.Unlock()
				span.End()
				if err != nil {
					s.l.Error().Ctx(ctx).Err(err).Msgf("could not send workflow event to client")
					cancel()
					return
				}

				if event.Hangup {
					cancel()
					return
				}
			}
		}
	}()

	f := func(tenantId uuid.UUID, msgId string, payloads [][]byte) error {
		wg.Add(1)
		defer wg.Done()
		ctx, span := telemetry.NewSpan(ctx, "get-workflow-events")
		defer span.End()
		span.SetAttributes(attribute.String("workflow_run_id", workflowRunId.String()))
		events, err := msgsToWorkflowEvent(
			msgId,
			payloads,
			func(events []*contracts.WorkflowEvent) ([]*contracts.WorkflowEvent, error) {
				res := make([]*contracts.WorkflowEvent, 0, len(events))

				for _, e := range events {
					wri, err := uuid.Parse(e.WorkflowRunId)

					if err != nil {
						return nil, err
					}

					if wri != workflowRunId {
						continue
					}

					res = append(res, e)
				}

				return res, nil
			},
			func(events []*contracts.WorkflowEvent) ([]*contracts.WorkflowEvent, error) {
				mu.Lock()
				defer mu.Unlock()

				res := make([]*contracts.WorkflowEvent, 0)

				for _, e := range events {
					if e.WorkflowRunId == "" {
						continue
					}

					isWorkflowRunCompletedEvent := e.ResourceType == contracts.ResourceType_RESOURCE_TYPE_WORKFLOW_RUN &&
						(e.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_COMPLETED || e.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_FAILED || e.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_CANCELLED)

					if isWorkflowRunCompletedEvent {
						e.Hangup = true
					}

					res = append(res, e)
				}

				return res, nil
			})

		if err != nil {
			s.l.Error().Ctx(ctx).Err(err).Msgf("could not convert task to workflow event")
			return nil
		} else if len(events) == 0 {
			return nil
		}

		// send the task to the client
		for _, e := range events {
			streamBuffer.AddEvent(e)
		}

		return nil
	}

	// Bind the tenant fanout before waiting on core so stream chunks published
	// while the run is looked up are not dropped.
	cleanupQueue, err := s.sharedBufferedReaderv1.Subscribe(tenantId, f)

	if err != nil {
		streamBuffer.Close()
		return fmt.Errorf("could not subscribe to shared tenant queue: %w", err)
	}

	defer func() {
		// Close the buffer before unsubscribing so in-flight f callbacks cannot
		// block on a full channel while waitFor waits on those same callbacks.
		streamBuffer.Close()

		if err := cleanupQueue(); err != nil {
			s.l.Error().Ctx(ctx).Err(err).Msg("could not cleanup queue")
		}

		waitFor(&wg, 60*time.Second, s.l)
	}()

	foundWorkflowRun := false

	for retries := 0; retries < 10; retries++ {
		if ctx.Err() != nil {
			return nil
		}

		tasks, err := s.repov1.Tasks().FlattenExternalIds(ctx, tenantId, []uuid.UUID{workflowRunId})

		if err != nil {
			return err
		}

		if len(tasks) == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
			continue
		}

		foundWorkflowRun = true

		finalized, err := s.repov1.Tasks().ListFinalizedWorkflowRuns(ctx, tenantId, []uuid.UUID{workflowRunId})

		if err != nil {
			return err
		}

		var finalizedRun *v1.ListFinalizedWorkflowRunsResponse

		for _, wr := range finalized {
			if wr.WorkflowRunId == workflowRunId {
				finalizedRun = wr
				break
			}
		}

		if finalizedRun != nil {
			eventType := workflowRunEventTypeFromOutputEvents(finalizedRun.OutputEvents)
			span.SetAttributes(attribute.String("workflow_run.status", eventType.String()))

			s.l.Warn().Ctx(ctx).
				Str("workflow_run_id", workflowRunId.String()).
				Str("status", eventType.String()).
				Msg("workflow run already in terminal state, sending hangup")

			streamBuffer.AddEvent(&contracts.WorkflowEvent{
				WorkflowRunId:  workflowRunId.String(),
				ResourceType:   contracts.ResourceType_RESOURCE_TYPE_WORKFLOW_RUN,
				ResourceId:     workflowRunId.String(),
				EventType:      eventType,
				Hangup:         true,
				EventTimestamp: timestamppb.Now(),
			})
		} else {
			span.SetAttributes(attribute.String("workflow_run.status", "RUNNING"))
		}

		break
	}

	if !foundWorkflowRun {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("workflow run %s not found", workflowRunId))
	}

	<-ctx.Done()

	return nil
}

// SubscribeToWorkflowEvents registers workflow events with the dispatcher
func (s *DispatcherImpl) subscribeToWorkflowEventsByAdditionalMetaV1(ctx context.Context, key string, value string, stream *rpcstream.Sender[contracts.WorkflowEvent]) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := s.streamSessions.Register(cancel)
	defer deregister()

	wg := sync.WaitGroup{}

	// Keep track of active workflow run IDs
	activeRunIds := make(map[string]struct{})
	var mu sync.Mutex     // Mutex to protect activeRunIds
	var sendMu sync.Mutex // Mutex to protect sending messages

	f := func(tenantId uuid.UUID, msgId string, payloads [][]byte) error {
		wg.Add(1)
		defer wg.Done()

		events, err := msgsToWorkflowEvent(
			msgId,
			payloads,
			func(events []*contracts.WorkflowEvent) ([]*contracts.WorkflowEvent, error) {
				workflowRunIds := make([]uuid.UUID, 0)
				workflowRunIdsToEvents := make(map[uuid.UUID][]*contracts.WorkflowEvent)

				for _, e := range events {
					workflowRunId, err := uuid.Parse(e.WorkflowRunId)

					if err != nil {
						return nil, err
					}

					workflowRunIds = append(workflowRunIds, workflowRunId)
					workflowRunIdsToEvents[workflowRunId] = append(workflowRunIdsToEvents[workflowRunId], e)
				}

				workflowRuns, err := s.listWorkflowRuns(ctx, tenantId, workflowRunIds)

				if err != nil {
					return nil, err
				}

				workflowRunIdsToRow := enumerables.KeyBy(workflowRuns, func(wr *listWorkflowRunsResult) uuid.UUID {
					return wr.WorkflowRunId
				})

				res := make([]*contracts.WorkflowEvent, 0)

				for workflowRunId, es := range workflowRunIdsToEvents {
					if row, ok := workflowRunIdsToRow[workflowRunId]; ok {
						if v, ok := row.AdditionalMetadata[key]; ok && v == value {
							res = append(res, es...)
						}
					}
				}

				return res, nil
			},
			func(events []*contracts.WorkflowEvent) ([]*contracts.WorkflowEvent, error) {
				mu.Lock()
				defer mu.Unlock()

				res := make([]*contracts.WorkflowEvent, 0)

				for _, e := range events {
					if e.WorkflowRunId == "" {
						continue
					}

					isWorkflowRunCompletedEvent := e.ResourceType == contracts.ResourceType_RESOURCE_TYPE_WORKFLOW_RUN &&
						e.EventType == contracts.ResourceEventType_RESOURCE_EVENT_TYPE_COMPLETED

					if !isWorkflowRunCompletedEvent {
						// Add the run ID to active runs
						activeRunIds[e.WorkflowRunId] = struct{}{}
					} else {
						// Remove the completed run from active runs
						delete(activeRunIds, e.WorkflowRunId)
					}

					// Only return true to hang up if we've seen at least one run and all runs are completed
					if len(activeRunIds) == 0 {
						e.Hangup = true
					}

					res = append(res, e)
				}

				return res, nil
			})

		if err != nil {
			s.l.Error().Ctx(ctx).Err(err).Msgf("could not convert task to workflow event")
			return nil
		} else if len(events) == 0 {
			return nil
		}

		// send the task to the client
		for _, e := range events {
			sendMu.Lock()
			err = stream.Send(e)
			sendMu.Unlock()

			if err != nil {
				cancel()
				s.l.Error().Ctx(ctx).Err(err).Msgf("could not send workflow event to client")
				return nil
			}

			if e.Hangup {
				cancel()
			}
		}

		return nil
	}

	// subscribe to the task queue for the tenant
	cleanupQueue, err := s.sharedBufferedReaderv1.Subscribe(tenantId, f)

	if err != nil {
		return err
	}

	<-ctx.Done()
	if err := cleanupQueue(); err != nil {
		return fmt.Errorf("could not cleanup queue: %w", err)
	}

	waitFor(&wg, 60*time.Second, s.l)

	return nil
}

type listWorkflowRunsResult struct {
	AdditionalMetadata map[string]interface{}
	WorkflowRunId      uuid.UUID
}

func (s *DispatcherImpl) listWorkflowRuns(ctx context.Context, tenantId uuid.UUID, workflowRunIds []uuid.UUID) ([]*listWorkflowRunsResult, error) {
	// use cache heavily
	res := make([]*listWorkflowRunsResult, 0)
	workflowRunIdsToLookup := make([]uuid.UUID, 0)

	for _, workflowRunId := range workflowRunIds {
		k := fmt.Sprintf("%s-%s", tenantId, workflowRunId)
		if val, ok := s.cache.Get(k); ok {
			if valResult, ok := val.(*listWorkflowRunsResult); ok {
				res = append(res, valResult)
				continue
			}
		}

		workflowRunIdsToLookup = append(workflowRunIdsToLookup, workflowRunId)
	}

	foundWorkflowRuns := make(map[uuid.UUID]*listWorkflowRunsResult)

	flattenedRows, err := s.repov1.Tasks().FlattenExternalIds(ctx, tenantId, workflowRunIdsToLookup)

	if err != nil {
		return nil, err
	}

	for _, row := range flattenedRows {
		workflowRunId := row.WorkflowRunID
		if _, ok := foundWorkflowRuns[workflowRunId]; ok {
			continue
		}

		result := &listWorkflowRunsResult{
			WorkflowRunId: workflowRunId,
		}

		if len(row.AdditionalMetadata) > 0 {
			var additionalMetaMap map[string]interface{}
			err = json.Unmarshal(row.AdditionalMetadata, &additionalMetaMap)
			if err != nil {
				return nil, err
			}

			result.AdditionalMetadata = additionalMetaMap
		}

		res = append(res, result)
	}

	return res, nil
}
