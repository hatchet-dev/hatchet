package bulkrunactions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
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
	memos     map[string][]byte
	responses []*v1.DurableTaskResponse
	sleeps    []string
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
		c.sleeps = append(c.sleeps, m.WaitFor.GetWaitForConditions().GetSleepConditions()[0].GetSleepFor())
		ref := &v1.DurableEventLogEntryRef{NodeId: int64(len(c.sleeps))}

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
	insertedAts     []time.Time
	timeoutCount    int
	cancelCounts    map[uuid.UUID]int
	cancelCallCount int
	failCancelCall  int
	finishedChecks  map[uuid.UUID]int
}

func (a *cancellingRunActions) ListRunsMatchingFilter(_ context.Context, _ uuid.UUID, filter *v1.TasksFilter, listedAfterRun *repository.IdInsertedAt, limit int) ([]uuid.UUID, *repository.IdInsertedAt, error) {
	since, until := filter.Since.AsTime(), filter.Until.AsTime()

	if until.Sub(since) > 3*time.Hour {
		a.timeoutCount++

		return nil, nil, &pgconn.PgError{Code: pgerrcode.QueryCanceled}
	}

	var (
		externalIds   []uuid.UUID
		lastListedRun *repository.IdInsertedAt
	)

	for position, externalId := range a.runs {
		if len(externalIds) == limit {
			break
		}

		run := repository.IdInsertedAt{ID: int64(len(a.runs) - position), InsertedAtUnixMicros: a.insertedAts[position].UnixMicro()}

		if a.cancelCounts[externalId] > 0 || a.insertedAts[position].Before(since) || a.insertedAts[position].After(until) {
			continue
		}

		if listedAfterRun != nil && (run.InsertedAtUnixMicros > listedAfterRun.InsertedAtUnixMicros ||
			(run.InsertedAtUnixMicros == listedAfterRun.InsertedAtUnixMicros && run.ID >= listedAfterRun.ID)) {
			continue
		}

		externalIds = append(externalIds, externalId)
		lastListedRun = &run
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
	until := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	since := until.Add(-12 * time.Hour)

	runs := make([]uuid.UUID, 2*cancelPageSize+500)
	insertedAts := make([]time.Time, len(runs))

	for i := range runs {
		runs[i] = uuid.New()
		insertedAts[i] = until.Add(-time.Duration(i/2) * time.Millisecond)
	}

	insertedAts[len(runs)-2] = since
	insertedAts[len(runs)-1] = since

	runActions := &cancellingRunActions{runs: runs, insertedAts: insertedAts, cancelCounts: map[uuid.UUID]int{}, failCancelCall: 2, finishedChecks: map[uuid.UUID]int{}}

	logger := zerolog.Nop()
	op, err := New(&sqlcv1.V1Operator{Config: []byte("{}")}, &logger, runActions)
	require.NoError(t, err)

	session := &memoSession{Session: operatortest.NewSession(uuid.New(), uuid.New()), memos: map[string][]byte{}}
	require.NoError(t, op.SharedOperator.Start(context.Background(), session))

	input, err := json.Marshal(map[string]Input{"input": {Filter: json.RawMessage(`{"since": "2026-01-01T12:00:00Z", "until": "2026-01-02T00:00:00Z"}`)}})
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
	require.Len(t, session.channel.sleeps, 8, "each of the four pages with runs finishes by its second check")
	require.Positive(t, runActions.timeoutCount)

	for _, externalId := range runs {
		require.Equal(t, 1, runActions.cancelCounts[externalId])
	}
}

func TestPageStoredWithoutSleepRepeatsTheOriginalSleep(t *testing.T) {
	logger := zerolog.Nop()
	op, err := New(&sqlcv1.V1Operator{Config: []byte("{}")}, &logger, &cancellingRunActions{finishedChecks: map[uuid.UUID]int{}})
	require.NoError(t, err)

	session := &memoSession{Session: operatortest.NewSession(uuid.New(), uuid.New()), memos: map[string][]byte{
		"filter_page_0":                  []byte(`{"last_listed_run":{"ID":7,"InsertedAtUnixMicros":1767312000000000},"last_cancelled_run_external_id":"` + uuid.NewString() + `","run_count":5000}`),
		"filter_page_0_finished_check_0": []byte("true"),
		"filter_page_1":                  []byte(`{"run_count":0}`),
	}}
	require.NoError(t, op.SharedOperator.Start(context.Background(), session))

	runCount, err := op.execute(context.Background(), &contracts.AssignedAction{
		ActionId:          repository.BulkCancelActionId,
		TaskRunExternalId: uuid.NewString(),
		ActionPayload:     `{"input": {"filter": {"until": "2026-01-02T00:00:00Z"}}}`,
	}, &logger)
	require.NoError(t, err)
	require.Equal(t, 5000, runCount)
	require.Equal(t, []string{"1s"}, session.channel.sleeps)
}
