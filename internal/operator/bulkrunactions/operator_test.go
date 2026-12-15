package bulkrunactions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/operatortest"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// memoChannel answers memo requests from a map that outlives the channel, the way the durable
// event log outlives an invocation.
type memoChannel struct {
	memos map[string][]byte
	ack   *v1.DurableTaskResponse
}

func (c *memoChannel) Send(_ context.Context, req *v1.DurableTaskRequest) error {
	switch m := req.GetMessage().(type) {
	case *v1.DurableTaskRequest_Memo:
		key := string(m.Memo.GetKey())
		payload, alreadyExisted := c.memos[key]

		if !alreadyExisted {
			c.memos[key] = nil
		}

		c.ack = &v1.DurableTaskResponse{Message: &v1.DurableTaskResponse_MemoAck{MemoAck: &v1.DurableTaskEventMemoAckResponse{
			MemoAlreadyExisted: alreadyExisted,
			MemoResultPayload:  payload,
		}}}
	case *v1.DurableTaskRequest_CompleteMemo:
		c.memos[string(m.CompleteMemo.GetMemoKey())] = m.CompleteMemo.GetPayload()
	}

	return nil
}

func (c *memoChannel) Recv(context.Context) (*v1.DurableTaskResponse, error) { return c.ack, nil }
func (c *memoChannel) ExpectEntry(int64, int64) error                        { return nil }
func (c *memoChannel) Close() error                                          { return nil }

type memoSession struct {
	*operatortest.Session
	memos map[string][]byte
}

func (s *memoSession) OpenDurable(context.Context, uuid.UUID, int32) (operator.DurableChannel, error) {
	return &memoChannel{memos: s.memos}, nil
}

// cancellingRunActions lists the runs that are not cancelled yet, so a cancelled run leaves the
// filter the way a run does when the filter selects by status.
type cancellingRunActions struct {
	RunActions
	runs            []uuid.UUID
	cancelCounts    map[uuid.UUID]int
	cancelCallCount int
	failCancelCall  int
}

func (a *cancellingRunActions) ListRunsMatchingFilter(_ context.Context, _ uuid.UUID, _ *v1.TasksFilter, listedAfterRun *repository.IdInsertedAt, limit int) ([]uuid.UUID, *repository.IdInsertedAt, error) {
	var (
		externalIds   []uuid.UUID
		lastListedRun *repository.IdInsertedAt
	)

	for position, externalId := range a.runs {
		if len(externalIds) == limit {
			break
		}

		if a.cancelCounts[externalId] > 0 || (listedAfterRun != nil && int64(position) <= listedAfterRun.ID) {
			continue
		}

		externalIds = append(externalIds, externalId)
		lastListedRun = &repository.IdInsertedAt{ID: int64(position)}
	}

	return externalIds, lastListedRun, nil
}

func (a *cancellingRunActions) CancelRunsByExternalIds(_ context.Context, _ uuid.UUID, externalIds []uuid.UUID) error {
	a.cancelCallCount++

	if a.cancelCallCount == a.failCancelCall {
		return errors.New("publish failed")
	}

	for _, externalId := range externalIds {
		a.cancelCounts[externalId]++
	}

	return nil
}

func TestFilteredActionResumesFromMemoizedPagesAndActsOnEveryRunOnce(t *testing.T) {
	runs := make([]uuid.UUID, 2*cancelPageSize+500)

	for i := range runs {
		runs[i] = uuid.New()
	}

	runActions := &cancellingRunActions{runs: runs, cancelCounts: map[uuid.UUID]int{}, failCancelCall: 2}

	logger := zerolog.Nop()
	op, err := New(&sqlcv1.V1Operator{Config: []byte("{}")}, &logger, runActions)
	require.NoError(t, err)

	session := &memoSession{Session: operatortest.NewSession(uuid.New(), uuid.New()), memos: map[string][]byte{}}
	require.NoError(t, op.SharedOperator.Start(context.Background(), session))

	input, err := json.Marshal(map[string]Input{"input": {TargetTenantId: uuid.New(), Filter: json.RawMessage("{}")}})
	require.NoError(t, err)

	action := &contracts.AssignedAction{
		ActionId:          cancelActionId,
		TaskRunExternalId: uuid.NewString(),
		ActionPayload:     string(input),
	}

	_, err = op.execute(context.Background(), action)
	require.ErrorContains(t, err, "publish failed")

	runCount, err := op.execute(context.Background(), action)
	require.NoError(t, err)
	require.Equal(t, len(runs), runCount)

	for _, externalId := range runs {
		require.Equal(t, 1, runActions.cancelCounts[externalId])
	}
}
