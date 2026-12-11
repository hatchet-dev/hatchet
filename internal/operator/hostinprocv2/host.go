// Package hostinprocv2 hosts operators in the v2 engine's process, on its dispatcher: the DAG
// operator, which runs every DAG run.
package hostinprocv2

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
	"github.com/hatchet-dev/hatchet/internal/services/operatorsvc"
	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
)

// Host opens operator sessions on the v2 dispatcher of this process.
type Host struct {
	d *dispatcherv2.Dispatcher
	l *zerolog.Logger
}

func New(d *dispatcherv2.Dispatcher, l *zerolog.Logger) *Host {
	return &Host{d: d, l: l}
}

// Open registers the session's worker with its initial actions and delivers its actions to the
// handler. Labels and a worker to resume are not carried over: a session is a new worker.
func (h *Host) Open(ctx context.Context, id operator.Identity, o operator.OpenOpts) (operator.Session, error) {
	if o.Handler == nil {
		return nil, errors.New("hostinprocv2: an action handler is required")
	}

	if id.OperatorId == nil {
		return nil, errors.New("hostinprocv2: the identity names no operator id")
	}

	name := o.WorkerName

	if name == "" {
		name = id.Name
	}

	actions := slices.Clone(o.Actions)

	workerID, done, closeFn, err := h.d.OpenWorker(ctx, id.TenantId, &contracts.WorkerRegisterRequest{
		WorkerName:  name,
		Actions:     actions,
		SlotConfig:  o.SlotConfig,
		RuntimeInfo: o.RuntimeInfo,
	}, o.Handler.HandleAction)

	if err != nil {
		return nil, fmt.Errorf("hostinprocv2: could not open worker: %w", err)
	}

	set := make(map[string]struct{}, len(actions))

	for _, a := range actions {
		set[a] = struct{}{}
	}

	l := h.l.With().Str("worker_id", workerID.String()).Logger()

	return &session{
		d:       h.d,
		l:       &l,
		done:    done,
		closeFn: closeFn,
		actions: set,
		reg:     operator.Registration{TenantId: id.TenantId, OperatorId: *id.OperatorId, WorkerId: workerID},
	}, nil
}

type session struct {
	d       *dispatcherv2.Dispatcher
	l       *zerolog.Logger
	reg     operator.Registration
	done    <-chan struct{}
	closeFn func()

	mu      sync.Mutex
	actions map[string]struct{}
	closed  bool
}

func (s *session) Registration() operator.Registration {
	return s.reg
}

func (s *session) AddActions(ctx context.Context, ids []string) error {
	return s.putActions(ctx, func(set map[string]struct{}) {
		for _, id := range ids {
			set[id] = struct{}{}
		}
	})
}

func (s *session) RemoveActions(ctx context.Context, ids []string) error {
	return s.putActions(ctx, func(set map[string]struct{}) {
		for _, id := range ids {
			delete(set, id)
		}
	})
}

// putActions writes the worker's whole action set once changed: the v2 worker holds a set, not
// links.
func (s *session) putActions(ctx context.Context, change func(map[string]struct{})) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return operator.ErrSessionClosed
	}

	next := maps.Clone(s.actions)
	change(next)

	if maps.Equal(next, s.actions) {
		return nil
	}

	if err := s.d.PutWorkerActions(ctx, s.reg.TenantId, s.reg.WorkerId, slices.Sorted(maps.Keys(next))); err != nil {
		return err
	}

	s.actions = next

	return nil
}

// Flush: actions are written as they change.
func (s *session) Flush(context.Context) error {
	return nil
}

func (s *session) PutWorkflow(context.Context, *v1.CreateWorkflowVersionRequest) ([]string, error) {
	return nil, operator.ErrNotSupported
}

func (s *session) SendStepActionEvent(ctx context.Context, ev *contracts.StepActionEvent) error {
	if s.isClosed() {
		return operator.ErrSessionClosed
	}

	_, err := s.d.SendStepActionEvent(ctx, s.reg.TenantId, ev)

	return err
}

func (s *session) OpenDurable(ctx context.Context, taskExternalId uuid.UUID, invocation int32) (operator.DurableChannel, error) {
	if s.isClosed() {
		return nil, operator.ErrSessionClosed
	}

	register := func(sctx context.Context) (chan<- *v1.DurableTaskRequest, <-chan *v1.DurableTaskResponse, error) {
		return s.d.RegisterDurableTask(sctx, s.reg.TenantId, taskExternalId)
	}

	return operatorsvc.OpenDurableChannel(ctx, register, s.reg.WorkerId, taskExternalId, invocation, s.l)
}

func (s *session) OpenRunStream(context.Context, operator.RunStreamKind, proto.Message) (operator.RunStream, error) {
	return nil, operator.ErrNotSupported
}

// Pause takes the worker's actions away, so that nothing new is assigned to it.
func (s *session) Pause(ctx context.Context) error {
	return s.putActions(ctx, func(set map[string]struct{}) {
		clear(set)
	})
}

func (s *session) Close(context.Context) error {
	s.mu.Lock()

	if s.closed {
		s.mu.Unlock()
		return nil
	}

	s.closed = true
	s.mu.Unlock()

	s.closeFn()

	return nil
}

func (s *session) Done() <-chan struct{} {
	return s.done
}

func (s *session) Err() error {
	return nil
}

func (s *session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.closed
}
