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

type memoChannel struct {
	memos      map[string][]byte
	responses  []*v1.DurableTaskResponse
	sleepCount int
}

func (c *memoChannel) Send(_ context.Context, req *v1.DurableTaskRequest) error {
	switch m := req.GetMessage().(type) {
	case *v1.DurableTaskRequest_Memo:
		key := string(m.Memo.GetKey())
		payload, alreadyExisted := c.memos[key]

		if !alreadyExisted {
			c.memos[key] = nil
		}

		c.responses = append(c.responses, &v1.DurableTaskResponse{Message: &v1.DurableTaskResponse_MemoAck{MemoAck: &v1.DurableTaskEventMemoAckResponse{
			MemoAlreadyExisted: alreadyExisted,
			MemoResultPayload:  payload,
		}}})
	case *v1.DurableTaskRequest_CompleteMemo:
		c.memos[string(m.CompleteMemo.GetMemoKey())] = m.CompleteMemo.GetPayload()
	case *v1.DurableTaskRequest_WaitFor:
		c.sleepCount++
		ref := &v1.DurableEventLogEntryRef{NodeId: int64(c.sleepCount)}

		c.responses = append(c.responses,
			&v1.DurableTaskResponse{Message: &v1.DurableTaskResponse_WaitForAck{WaitForAck: &v1.DurableTaskEventWaitForAckResponse{Ref: ref}}},
			&v1.DurableTaskResponse{Message: &v1.DurableTaskResponse_EntryCompleted{EntryCompleted: &v1.DurableTaskEventLogEntryCompletedResponse{Ref: ref}}},
		)
	}

	return nil
}

func (c *memoChannel) Recv(context.Context) (*v1.DurableTaskResponse, error) {
	resp := c.responses[0]
	c.responses = c.responses[1:]

	return resp, nil
}

func (c *memoChannel) ExpectEntry(int64, int64) error { return nil }
func (c *memoChannel) Close() error                   { return nil }

type memoSession struct {
	*operatortest.Session
	memos   map[string][]byte
	channel *memoChannel
}

func (s *memoSession) OpenDurable(context.Context, uuid.UUID, int32) (operator.DurableChannel, error) {
	s.channel = &memoChannel{memos: s.memos}

	return s.channel, nil
}

type cancellingRunActions struct {
	RunActions
	runs            []uuid.UUID
	cancelCounts    map[uuid.UUID]int
	cancelCallCount int
	failCancelCall  int
	finishedChecks  map[uuid.UUID]int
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

func (a *cancellingRunActions) CancelRunsByExternalIds(_ context.Context, _ uuid.UUID, externalIds []uuid.UUID) (*uuid.UUID, error) {
	a.cancelCallCount++

	if a.cancelCallCount == a.failCancelCall {
		return nil, errors.New("publish failed")
	}

	for _, externalId := range externalIds {
		a.cancelCounts[externalId]++
	}

	return &externalIds[len(externalIds)-1], nil
}

func (a *cancellingRunActions) HasRunFinished(_ context.Context, _ uuid.UUID, externalId uuid.UUID) (bool, error) {
	a.finishedChecks[externalId]++

	return a.finishedChecks[externalId] == 2, nil
}

func TestFilteredActionResumesFromMemoizedPagesAndActsOnEveryRunOnce(t *testing.T) {
	runs := make([]uuid.UUID, 2*cancelPageSize+500)

	for i := range runs {
		runs[i] = uuid.New()
	}

	runActions := &cancellingRunActions{runs: runs, cancelCounts: map[uuid.UUID]int{}, failCancelCall: 2, finishedChecks: map[uuid.UUID]int{}}

	logger := zerolog.Nop()
	op, err := New(&sqlcv1.V1Operator{Config: []byte("{}")}, &logger, runActions)
	require.NoError(t, err)

	session := &memoSession{Session: operatortest.NewSession(uuid.New(), uuid.New()), memos: map[string][]byte{}}
	require.NoError(t, op.SharedOperator.Start(context.Background(), session))

	input, err := json.Marshal(map[string]Input{"input": {Filter: json.RawMessage("{}")}})
	require.NoError(t, err)

	action := &contracts.AssignedAction{
		ActionId:          repository.BulkCancelActionId,
		TaskRunExternalId: uuid.NewString(),
		ActionPayload:     string(input),
	}

	_, err = op.execute(context.Background(), action, &logger)
	require.ErrorContains(t, err, "publish failed")

	runCount, err := op.execute(context.Background(), action, &logger)
	require.NoError(t, err)
	require.Equal(t, len(runs), runCount)
	require.Equal(t, 6, session.channel.sleepCount, "each of the three pages finishes by its second check")

	for _, externalId := range runs {
		require.Equal(t, 1, runActions.cancelCounts[externalId])
	}
}
