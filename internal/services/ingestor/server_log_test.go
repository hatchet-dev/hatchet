package ingestor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	grpcmiddleware "github.com/hatchet-dev/hatchet/pkg/grpc/middleware"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

type fakeTasks struct {
	v1.TaskRepository

	tasks   map[uuid.UUID]*sqlcv1.FlattenExternalIdsRow
	err     error
	lookups []uuid.UUID
}

func (f *fakeTasks) GetTaskByExternalId(_ context.Context, _, taskExternalId uuid.UUID, _ bool) (*sqlcv1.FlattenExternalIdsRow, error) {
	f.lookups = append(f.lookups, taskExternalId)

	if f.err != nil {
		return nil, f.err
	}

	task, ok := f.tasks[taskExternalId]

	if !ok {
		return nil, pgx.ErrNoRows
	}

	return task, nil
}

// fakeLogs is a log store without bulk writes.
type fakeLogs struct {
	v1.LogLineRepository

	err   error
	puts  []*v1.CreateLogLineOpts
	calls int
}

func (f *fakeLogs) PutLog(_ context.Context, _ uuid.UUID, opts *v1.CreateLogLineOpts) error {
	f.calls++

	if f.err != nil {
		return f.err
	}

	f.puts = append(f.puts, opts)

	return nil
}

type fakeBulkLogs struct {
	fakeLogs
}

func (f *fakeBulkLogs) PutLogs(_ context.Context, _ uuid.UUID, opts []*v1.CreateLogLineOpts) error {
	f.calls++

	if f.err != nil {
		return f.err
	}

	f.puts = append(f.puts, opts...)

	return nil
}

type fakeRepository struct {
	v1.Repository

	tasks *fakeTasks
	logs  v1.LogLineRepository
}

func (f *fakeRepository) Tasks() v1.TaskRepository { return f.tasks }

func (f *fakeRepository) Logs() v1.LogLineRepository { return f.logs }

type logTest struct {
	ingestor *IngestorImpl
	tasks    *fakeTasks
	tenantId uuid.UUID
	taskA    *sqlcv1.FlattenExternalIdsRow
	taskB    *sqlcv1.FlattenExternalIdsRow
}

func newLogTest(t *testing.T, logs v1.LogLineRepository) *logTest {
	t.Helper()

	taskA := &sqlcv1.FlattenExternalIdsRow{ID: 1, ExternalID: uuid.New(), RetryCount: 2}
	taskB := &sqlcv1.FlattenExternalIdsRow{ID: 2, ExternalID: uuid.New()}

	tasks := &fakeTasks{tasks: map[uuid.UUID]*sqlcv1.FlattenExternalIdsRow{
		taskA.ExternalID: taskA,
		taskB.ExternalID: taskB,
	}}

	l := zerolog.Nop()

	return &logTest{
		ingestor: &IngestorImpl{
			repov1:                &fakeRepository{tasks: tasks, logs: logs},
			v:                     validator.NewDefaultValidator(),
			isLogIngestionEnabled: true,
			analytics:             analytics.NoOpAnalytics{},
			l:                     &l,
		},
		tasks:    tasks,
		tenantId: uuid.New(),
		taskA:    taskA,
		taskB:    taskB,
	}
}

func (lt *logTest) ctx() context.Context {
	return context.WithValue(context.Background(), "tenant", &sqlcv1.Tenant{ID: lt.tenantId}) // nolint:staticcheck
}

// chargedCtx records the tokens the handler charges, failing the charge with err.
func (lt *logTest) chargedCtx(charged *[]int, err error) context.Context {
	return grpcmiddleware.WithRateLimitCharge(lt.ctx(), func(_ context.Context, n int) error {
		*charged = append(*charged, n)
		return err
	})
}

func line(task *sqlcv1.FlattenExternalIdsRow, message string) *contracts.PutLogRequest {
	return &contracts.PutLogRequest{TaskRunExternalId: task.ExternalID.String(), Message: message}
}

func messages(opts []*v1.CreateLogLineOpts) []string {
	res := make([]string, len(opts))
	for i, opt := range opts {
		res[i] = opt.Message
	}
	return res
}

func TestBulkPutLogStoresABatchInOneWrite(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)

	createdAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first := line(lt.taskA, "one")
	first.CreatedAt = timestamppb.New(createdAt)

	var charged []int

	res, err := lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		first,
		line(lt.taskB, "two"),
		line(lt.taskA, "three"),
	}})
	require.NoError(t, err)

	assert.Equal(t, int32(0), res.RejectedCount)
	assert.Empty(t, res.RejectedReason)

	assert.Equal(t, 1, logs.calls, "the batch is written at once")
	assert.Equal(t, []string{"one", "two", "three"}, messages(logs.puts))
	assert.Equal(t, []uuid.UUID{lt.taskA.ExternalID, lt.taskB.ExternalID}, lt.tasks.lookups, "each task is looked up once")
	assert.Equal(t, []int{2}, charged, "the gate already charged the first line")

	assert.Equal(t, createdAt, *logs.puts[0].CreatedAt)
	assert.Nil(t, logs.puts[1].CreatedAt)
	assert.Equal(t, 2, logs.puts[0].RetryCount, "the task's retry count applies when the line has none")
	assert.Equal(t, lt.taskB.ID, logs.puts[1].TaskId)
}

func TestBulkPutLogRejectsInvalidLinesAndStoresTheRest(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)

	badMetadata := line(lt.taskA, "bad metadata")
	badMetadata.Metadata = "{"

	badLevel := line(lt.taskA, "bad level")
	level := "LOUD"
	badLevel.Level = &level

	res, err := lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "kept"),
		{TaskRunExternalId: "not-a-uuid", Message: "bad id"},
		line(&sqlcv1.FlattenExternalIdsRow{ExternalID: uuid.New()}, "unknown task"),
		badMetadata,
		badLevel,
		line(lt.taskA, ""),
		line(lt.taskA, "null \x00 character"),
		line(lt.taskB, "also kept"),
	}})
	require.NoError(t, err)

	assert.Equal(t, int32(6), res.RejectedCount)
	assert.Equal(t, "logs[1]: task external run id is not a valid uuid", res.RejectedReason)
	assert.Equal(t, []string{"kept", "also kept"}, messages(logs.puts))
}

func TestBulkPutLogDescribesTheFirstRejection(t *testing.T) {
	lt := newLogTest(t, &fakeBulkLogs{})
	unknown := uuid.New()

	res, err := lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "kept"),
		{TaskRunExternalId: unknown.String(), Message: "unknown task"},
		{TaskRunExternalId: unknown.String(), Message: "unknown task again"},
	}})
	require.NoError(t, err)

	assert.Equal(t, int32(2), res.RejectedCount)
	assert.Equal(t, "logs[1]: task run not found: "+unknown.String(), res.RejectedReason)
	assert.Equal(t, []uuid.UUID{lt.taskA.ExternalID, unknown}, lt.tasks.lookups, "a missing task is looked up once")
}

func TestBulkPutLogRejectsEmptyAndOversizedBatches(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)

	var charged []int

	_, err := lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	oversized := make([]*contracts.PutLogRequest, maxBulkPutLogLines+1)
	for i := range oversized {
		oversized[i] = line(lt.taskA, "line")
	}

	_, err = lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{Logs: oversized})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	_, err = lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{Logs: oversized[:maxBulkPutLogLines]})
	assert.NoError(t, err)

	assert.Equal(t, []int{maxBulkPutLogLines - 1}, charged)
	assert.Len(t, logs.puts, maxBulkPutLogLines)
}

func TestBulkPutLogChargesTheRateLimitPerLine(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)

	var charged []int

	_, err := lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "single"),
	}})
	require.NoError(t, err)
	assert.Empty(t, charged, "a single line costs only the admitting token")

	exhausted := connect.NewError(connect.CodeResourceExhausted, errors.New("ingest rate limit exceeded"))

	_, err = lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, exhausted), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "a"), line(lt.taskA, "b"), line(lt.taskA, "c"), line(lt.taskA, "d"), line(lt.taskA, "e"),
	}})
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	assert.Equal(t, []int{4}, charged)
	assert.Equal(t, []string{"single"}, messages(logs.puts), "an exhausted batch stores nothing")
}

func TestBulkPutLogFallsBackToPutLogPerLine(t *testing.T) {
	logs := &fakeLogs{}
	lt := newLogTest(t, logs)

	res, err := lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "one"),
		line(lt.taskB, "two"),
	}})
	require.NoError(t, err)

	assert.Equal(t, int32(0), res.RejectedCount)
	assert.Equal(t, 2, logs.calls)
	assert.Equal(t, []string{"one", "two"}, messages(logs.puts))
}

// Failures that a retry can fix fail the call instead of being reported as rejected lines.
func TestBulkPutLogFailsTheCallWhenLookupOrWriteFails(t *testing.T) {
	storeDown := errors.New("connection refused")

	lt := newLogTest(t, &fakeBulkLogs{fakeLogs{err: storeDown}})

	_, err := lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{line(lt.taskA, "one")}})
	assert.ErrorIs(t, err, storeDown)

	lt = newLogTest(t, &fakeBulkLogs{})
	lt.tasks.err = storeDown

	_, err = lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{line(lt.taskA, "one")}})
	assert.ErrorIs(t, err, storeDown)
}

func TestBulkPutLogWithIngestionDisabled(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)
	lt.ingestor.isLogIngestionEnabled = false

	var charged []int

	res, err := lt.ingestor.BulkPutLog(lt.chargedCtx(&charged, nil), &contracts.BulkPutLogRequest{Logs: []*contracts.PutLogRequest{
		line(lt.taskA, "one"), line(lt.taskA, "two"),
	}})
	require.NoError(t, err)

	assert.Equal(t, int32(0), res.RejectedCount)
	assert.Empty(t, charged)
	assert.Zero(t, logs.calls)
}

func TestBulkPutLogMetersAcceptedLines(t *testing.T) {
	var mu sync.Mutex
	metered := map[uuid.UUID]int64{}

	l := zerolog.Nop()
	agg := o11yusage.NewAggregator(&l, time.Hour, func(tenants map[uuid.UUID]o11yusage.TenantBytes) error {
		mu.Lock()
		defer mu.Unlock()

		for id, b := range tenants {
			metered[id] += b.Logs
		}

		return nil
	})
	agg.Start()

	lt := newLogTest(t, &fakeBulkLogs{})
	lt.ingestor.o11yUsage = agg

	accepted := []*contracts.PutLogRequest{line(lt.taskA, "one"), line(lt.taskB, strings.Repeat("x", 100))}

	_, err := lt.ingestor.BulkPutLog(lt.ctx(), &contracts.BulkPutLogRequest{Logs: append(accepted, line(lt.taskA, ""))})
	require.NoError(t, err)

	require.NoError(t, agg.Shutdown())

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, int64(proto.Size(accepted[0])+proto.Size(accepted[1])), metered[lt.tenantId])
}

func TestPutLogKeepsItsErrors(t *testing.T) {
	logs := &fakeBulkLogs{}
	lt := newLogTest(t, logs)

	badMetadata := line(lt.taskA, "bad metadata")
	badMetadata.Metadata = "{"

	cases := []struct {
		name string
		req  *contracts.PutLogRequest
		code connect.Code
	}{
		{name: "invalid id", req: &contracts.PutLogRequest{TaskRunExternalId: "not-a-uuid", Message: "m"}, code: connect.CodeInvalidArgument},
		{name: "unknown task", req: line(&sqlcv1.FlattenExternalIdsRow{ExternalID: uuid.New()}, "m"), code: connect.CodeNotFound},
		{name: "invalid metadata", req: badMetadata, code: connect.CodeInvalidArgument},
		{name: "empty message", req: line(lt.taskA, ""), code: connect.CodeInvalidArgument},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lt.ingestor.PutLog(lt.ctx(), tc.req)
			assert.Equal(t, tc.code, connect.CodeOf(err))
		})
	}

	_, err := lt.ingestor.PutLog(lt.ctx(), line(lt.taskA, "stored"))
	require.NoError(t, err)

	assert.Equal(t, []string{"stored"}, messages(logs.puts))

	lt.ingestor.isLogIngestionEnabled = false

	_, err = lt.ingestor.PutLog(lt.ctx(), &contracts.PutLogRequest{TaskRunExternalId: "not-a-uuid", Message: "m"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the id is checked even when ingestion is disabled")
}
