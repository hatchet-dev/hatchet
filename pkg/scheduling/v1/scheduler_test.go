//go:build !e2e && !load && !rampup && !integration

package v1

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	repo "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type mockAssignmentRepo struct {
	listActionsForWorkersFn                func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error)
	listAvailableSlotsForWorkersFn         func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error)
	listAvailableSlotsForWorkersAndTypesFn func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error)
	listWorkerSlotConfigsFn                func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error)
}

func (m *mockAssignmentRepo) ListActionsForWorkers(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
	if m.listActionsForWorkersFn == nil {
		return nil, fmt.Errorf("ListActionsForWorkers not configured")
	}

	return m.listActionsForWorkersFn(ctx, tenantId, workerIds)
}

func (m *mockAssignmentRepo) ListAvailableSlotsForWorkers(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
	if m.listAvailableSlotsForWorkersFn == nil {
		return nil, fmt.Errorf("ListAvailableSlotsForWorkers not configured")
	}

	return m.listAvailableSlotsForWorkersFn(ctx, tenantId, params)
}

func (m *mockAssignmentRepo) ListAvailableSlotsForWorkersAndTypes(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
	if m.listAvailableSlotsForWorkersAndTypesFn != nil {
		return m.listAvailableSlotsForWorkersAndTypesFn(ctx, tenantId, params)
	}

	// Backwards-compat fallback: emulate the multi-type query by calling the per-type query.
	if m.listAvailableSlotsForWorkersFn != nil {
		out := make([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, 0)

		for _, slotType := range params.Slottypes {
			rows, err := m.listAvailableSlotsForWorkersFn(ctx, tenantId, sqlcv1.ListAvailableSlotsForWorkersParams{
				Tenantid:  params.Tenantid,
				Workerids: params.Workerids,
				Slottype:  slotType,
			})
			if err != nil {
				return nil, err
			}

			for _, row := range rows {
				out = append(out, &sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
					ID:             row.ID,
					SlotType:       slotType,
					AvailableSlots: row.AvailableSlots,
				})
			}
		}

		return out, nil
	}

	return nil, fmt.Errorf("ListAvailableSlotsForWorkersAndTypes not configured")
}

func (m *mockAssignmentRepo) ListWorkerSlotConfigs(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
	if m.listWorkerSlotConfigsFn == nil {
		// Default: all workers have the default slot type.
		out := make([]*sqlcv1.ListWorkerSlotConfigsRow, 0, len(workerIds))
		for _, wid := range workerIds {
			out = append(out, &sqlcv1.ListWorkerSlotConfigsRow{
				WorkerID: wid,
				SlotType: repo.SlotTypeDefault,
				MaxUnits: 0,
			})
		}
		return out, nil
	}

	return m.listWorkerSlotConfigsFn(ctx, tenantId, workerIds)
}

type mockSchedulerRepo struct {
	assignment repo.AssignmentRepository
}

func (m *mockSchedulerRepo) BatchQueue() repo.BatchQueueFactoryRepository {
	//TODO implement me
	panic("implement me")
}

func (m *mockSchedulerRepo) Concurrency() repo.ConcurrencyRepository {
	panic("unexpected call: Concurrency")
}

func (m *mockSchedulerRepo) Lease() repo.LeaseRepository {
	panic("unexpected call: Lease")
}

func (m *mockSchedulerRepo) QueueFactory() repo.QueueFactoryRepository {
	panic("unexpected call: QueueFactory")
}

func (m *mockSchedulerRepo) RateLimit() repo.RateLimitRepository {
	panic("unexpected call: RateLimit")
}

func (m *mockSchedulerRepo) Assignment() repo.AssignmentRepository {
	if m.assignment == nil {
		panic("mockSchedulerRepo.assignment is nil")
	}
	return m.assignment
}

func (m *mockSchedulerRepo) Optimistic() repo.OptimisticSchedulingRepository {
	panic("unexpected call: Optimistic")
}

// newTestScheduler builds a scheduler with its run loop started; the replenish
// and snapshot loops are not started, so tests drive those directly.
func newTestScheduler(t *testing.T, tenantId uuid.UUID, ar repo.AssignmentRepository) *Scheduler {
	t.Helper()

	l := zerolog.Nop()

	sr := &mockSchedulerRepo{assignment: ar}
	cf := &sharedConfig{
		repo: sr,
		l:    &l,
	}

	// rate limiter not needed for most tests; can be set by the caller if required.
	s := newScheduler(cf, tenantId, nil, &Extensions{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.run(ctx)

	return s
}

// onLoop runs fn on the scheduler's run loop, which is where all internal state
// must be read and written from.
func onLoop(t *testing.T, s *Scheduler, fn func()) {
	t.Helper()
	require.True(t, s.do(context.Background(), fn))
}

func testWorker(id uuid.UUID) *repo.ListActiveWorkersResult {
	return &repo.ListActiveWorkersResult{
		ID:     id,
		Name:   "w",
		Labels: nil,
	}
}

// seedActionPools installs the given slots into their (worker, slot type) pools
// and indexes the action onto the slots' workers. Slots pre-marked used stay
// off the freelist.
func seedActionPools(t *testing.T, s *Scheduler, actionId string, slots ...*slot) *action {
	t.Helper()

	var a *action

	onLoop(t, s, func() {
		workerSet := make(map[uuid.UUID]struct{})
		workerIds := make([]uuid.UUID, 0)
		byKey := make(map[poolKey][]*slot)

		for _, sl := range slots {
			workerId := sl.getWorkerId()
			if _, ok := workerSet[workerId]; !ok {
				workerSet[workerId] = struct{}{}
				workerIds = append(workerIds, workerId)
			}

			byKey[poolKey{workerId: workerId, slotType: sl.slotType}] = append(byKey[poolKey{workerId: workerId, slotType: sl.slotType}], sl)
		}

		for key, keySlots := range byKey {
			pool := s.pools[key]
			if pool == nil {
				pool = &slotPool{worker: keySlots[0].worker, slotType: key.slotType}
				s.pools[key] = pool
				if s.poolsByWorker[key.workerId] == nil {
					s.poolsByWorker[key.workerId] = make(map[string]*slotPool)
				}
				s.poolsByWorker[key.workerId][key.slotType] = pool
			}

			merged := pool.slots
			for _, sl := range keySlots {
				seen := false
				for _, existing := range pool.slots {
					if existing == sl {
						seen = true
						break
					}
				}
				if !seen {
					merged = append(merged, sl)
				}
			}

			pool.reset(merged, time.Now().Add(defaultSlotExpiry))
		}

		a = &action{workerIds: workerIds}
		s.actions[actionId] = a
	})

	return a
}

func slotsForAction(t *testing.T, s *Scheduler, a *action) []*slot {
	t.Helper()

	var slots []*slot
	onLoop(t, s, func() {
		for _, workerId := range a.workerIds {
			for _, pool := range s.poolsByWorker[workerId] {
				slots = append(slots, pool.slots...)
			}
		}
	})
	return slots
}

// takeSlot reserves a specific slot from its pool the way assignment does,
// releasing any other slots popped while looking for it.
func takeSlot(t *testing.T, s *Scheduler, sl *slot) {
	t.Helper()

	onLoop(t, s, func() {
		var skipped []*slot
		for {
			taken := sl.pool.take()
			require.NotNil(t, taken, "slot not on the freelist")
			if taken == sl {
				break
			}
			skipped = append(skipped, taken)
		}
		for _, other := range skipped {
			sl.pool.release(other)
		}
	})
}

func testQI(tenantId uuid.UUID, actionId string, taskId int64) *sqlcv1.V1QueueItem {
	return &sqlcv1.V1QueueItem{
		ID:         taskId,
		TenantID:   tenantId,
		ActionID:   actionId,
		TaskID:     taskId,
		Queue:      "q",
		StepID:     uuid.New(),
		ExternalID: uuid.New(),
	}
}

func ts(tm time.Time) pgtype.Timestamp {
	return sqlchelpers.TimestampFromTime(tm)
}

func defaultRequest() map[string]int32 {
	return map[string]int32{repo.SlotTypeDefault: 1}
}

// assignOne runs a single assignment on the run loop, the way handleAssignBatch
// does per item.
func assignOne(t *testing.T, s *Scheduler, a *action, qi *sqlcv1.V1QueueItem, labels []*sqlcv1.GetDesiredLabelsRow, requests map[string]int32, rlAck, rlNack func()) *assignSingleResult {
	t.Helper()

	if rlAck == nil {
		rlAck = func() {}
	}
	if rlNack == nil {
		rlNack = func() {}
	}

	r := &assignSingleResult{qi: qi}
	onLoop(t, s, func() {
		s.assignSingleton(context.Background(), a, qi, r, labels, requests, rlAck, rlNack, time.Now())
	})
	return r
}

func TestScheduler_AckNack(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	sl := newSlot(w, repo.SlotTypeDefault)
	sl2 := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", sl, sl2)

	takeSlot(t, s, sl)
	onLoop(t, s, func() {
		s.unackedSlots[123] = &assignedSlots{slots: []*slot{sl}}
	})

	s.ack([]int{123, 999})

	onLoop(t, s, func() {
		require.Empty(t, s.unackedSlots)
		// acked slots stay used until the next replenish observes the flush
		require.True(t, sl.used)
	})

	// nack should return the slot to the freelist and remove from unacked
	takeSlot(t, s, sl2)
	onLoop(t, s, func() {
		s.unackedSlots[777] = &assignedSlots{slots: []*slot{sl2}}
	})

	s.nack([]int{777})

	onLoop(t, s, func() {
		require.Empty(t, s.unackedSlots)
		require.False(t, sl2.used)
		require.Equal(t, 1, len(sl2.pool.free))
	})
}

// The capacity epoch advances only when the in-memory view of worker capacity
// may have gained free slots: a replenish that installs rebuilt pools and a
// nack that returns slots. Consuming a slot, acking it, nacking an unknown id
// and a heuristic replenish that rebuilds nothing leave it alone, so a reader
// that sees no change knows a retry would find the same pools.
func TestScheduler_IsWorkerCapacityUpdated(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
		listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")}}, nil
		},
		listAvailableSlotsForWorkersFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 2}}, nil
		},
	})
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	sl := newSlot(w, repo.SlotTypeDefault)
	sl2 := newSlot(w, repo.SlotTypeDefault)
	a := seedActionPools(t, s, "A", sl, sl2)

	epoch := s.capacityEpochNow()
	require.False(t, s.isWorkerCapacityUpdated(epoch), "a fresh snapshot reports no change")

	// consuming capacity is not a change for the better
	res := assignOne(t, s, a, testQI(tenantId, "A", 1), nil, defaultRequest(), nil, nil)
	require.True(t, res.succeeded)
	require.False(t, s.isWorkerCapacityUpdated(epoch), "an assignment must not advance the epoch")

	// nor is an ack: the slot stays used until a replenish observes the flush
	s.ack([]int{res.ackId})
	require.False(t, s.isWorkerCapacityUpdated(epoch), "an ack must not advance the epoch")

	// a nack of an unknown id releases nothing
	s.nack([]int{999})
	require.False(t, s.isWorkerCapacityUpdated(epoch), "a nack that releases no slot must not advance the epoch")

	// a nack returns the slot to its pool, but the flush that nacks may belong to
	// the very tick asking the question: it is not an epoch change
	// (TestQueuer_FailedFlushDoesNotReplayItself is the loop this prevents)
	res = assignOne(t, s, a, testQI(tenantId, "A", 2), nil, defaultRequest(), nil, nil)
	require.True(t, res.succeeded)
	s.nack([]int{res.ackId})
	require.False(t, s.isWorkerCapacityUpdated(epoch), "a nack must not advance the epoch")
	onLoop(t, s, func() {
		require.Len(t, s.poolsByWorker[workerId][repo.SlotTypeDefault].free, 1, "the nacked slot is back on the freelist")
	})

	// a forced replenish installs rebuilt pools
	require.NoError(t, s.replenish(context.Background(), true))
	require.True(t, s.isWorkerCapacityUpdated(epoch), "installing rebuilt pools must advance the epoch")

	// a heuristic replenish that finds nothing to rebuild (the action is above
	// every threshold after the forced rebuild) installs nothing
	epoch = s.capacityEpochNow()
	require.NoError(t, s.replenish(context.Background(), false))
	require.False(t, s.isWorkerCapacityUpdated(epoch), "a replenish that rebuilds nothing must not advance the epoch")
}

func TestScheduler_SetWorkers(t *testing.T) {
	tenantId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	w1 := testWorker(uuid.New())
	w2 := testWorker(uuid.New())

	s.setWorkers([]*repo.ListActiveWorkersResult{w1, w2})

	onLoop(t, s, func() {
		require.Len(t, s.workers, 2)
		require.Equal(t, w1.ID, s.workers[w1.ID].ID)
		require.Equal(t, w2.ID, s.workers[w2.ID].ID)
	})

	s.addWorker(testWorker(uuid.New()))

	onLoop(t, s, func() {
		require.Len(t, s.workers, 3)
	})
}

func TestScheduleRateLimitResult_ShouldRemoveFromQueue(t *testing.T) {
	// nil underlying result -> false
	r := &scheduleRateLimitResult{}
	require.False(t, r.shouldRemoveFromQueue())

	// nextRefillAt far enough in future -> true
	future := time.Now().UTC().Add(rateLimitedRequeueAfterThreshold + 250*time.Millisecond)
	r.rateLimitResult = &rateLimitResult{nextRefillAt: &future}
	require.True(t, r.shouldRemoveFromQueue())

	// nextRefillAt close -> false
	near := time.Now().UTC().Add(rateLimitedRequeueAfterThreshold - 250*time.Millisecond)
	r.rateLimitResult = &rateLimitResult{nextRefillAt: &near}
	require.False(t, r.shouldRemoveFromQueue())
}

func TestSelectSlotsFromPools_SkipsUsedAndStale(t *testing.T) {
	workerId := uuid.New()
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	used := newSlot(w, repo.SlotTypeDefault)
	used.used = true
	free := newSlot(w, repo.SlotTypeDefault)

	pool := &slotPool{worker: w, slotType: repo.SlotTypeDefault}
	pool.reset([]*slot{used, free}, time.Now().Add(defaultSlotExpiry))

	now := time.Now()
	require.Equal(t, 1, pool.freeCountAt(now), "used slots must not count as free")

	selected, ok := selectSlotsFromPools(
		map[string]*slotPool{repo.SlotTypeDefault: pool},
		defaultRequest(),
		now,
	)
	require.True(t, ok)
	require.Len(t, selected, 1)
	require.Same(t, free, selected[0])

	// the pool is exhausted now
	_, ok = selectSlotsFromPools(map[string]*slotPool{repo.SlotTypeDefault: pool}, defaultRequest(), now)
	require.False(t, ok)

	// a stale pool has no assignable capacity even with free slots
	stalePool := &slotPool{worker: w, slotType: repo.SlotTypeDefault}
	stalePool.reset([]*slot{newSlot(w, repo.SlotTypeDefault)}, time.Now().Add(-time.Second))

	require.Equal(t, 0, stalePool.freeCountAt(now))
	_, ok = selectSlotsFromPools(map[string]*slotPool{repo.SlotTypeDefault: stalePool}, defaultRequest(), now)
	require.False(t, ok)
}

func TestScheduler_AssignSingleton_RingWraparound(t *testing.T) {
	tenantId := uuid.New()
	workerId1 := uuid.New()
	workerId2 := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	w1 := &worker{ListActiveWorkersResult: testWorker(workerId1)}
	w2 := &worker{ListActiveWorkersResult: testWorker(workerId2)}

	// s1 is used/inactive, s2 is active
	s1 := newSlot(w1, repo.SlotTypeDefault)
	s1.used = true
	s2 := newSlot(w2, repo.SlotTypeDefault)

	a := seedActionPools(t, s, "A", s1, s2)
	onLoop(t, s, func() { a.ringOffset = 1 })

	qi := testQI(tenantId, "A", 1)
	res := assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.True(t, res.succeeded)
	require.False(t, res.noSlots)
	require.Equal(t, workerId2, res.workerId)
	require.NotZero(t, res.ackId)

	onLoop(t, s, func() {
		_, ok := s.unackedSlots[res.ackId]
		require.True(t, ok)
		require.Equal(t, 2, a.ringOffset, "assignment advances the ring")
	})
}

func TestScheduler_AssignSingleton_NoSlots(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	s1 := newSlot(w, repo.SlotTypeDefault)
	s1.used = true

	a := seedActionPools(t, s, "A", s1)

	qi := testQI(tenantId, "A", 1)
	res := assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.False(t, res.succeeded)
	require.True(t, res.noSlots)
}

func TestScheduler_AssignSingleton_StickyHardForcesRanking(t *testing.T) {
	tenantId := uuid.New()
	desiredWorkerId := uuid.New()
	otherWorkerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	wDesired := &worker{ListActiveWorkersResult: testWorker(desiredWorkerId)}
	wOther := &worker{ListActiveWorkersResult: testWorker(otherWorkerId)}

	// Put desired slot second and advance the ring; with HARD sticky it should
	// still be selected.
	otherSlot := newSlot(wOther, repo.SlotTypeDefault)
	desiredSlot := newSlot(wDesired, repo.SlotTypeDefault)

	a := seedActionPools(t, s, "A", otherSlot, desiredSlot)
	onLoop(t, s, func() { a.ringOffset = 1 })

	qi := testQI(tenantId, "A", 1)
	qi.Sticky = sqlcv1.V1StickyStrategyHARD
	qi.DesiredWorkerID = &desiredWorkerId

	res := assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.True(t, res.succeeded)
	require.Equal(t, desiredWorkerId, res.workerId)
}

func TestScheduler_AssignSingleton_EqualLabelsRoundRobin(t *testing.T) {
	tenantId := uuid.New()
	workerIds := []uuid.UUID{uuid.New(), uuid.New()}

	regionLabel := &sqlcv1.ListManyWorkerLabelsRow{
		Key:      "region",
		StrValue: sqlchelpers.TextFromStr("us-east-1"),
	}
	desired := []*sqlcv1.GetDesiredLabelsRow{{
		Key:        "region",
		StrValue:   sqlchelpers.TextFromStr("us-east-1"),
		Comparator: sqlcv1.WorkerLabelComparatorEQUAL,
		Weight:     10,
	}}

	workers := make([]*repo.ListActiveWorkersResult, len(workerIds))
	slots := make([]*slot, 0, len(workerIds)*2)

	for i, id := range workerIds {
		w := &repo.ListActiveWorkersResult{
			ID:     id,
			Name:   "w",
			Labels: []*sqlcv1.ListManyWorkerLabelsRow{regionLabel},
		}
		workers[i] = w
		ww := &worker{ListActiveWorkersResult: w}
		// Extra capacity so packing onto the first worker is not forced by slots.
		slots = append(slots, newSlot(ww, repo.SlotTypeDefault), newSlot(ww, repo.SlotTypeDefault))
	}

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	s.setWorkers(workers)
	a := seedActionPools(t, s, "A", slots...)

	first := assignOne(t, s, a, testQI(tenantId, "A", 1), desired, defaultRequest(), nil, nil)
	require.True(t, first.succeeded)

	second := assignOne(t, s, a, testQI(tenantId, "A", 2), desired, defaultRequest(), nil, nil)
	require.True(t, second.succeeded)
	require.NotEqual(t, first.workerId, second.workerId, "equal-affinity workers with free slots must not pack onto the same worker")
}

func TestScheduler_RankWorkerIds_StickyDoesNotRequirePoolsByWorker(t *testing.T) {
	tenantId := uuid.New()
	desiredWorkerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	// Candidate is listed for the action, but has no poolsByWorker entry yet.
	// Sticky ranking only needs the worker id, so it must not drop the candidate.
	qi := testQI(tenantId, "A", 1)
	qi.Sticky = sqlcv1.V1StickyStrategyHARD
	qi.DesiredWorkerID = &desiredWorkerId

	var ranked []uuid.UUID
	onLoop(t, s, func() {
		ranked, _ = s.rankWorkerIds(qi, nil, []uuid.UUID{desiredWorkerId})
	})
	require.Equal(t, []uuid.UUID{desiredWorkerId}, ranked)
}

func TestScheduler_RankWorkerIds_LabelsUseWorkersMap(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:   workerId,
		Name: "w",
		Labels: []*sqlcv1.ListManyWorkerLabelsRow{
			{
				Key:      "region",
				StrValue: sqlchelpers.TextFromStr("us-east-1"),
			},
		},
	}})

	qi := testQI(tenantId, "A", 1)
	labels := []*sqlcv1.GetDesiredLabelsRow{{
		Key:        "region",
		StrValue:   sqlchelpers.TextFromStr("us-east-1"),
		Comparator: sqlcv1.WorkerLabelComparatorEQUAL,
		Weight:     10,
	}}

	// No poolsByWorker entry — label ranking must still resolve the worker via s.workers.
	var ranked []uuid.UUID
	onLoop(t, s, func() {
		ranked, _ = s.rankWorkerIds(qi, labels, []uuid.UUID{workerId})
	})
	require.Equal(t, []uuid.UUID{workerId}, ranked)
}

func TestScheduler_AssignSingleton_RateLimitAckIsWiredIntoAck(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	sl := newSlot(w, repo.SlotTypeDefault)
	a := seedActionPools(t, s, "A", sl)
	qi := testQI(tenantId, "A", 1)

	ackCount := 0
	rlAck := func() { ackCount++ }

	res := assignOne(t, s, a, qi, nil, defaultRequest(), rlAck, nil)
	require.True(t, res.succeeded)

	s.ack([]int{res.ackId})
	require.Equal(t, 1, ackCount)
}

func TestScheduler_TryAssignBatch_NoActionSlots(t *testing.T) {
	tenantId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	qis := []*sqlcv1.V1QueueItem{
		testQI(tenantId, "missing", 1),
		testQI(tenantId, "missing", 2),
	}

	res, err := s.tryAssignBatch(context.Background(), "missing", qis, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, res, 2)
	for _, r := range res {
		require.True(t, r.noSlots)
		require.False(t, r.succeeded)
	}
}

func TestScheduler_Replenish_SkipsIfReplenishInProgress(t *testing.T) {
	tenantId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			t.Error("should not hit repo while another replenish is in flight")
			return nil, nil
		},
	})

	onLoop(t, s, func() { s.replenishing = true })

	require.NoError(t, s.replenish(context.Background(), false))
	require.NoError(t, s.replenish(context.Background(), true))

	// the in-flight cycle still owns the flag
	onLoop(t, s, func() { require.True(t, s.replenishing) })
}

func TestScheduler_TryAssign_NotBlockedByReplenishDBReads(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// the replenish DB read hangs until its 2s timeout on every cycle
	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	const (
		assignBudget = 500 * time.Millisecond
		numProbers   = 16
		probeFor     = 3 * time.Second
	)
	qis := []*sqlcv1.V1QueueItem{testQI(tenantId, "missing", 1)}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		s.loopReplenish(ctx)
	}()
	time.Sleep(1100 * time.Millisecond)

	probeCtx, stopProbing := context.WithTimeout(context.Background(), probeFor)
	defer stopProbing()

	var (
		mu         sync.Mutex
		maxLatency time.Duration
		wg         sync.WaitGroup
	)

	for i := 0; i < numProbers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for probeCtx.Err() == nil {
				start := time.Now()
				_, _ = s.tryAssignBatch(context.Background(), "missing", qis, nil, nil, nil, nil, nil)
				d := time.Since(start)

				mu.Lock()
				if d > maxLatency {
					maxLatency = d
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	cancel()
	<-loopDone

	t.Logf("max latency observed: %s", maxLatency)
	require.LessOrEqual(t, maxLatency, assignBudget,
		"tryAssignBatch was blocked by replenish DB reads: max latency %s", maxLatency)
}

func TestScheduler_TryAssignBatch_AssignsUntilExhausted(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	// two total slots
	sl1 := newSlot(w, repo.SlotTypeDefault)
	sl2 := newSlot(w, repo.SlotTypeDefault)

	seedActionPools(t, s, "A", sl1, sl2)

	qis := []*sqlcv1.V1QueueItem{
		testQI(tenantId, "A", 1),
		testQI(tenantId, "A", 2),
		testQI(tenantId, "A", 3),
	}

	res, err := s.tryAssignBatch(context.Background(), "A", qis, map[uuid.UUID][]*sqlcv1.GetDesiredLabelsRow{}, map[uuid.UUID]map[string]int32{}, nil, nil, nil)
	require.NoError(t, err)

	var assigned, noSlots int
	for _, r := range res {
		if r.succeeded {
			assigned++
		}
		if r.noSlots {
			noSlots++
		}
	}

	require.Equal(t, 2, assigned)
	require.Equal(t, 1, noSlots)
}

func TestScheduler_TryAssignBatch_RateLimitedSkipsAssignment(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	l := zerolog.Nop()
	s.rl = &rateLimiter{
		tenantId:     tenantId,
		l:            &l,
		unacked:      make(map[int64]rateLimitSet),
		unflushed:    make(rateLimitSet),
		dbRateLimits: rateLimitSet{"k": {key: "k", val: 0, nextRefillAt: ptrTime(time.Now().UTC().Add(10 * time.Second))}},
	}

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	sl := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", sl)

	qi := testQI(tenantId, "A", 100)
	qis := []*sqlcv1.V1QueueItem{qi}

	rls := map[int64]map[string]int32{
		qi.TaskID: {"k": 1},
	}

	res, err := s.tryAssignBatch(context.Background(), "A", qis, nil, map[uuid.UUID]map[string]int32{}, rls, nil, nil)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.False(t, res[0].succeeded)
	require.NotNil(t, res[0].rateLimitResult)
	require.False(t, res[0].noSlots)
}

func TestScheduler_TryAssign_GroupsAndFiltersTimedOut(t *testing.T) {
	tenantId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	workerA := &worker{ListActiveWorkersResult: testWorker(uuid.New())}
	workerB := &worker{ListActiveWorkersResult: testWorker(uuid.New())}

	// A and B each have one independently owned worker slot.
	seedActionPools(t, s, "A", newSlot(workerA, repo.SlotTypeDefault))
	seedActionPools(t, s, "B", newSlot(workerB, repo.SlotTypeDefault))

	timeoutQI := testQI(tenantId, "A", 1)
	timeoutQI.ScheduleTimeoutAt = ts(time.Now().UTC().Add(-1 * time.Second))

	a1 := testQI(tenantId, "A", 2)
	a2 := testQI(tenantId, "A", 3) // will be unassigned (only one slot)
	b1 := testQI(tenantId, "B", 4)

	ch := s.tryAssign(
		context.Background(),
		[]*sqlcv1.V1QueueItem{timeoutQI, a1, a2, b1},
		map[uuid.UUID][]*sqlcv1.GetDesiredLabelsRow{},
		map[uuid.UUID]map[string]int32{},
		nil,
		nil,
		nil,
	)

	var (
		assignedIDs  = map[int64]bool{}
		unassignedID = map[int64]bool{}
		timedOutID   = map[int64]bool{}
	)

	for r := range ch {
		for _, to := range r.schedulingTimedOut {
			timedOutID[to.TaskID] = true
		}
		for _, u := range r.unassigned {
			unassignedID[u.TaskID] = true
		}
		for _, a := range r.assigned {
			assignedIDs[a.QueueItem.TaskID] = true
		}
	}

	require.True(t, timedOutID[timeoutQI.TaskID])
	require.True(t, assignedIDs[a1.TaskID] || assignedIDs[a2.TaskID])   // one of them assigned
	require.True(t, unassignedID[a1.TaskID] || unassignedID[a2.TaskID]) // the other unassigned
	require.True(t, assignedIDs[b1.TaskID])
}

func TestScheduler_GetExtensionInput(t *testing.T) {
	tenantId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	qi1 := testQI(tenantId, "A", 1)
	qi2 := testQI(tenantId, "A", 2)

	in := s.getExtensionInput([]*assignResults{
		{unassigned: []*sqlcv1.V1QueueItem{qi1}},
		{unassigned: []*sqlcv1.V1QueueItem{}},
		{unassigned: []*sqlcv1.V1QueueItem{qi2}},
	})

	require.True(t, in.HasUnassignedStepRuns)

	in2 := s.getExtensionInput([]*assignResults{{unassigned: nil}})
	require.False(t, in2.HasUnassignedStepRuns)
}

func TestScheduler_GetSnapshotInput_CanceledContext(t *testing.T) {
	tenantId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	in, ok := s.getSnapshotInput(ctx)
	require.False(t, ok)
	require.Nil(t, in)
}

func TestScheduler_GetSnapshotInput_DerivesUsedSlotsFromCapacity(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 5},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 10},
			}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			// 3 of the 5 default slots are consumed by running tasks, so only 2 free
			// default slots make it into the in-memory pool; durable slots are idle
			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
				{ID: workerId, SlotType: repo.SlotTypeDefault, AvailableSlots: 2},
				{ID: workerId, SlotType: repo.SlotTypeDurable, AvailableSlots: 10},
			}, nil
		},
	})

	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:               workerId,
		Name:             "w1",
		TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 5, repo.SlotTypeDurable: 10},
	}})

	require.NoError(t, s.replenish(context.Background(), true))

	in, ok := s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.NotNil(t, in)
	require.Len(t, in.Workers, 1)
	require.Equal(t, workerId, in.Workers[workerId].WorkerId)
	require.Equal(t, 15, in.Workers[workerId].MaxRuns)

	util := in.WorkerSlotUtilization[workerId]
	require.NotNil(t, util)
	require.Equal(t, 3, util.UtilizedSlots)
	require.Equal(t, 12, util.NonUtilizedSlots)

	byType := in.WorkerSlotUtilizationByType[workerId]
	require.NotNil(t, byType)
	require.Equal(t, &SlotUtilization{UtilizedSlots: 3, NonUtilizedSlots: 2}, byType[repo.SlotTypeDefault])
	require.Equal(t, &SlotUtilization{UtilizedSlots: 0, NonUtilizedSlots: 10}, byType[repo.SlotTypeDurable])
}

func TestScheduler_GetSnapshotInput_DedupSlotsAcrossActions(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:               workerId,
		Name:             "w1",
		TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 3},
	}})

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	usedSlot := newSlot(w, repo.SlotTypeDefault)
	usedSlot.used = true
	unusedSlot := newSlot(w, repo.SlotTypeDefault)

	// both actions index the same worker pool
	seedActionPools(t, s, "A", usedSlot, unusedSlot)
	seedActionPools(t, s, "B", usedSlot, unusedSlot)

	in, ok := s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.NotNil(t, in)
	require.Len(t, in.Workers, 1)
	require.Equal(t, workerId, in.Workers[workerId].WorkerId)

	// the free slot must be counted once across both actions, so 3 total - 1 free = 2 used
	util := in.WorkerSlotUtilization[workerId]
	require.NotNil(t, util)
	require.Equal(t, 2, util.UtilizedSlots)
	require.Equal(t, 1, util.NonUtilizedSlots)
}

func TestScheduler_GetSnapshotInput_WarmupAndSaturation(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:               workerId,
		Name:             "w1",
		TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 3},
	}})

	// before any slots have entered the pool (i.e. before the first replenish), the worker
	// must report zero slots rather than full utilization
	in, ok := s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.Equal(t, &SlotUtilization{UtilizedSlots: 0, NonUtilizedSlots: 0}, in.WorkerSlotUtilization[workerId])

	// slots appear in the pool: the slot type warms up and utilization is derived from capacity
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	freeSlot := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", freeSlot)

	in, ok = s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.Equal(t, &SlotUtilization{UtilizedSlots: 2, NonUtilizedSlots: 1}, in.WorkerSlotUtilization[workerId])

	// the pool empties out (all slots assigned and flushed): the warmed type now reports
	// full utilization instead of a transient zero
	onLoop(t, s, func() {
		delete(s.actions, "A")
		s.pools[poolKey{workerId: workerId, slotType: repo.SlotTypeDefault}].reset(nil, time.Now().Add(defaultSlotExpiry))
	})

	in, ok = s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.Equal(t, &SlotUtilization{UtilizedSlots: 3, NonUtilizedSlots: 0}, in.WorkerSlotUtilization[workerId])

	// removing the worker prunes its warm state
	s.setWorkers([]*repo.ListActiveWorkersResult{})

	in, ok = s.getSnapshotInput(context.Background())
	require.True(t, ok)
	require.NotContains(t, in.WorkerSlotUtilization, workerId)
	onLoop(t, s, func() { require.Empty(t, s.warmedSlotTypes) })
}

// A worker whose only slot is assigned, flushed and replenished away before any
// snapshot runs is never seen with a slot in its pool. It must still report as
// saturated, and its slots must reach the worker label gauges.
func TestScheduler_GetSnapshotInput_ReportsWorkerSaturatedBeforeFirstSnapshot(t *testing.T) {
	ctx := context.Background()
	tenantId := uuid.New()
	workerId := uuid.New()

	available := map[uuid.UUID]map[string]int32{workerId: {repo.SlotTypeDefault: 1}}
	s := newTestScheduler(t, tenantId, starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:               workerId,
		Name:             "w1",
		Labels:           []*sqlcv1.ListManyWorkerLabelsRow{strLabel("pool", "gpu")},
		TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 1},
	}})

	require.NoError(t, s.replenish(ctx, true))

	var a *action
	onLoop(t, s, func() { a = s.actions["A"] })
	res := assignOne(t, s, a, testQI(tenantId, "A", 1), nil, defaultRequest(), nil, nil)
	require.True(t, res.succeeded)

	// the flush persists the assignment, so the next availability read finds no free slot
	available[workerId][repo.SlotTypeDefault] = 0
	s.ack([]int{res.ackId})
	require.NoError(t, s.replenish(ctx, false))

	in, ok := s.getSnapshotInput(ctx)
	require.True(t, ok)
	require.Equal(t, &SlotUtilization{UtilizedSlots: 1, NonUtilizedSlots: 0}, in.WorkerSlotUtilization[workerId])

	ext := NewPrometheusExtension(nil)
	t.Cleanup(func() { require.NoError(t, ext.CleanupTenant(tenantId)) })
	ext.ReportSnapshot(ctx, tenantId, in)

	series := map[LabelPairPromLabels]float64{defaultSeries("pool", "gpu"): 1}
	require.Equal(t, series, collectLabelPairSeries(t, prometheus.TenantWorkerLabelSlots, tenantId.String()))
	require.Equal(t, series, collectLabelPairSeries(t, prometheus.TenantUsedWorkerLabelSlots, tenantId.String()))
}

// A scheduler can first see a worker while every slot of a type is held by a
// running task, e.g. after an engine restart.
func TestScheduler_GetSnapshotInput_ReportsWorkerFullAtFirstReplenish(t *testing.T) {
	workerId := uuid.New()

	available := map[uuid.UUID]map[string]int32{workerId: {repo.SlotTypeDefault: 0, repo.SlotTypeDurable: 10}}
	s := newTestScheduler(t, uuid.New(), starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{{
		ID:               workerId,
		Name:             "w1",
		TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 5, repo.SlotTypeDurable: 10},
	}})

	require.NoError(t, s.replenish(context.Background(), true))

	in, ok := s.getSnapshotInput(context.Background())
	require.True(t, ok)

	byType := in.WorkerSlotUtilizationByType[workerId]
	require.Equal(t, &SlotUtilization{UtilizedSlots: 5, NonUtilizedSlots: 0}, byType[repo.SlotTypeDefault])
	require.Equal(t, &SlotUtilization{UtilizedSlots: 0, NonUtilizedSlots: 10}, byType[repo.SlotTypeDurable])
}

// Only an applied availability read warms a worker: one which joins after the
// read, or whose read fails, keeps reporting zero slots rather than saturation.
func TestScheduler_GetSnapshotInput_WorkerWithoutAvailabilityReadReportsNoSlots(t *testing.T) {
	ctx := context.Background()
	first, late := uuid.New(), uuid.New()
	activeWorker := func(id uuid.UUID) *repo.ListActiveWorkersResult {
		return &repo.ListActiveWorkersResult{ID: id, Name: "w", TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 3}}
	}
	utilization := func(s *Scheduler, id uuid.UUID) *SlotUtilization {
		in, ok := s.getSnapshotInput(ctx)
		require.True(t, ok)
		return in.WorkerSlotUtilization[id]
	}

	t.Run("joins_after_replenish", func(t *testing.T) {
		available := map[uuid.UUID]map[string]int32{first: {repo.SlotTypeDefault: 0}, late: {repo.SlotTypeDefault: 0}}
		s := newTestScheduler(t, uuid.New(), starvedActionRepo(available))
		s.setWorkers([]*repo.ListActiveWorkersResult{activeWorker(first)})

		require.NoError(t, s.replenish(ctx, true))
		s.addWorker(activeWorker(late))

		require.Equal(t, &SlotUtilization{UtilizedSlots: 3}, utilization(s, first))
		require.Equal(t, &SlotUtilization{}, utilization(s, late))

		require.NoError(t, s.replenish(ctx, true))
		require.Equal(t, &SlotUtilization{UtilizedSlots: 3}, utilization(s, late))
	})

	t.Run("availability_read_fails", func(t *testing.T) {
		ar := starvedActionRepo(map[uuid.UUID]map[string]int32{first: {repo.SlotTypeDefault: 0}})
		ar.listAvailableSlotsForWorkersAndTypesFn = func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			return nil, fmt.Errorf("boom")
		}
		s := newTestScheduler(t, uuid.New(), ar)
		s.setWorkers([]*repo.ListActiveWorkersResult{activeWorker(first)})

		require.Error(t, s.replenish(ctx, true))
		require.Equal(t, &SlotUtilization{}, utilization(s, first))
		onLoop(t, s, func() { require.Empty(t, s.warmedSlotTypes) })
	})
}

// A worker removed while a replenish is in flight must not have warm state
// written back for it when that cycle applies.
func TestScheduler_Replenish_DoesNotWarmWorkerRemovedMidCycle(t *testing.T) {
	for _, tt := range []struct {
		remove func(s *Scheduler, workerId uuid.UUID)
		name   string
	}{
		{name: "remove_worker", remove: func(s *Scheduler, workerId uuid.UUID) { s.removeWorker(workerId) }},
		{name: "set_workers", remove: func(s *Scheduler, _ uuid.UUID) { s.setWorkers(nil) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workerId := uuid.New()
			reading, resume := make(chan struct{}), make(chan struct{})

			ar := starvedActionRepo(map[uuid.UUID]map[string]int32{workerId: {repo.SlotTypeDefault: 0}})
			readAvailable := ar.listAvailableSlotsForWorkersAndTypesFn
			ar.listAvailableSlotsForWorkersAndTypesFn = func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
				close(reading)
				<-resume
				return readAvailable(ctx, tenantId, params)
			}

			s := newTestScheduler(t, uuid.New(), ar)
			s.setWorkers([]*repo.ListActiveWorkersResult{{
				ID:               workerId,
				Name:             "w1",
				TotalSlotsByType: map[string]int{repo.SlotTypeDefault: 1},
			}})

			done := make(chan error, 1)
			go func() { done <- s.replenish(context.Background(), true) }()

			<-reading
			tt.remove(s, workerId)
			close(resume)
			require.NoError(t, <-done)

			onLoop(t, s, func() { require.Empty(t, s.warmedSlotTypes) })
		})
	}
}

func TestScheduler_GetSnapshotInput_FallsBackToWalkedCountsWithoutCapacity(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	// no TotalSlots on the worker record
	s.setWorkers([]*repo.ListActiveWorkersResult{{ID: workerId, Name: "w1", Labels: nil}})

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	usedSlot := newSlot(w, repo.SlotTypeDefault)
	usedSlot.used = true
	unusedSlot := newSlot(w, repo.SlotTypeDefault)

	seedActionPools(t, s, "A", usedSlot, unusedSlot)

	in, ok := s.getSnapshotInput(context.Background())
	require.True(t, ok)

	util := in.WorkerSlotUtilization[workerId]
	require.NotNil(t, util)
	require.Equal(t, 1, util.UtilizedSlots)
	require.Equal(t, 1, util.NonUtilizedSlots)
}

func TestScheduler_IsTimedOut(t *testing.T) {
	tenantId := uuid.New()
	qi := testQI(tenantId, "A", 1)
	require.False(t, isTimedOut(qi))

	qi.ScheduleTimeoutAt = ts(time.Now().UTC().Add(-1 * time.Millisecond))
	require.True(t, isTimedOut(qi))

	qi.ScheduleTimeoutAt = ts(time.Now().UTC().Add(5 * time.Second))
	require.False(t, isTimedOut(qi))
}

func TestScheduler_LoopsExitOnCancel(t *testing.T) {
	tenantId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	doneRepl := make(chan struct{})
	go func() {
		s.loopReplenish(ctx)
		close(doneRepl)
	}()

	doneSnap := make(chan struct{})
	go func() {
		s.loopSnapshot(ctx)
		close(doneSnap)
	}()

	select {
	case <-doneRepl:
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("loopReplenish did not exit on cancel")
	}

	select {
	case <-doneSnap:
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("loopSnapshot did not exit on cancel")
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestScheduler_Start_Smoke(t *testing.T) {
	l := zerolog.Nop()
	cf := &sharedConfig{
		repo: &mockSchedulerRepo{assignment: &mockAssignmentRepo{}},
		l:    &l,
	}
	s := newScheduler(cf, uuid.New(), nil, &Extensions{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// should not block or panic even if canceled
	s.start(ctx)

	// ops against a dead run loop fail fast instead of hanging
	require.Eventually(t, func() bool {
		return !s.do(context.Background(), func() {})
	}, time.Second, 5*time.Millisecond)
}

func TestSelectSlotsFromPools_MissingTypeOrInsufficientUnitsFails(t *testing.T) {
	workerId := uuid.New()
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	one := newSlot(w, repo.SlotTypeDefault)

	pool := &slotPool{worker: w, slotType: repo.SlotTypeDefault}
	pool.reset([]*slot{one}, time.Now().Add(defaultSlotExpiry))
	poolsByType := map[string]*slotPool{repo.SlotTypeDefault: pool}

	now := time.Now()

	_, ok := selectSlotsFromPools(poolsByType, map[string]int32{repo.SlotTypeDurable: 1}, now)
	require.False(t, ok)

	_, ok = selectSlotsFromPools(poolsByType, map[string]int32{repo.SlotTypeDefault: 2}, now)
	require.False(t, ok)

	// a failed multi-type selection must not leak reservations from the types
	// which did have capacity
	_, ok = selectSlotsFromPools(poolsByType, map[string]int32{repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 1}, now)
	require.False(t, ok)
	require.Equal(t, 1, pool.freeCountAt(now))
}

func TestScheduler_AssignSingleton_MultiUnitSameType(t *testing.T) {
	s := newTestScheduler(t, uuid.New(), &mockAssignmentRepo{})
	workerId := uuid.New()
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	s1 := newSlot(w, repo.SlotTypeDefault)
	s2 := newSlot(w, repo.SlotTypeDefault)
	s3 := newSlot(w, repo.SlotTypeDefault)
	s3.used = true // ensure not selected

	a := seedActionPools(t, s, "A", s1, s2, s3)

	qi := testQI(uuid.New(), "A", 1)
	res := assignOne(t, s, a, qi, nil, map[string]int32{repo.SlotTypeDefault: 2}, nil, nil)
	require.True(t, res.succeeded)
	require.Equal(t, workerId, res.workerId)

	onLoop(t, s, func() {
		assigned := s.unackedSlots[res.ackId]
		require.NotNil(t, assigned)
		require.Len(t, assigned.slots, 2)
		for _, sl := range assigned.slots {
			require.True(t, sl.used)
		}
	})
}

func TestScheduler_AssignSingleton_MultiType(t *testing.T) {
	s := newTestScheduler(t, uuid.New(), &mockAssignmentRepo{})
	workerId := uuid.New()
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	def := newSlot(w, repo.SlotTypeDefault)
	dur := newSlot(w, repo.SlotTypeDurable)

	a := seedActionPools(t, s, "A", def, dur)

	qi := testQI(uuid.New(), "A", 1)
	res := assignOne(t, s, a, qi, nil, map[string]int32{repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 1}, nil, nil)
	require.True(t, res.succeeded)

	onLoop(t, s, func() {
		assigned := s.unackedSlots[res.ackId]
		require.NotNil(t, assigned)
		require.Len(t, assigned.slots, 2)

		gotTypes := map[string]bool{}
		for _, sl := range assigned.slots {
			gotTypes[sl.slotType] = true
		}
		require.True(t, gotTypes[repo.SlotTypeDefault])
		require.True(t, gotTypes[repo.SlotTypeDurable])
	})
}

func TestScheduler_Nack_CallsRateLimitNackOnce(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	sl := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", sl)
	takeSlot(t, s, sl)

	nackCount := 0
	onLoop(t, s, func() {
		s.unackedSlots[1] = &assignedSlots{
			slots:         []*slot{sl},
			rateLimitNack: func() { nackCount++ },
		}
	})

	s.nack([]int{1})
	s.nack([]int{1})

	require.Equal(t, 1, nackCount)
	onLoop(t, s, func() { require.False(t, sl.used) })
}

func TestScheduler_Replenish_MultipleSlotTypes_CallsRepoPerTypeAndPopulatesSlotsByWorker(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	called := map[string]int{}
	var calledMu sync.Mutex

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 2},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 2},
			}, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			calledMu.Lock()
			called[params.Slottype]++
			calledMu.Unlock()
			switch params.Slottype {
			case repo.SlotTypeDefault:
				return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 2}}, nil
			case repo.SlotTypeDurable:
				return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 2}}, nil
			default:
				return nil, fmt.Errorf("unexpected slot type %q", params.Slottype)
			}
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	err := s.replenish(context.Background(), true)
	require.NoError(t, err)

	require.Equal(t, 1, called[repo.SlotTypeDefault])
	require.Equal(t, 1, called[repo.SlotTypeDurable])

	var a *action
	onLoop(t, s, func() { a = s.actions["A"] })
	require.NotNil(t, a)
	actionSlots := slotsForAction(t, s, a)
	require.Len(t, actionSlots, 4)

	countByType := map[string]int{}
	for _, sl := range actionSlots {
		if sl.getWorkerId() != workerId {
			continue
		}
		countByType[sl.slotType]++
	}
	require.Equal(t, 2, countByType[repo.SlotTypeDefault])
	require.Equal(t, 2, countByType[repo.SlotTypeDurable])
}

// Each pool is judged on its own: a small pool of one slot type is rebuilt once it is half
// used, and again on every heuristic replenish while it has no free slot, even while a large
// pool of another type keeps most of the worker's slots free. A task that arrives once the
// database has released a slot is then assigned on its first pass.
func TestScheduler_Replenish_RebuildsEachPoolOnItsOwn(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	var availabilityReads atomic.Int32
	var defaultAvailable atomic.Int32
	defaultAvailable.Store(4)

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 4},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 100},
			}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			availabilityReads.Add(1)

			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
				{ID: workerId, SlotType: repo.SlotTypeDefault, AvailableSlots: defaultAvailable.Load()},
				{ID: workerId, SlotType: repo.SlotTypeDurable, AvailableSlots: 100},
			}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	require.NoError(t, s.replenish(context.Background(), true))
	require.Equal(t, int32(1), availabilityReads.Load())

	var a *action
	onLoop(t, s, func() { a = s.actions["A"] })
	require.NotNil(t, a)

	defaultFree := func() int {
		n := -1
		onLoop(t, s, func() { n = len(s.poolsByWorker[workerId][repo.SlotTypeDefault].free) })
		return n
	}

	taskId := int64(0)
	take := func(n int) {
		for i := 0; i < n; i++ {
			taskId++
			r := assignOne(t, s, a, testQI(tenantId, "A", taskId), nil, defaultRequest(), nil, nil)
			require.True(t, r.succeeded)
			s.ack([]int{r.ackId})
		}
	}

	// nothing taken: nothing to rebuild
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(1), availabilityReads.Load())

	// two of the four default slots taken while 100 of the worker's 104 slots stay free: the
	// default pool is half used and rebuilt from what the database now reports
	take(2)
	defaultAvailable.Store(2)
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(2), availabilityReads.Load(), "a half-used pool was not rebuilt")
	require.Equal(t, 2, defaultFree())

	// built with two free and both still free: left alone
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(2), availabilityReads.Load())

	// drained, and the database has nothing free either: rebuilt with no free slot, and
	// then rebuilt again on every heuristic replenish, since only a rebuild can see a release
	take(2)
	defaultAvailable.Store(0)
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(3), availabilityReads.Load(), "a drained pool was not rebuilt")
	require.Equal(t, 0, defaultFree())

	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(4), availabilityReads.Load(), "a pool built with no free slot was not rebuilt again")

	// the database releases a slot: the next heuristic replenish picks it up, a pool with
	// its one free slot still free is then left alone, and the next task is assigned on its
	// first pass
	defaultAvailable.Store(1)
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(5), availabilityReads.Load(), "a released slot was not picked up")
	require.Equal(t, 1, defaultFree())

	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, int32(5), availabilityReads.Load())

	take(1)
}

func TestScheduler_Replenish_UnackedCountsPerSlotType(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 2},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 2},
			}, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 2}}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	// Seed one unacked durable slot; should only reduce *durable* new-slot count.
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	unackedDurable := &slot{worker: w, slotType: repo.SlotTypeDurable, used: true}
	onLoop(t, s, func() {
		s.unackedSlots[1] = &assignedSlots{slots: []*slot{unackedDurable}}
	})

	err := s.replenish(context.Background(), true)
	require.NoError(t, err)

	var a *action
	onLoop(t, s, func() { a = s.actions["A"] })
	require.NotNil(t, a)

	countDefault := 0
	countDurable := 0
	foundUnacked := false
	for _, sl := range slotsForAction(t, s, a) {
		if sl.getWorkerId() != workerId {
			continue
		}

		switch sl.slotType {
		case repo.SlotTypeDefault:
			countDefault++
		case repo.SlotTypeDurable:
			countDurable++
			if sl == unackedDurable {
				foundUnacked = true
			}
		}
	}

	// default should be unaffected: 2 fresh default slots
	require.Equal(t, 2, countDefault)
	// durable should still total to 2, but include the unacked durable slot
	require.Equal(t, 2, countDurable)
	require.True(t, foundUnacked, "expected unacked durable slot to be carried forward into replenished slots")

	// the carried slot points at the rebuilt pool so a later nack can release it
	onLoop(t, s, func() {
		require.NotNil(t, unackedDurable.pool)
		require.Equal(t, repo.SlotTypeDurable, unackedDurable.pool.slotType)
		require.True(t, unackedDurable.used)
		require.Equal(t, 1, len(unackedDurable.pool.free))
	})
}

func TestScheduler_Replenish_SubtractsAcksDuringReplenish(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// The availability read reports 3 free slots, but an assignment acks while
	// the read is in flight: its slot must not be resurrected into the pool.
	availableRead := make(chan struct{})
	ackDone := make(chan struct{})

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			close(availableRead)
			<-ackDone
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 3}}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	// one outstanding assignment, not yet flushed
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	sl := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", sl)
	takeSlot(t, s, sl)
	onLoop(t, s, func() {
		s.unackedSlots[42] = &assignedSlots{slots: []*slot{sl}}
	})

	replenishDone := make(chan error, 1)
	go func() {
		replenishDone <- s.replenish(context.Background(), true)
	}()

	// ack the assignment while the availability read is in flight
	<-availableRead
	s.ack([]int{42})
	close(ackDone)

	require.NoError(t, <-replenishDone)

	onLoop(t, s, func() {
		pool := s.pools[poolKey{workerId: workerId, slotType: repo.SlotTypeDefault}]
		require.NotNil(t, pool)
		// 3 reported available - 1 acked during the read = 2 slots
		require.Len(t, pool.slots, 2)
		require.Len(t, pool.free, 2)
		require.False(t, s.replenishing)
		require.Nil(t, s.ackedDuringReplenish)
	})
}

func TestScheduler_Replenish_PropagatesRepoErrors(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()
	sentinel := fmt.Errorf("boom")

	requireFlagCleared := func(t *testing.T, s *Scheduler) {
		t.Helper()
		onLoop(t, s, func() {
			require.False(t, s.replenishing, "replenishing flag must be cleared on error")
		})
	}

	t.Run("ListActionsForWorkers", func(t *testing.T) {
		s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
			listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
				return nil, sentinel
			},
		})
		s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})
		err := s.replenish(context.Background(), true)
		require.ErrorIs(t, err, sentinel)
		requireFlagCleared(t, s)
	})

	t.Run("ListWorkerSlotConfigs", func(t *testing.T) {
		s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
			listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
				return []*sqlcv1.ListActionsForWorkersRow{
					{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
				}, nil
			},
			listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
				return nil, sentinel
			},
		})
		s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})
		err := s.replenish(context.Background(), true)
		require.ErrorIs(t, err, sentinel)
		requireFlagCleared(t, s)
	})

	t.Run("ListAvailableSlotsForWorkers", func(t *testing.T) {
		s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
			listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
				return []*sqlcv1.ListActionsForWorkersRow{
					{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
				}, nil
			},
			listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
				return []*sqlcv1.ListWorkerSlotConfigsRow{
					{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 2},
				}, nil
			},
			listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
				return nil, sentinel
			},
		})
		s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})
		err := s.replenish(context.Background(), true)
		require.ErrorIs(t, err, sentinel)
		requireFlagCleared(t, s)
	})
}

func TestScheduler_Replenish_CreatesActionAndSlots(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, gotTenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			require.Equal(t, tenantId, gotTenantId)
			require.Len(t, workerIds, 1)
			require.Equal(t, workerId, workerIds[0])

			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			require.Equal(t, repo.SlotTypeDefault, params.Slottype)
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{
				{ID: workerId, AvailableSlots: 3},
			}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	err := s.replenish(context.Background(), true)
	require.NoError(t, err)

	var a *action
	onLoop(t, s, func() { a = s.actions["A"] })
	require.NotNil(t, a)

	actionSlots := slotsForAction(t, s, a)
	require.Len(t, actionSlots, 3)
	require.Equal(t, 1, a.lastReplenishedWorkerCount)

	for _, sl := range actionSlots {
		require.Equal(t, workerId, sl.getWorkerId())
		require.Equal(t, repo.SlotTypeDefault, sl.slotType)
	}
}

func TestScheduler_Replenish_RemovesActionWhenWorkerPoolHasNoCapacity(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		// simulate no rows returned => no new slots written
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			require.Equal(t, repo.SlotTypeDefault, params.Slottype)
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	// all seeded capacity is consumed, so the action triggers a replenish
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	used := newSlot(w, repo.SlotTypeDefault)
	used.used = true

	seedActionPools(t, s, "A", used)

	err := s.replenish(context.Background(), false)
	require.NoError(t, err)

	onLoop(t, s, func() {
		_, ok := s.actions["A"]
		require.False(t, ok)
		require.Empty(t, s.pools[poolKey{workerId: workerId, slotType: repo.SlotTypeDefault}].slots)
	})
}

func TestScheduler_Replenish_RefreshesAllWorkerPoolsWhenTriggered(t *testing.T) {
	tenantId := uuid.New()

	// Chain topology: w1 registers {A, B}, w2 registers {B, C}, w3 registers {C, D}.
	// A stale pool on one worker triggers a refresh of the canonical inventory for
	// every active worker, including pools that serve existing actions.
	w1Id := uuid.New()
	w2Id := uuid.New()
	w3Id := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: w1Id, ActionId: sqlchelpers.TextFromStr("A")},
				{WorkerId: w1Id, ActionId: sqlchelpers.TextFromStr("B")},
				{WorkerId: w2Id, ActionId: sqlchelpers.TextFromStr("B")},
				{WorkerId: w2Id, ActionId: sqlchelpers.TextFromStr("C")},
				{WorkerId: w3Id, ActionId: sqlchelpers.TextFromStr("C")},
				{WorkerId: w3Id, ActionId: sqlchelpers.TextFromStr("D")},
			}, nil
		},
		// no new slots available, so replenish clears out all pools
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(w1Id), testWorker(w2Id), testWorker(w3Id)})

	w1 := &worker{ListActiveWorkersResult: testWorker(w1Id)}
	w2 := &worker{ListActiveWorkersResult: testWorker(w2Id)}
	w3 := &worker{ListActiveWorkersResult: testWorker(w3Id)}

	// seedAction creates an action whose pool the heuristic does not independently mark
	// for replenish (both slots free and worker count unchanged).
	seedAction := func(actionId string, workerCount int, w *worker) *action {
		a := seedActionPools(t, s, actionId,
			newSlot(w, repo.SlotTypeDefault),
			newSlot(w, repo.SlotTypeDefault),
		)

		onLoop(t, s, func() {
			a.lastReplenishedWorkerCount = workerCount
		})

		return a
	}

	seedAction("B", 2, w1)
	seedAction("C", 2, w2)
	actD := seedAction("D", 1, w3)

	// force w3's pool stale so D reports zero active slots
	onLoop(t, s, func() {
		s.pools[poolKey{workerId: w3Id, slotType: repo.SlotTypeDefault}].expiresAt = time.Now().Add(-time.Second)
	})

	require.NoError(t, s.replenish(context.Background(), false))

	// The refreshed worker inventory is authoritative; stale action-owned slots
	// are not carried into the new pools.
	require.NotNil(t, actD)
	onLoop(t, s, func() {
		for _, pool := range s.pools {
			require.Empty(t, pool.slots)
		}
		_, ok := s.actions["D"]
		require.False(t, ok)
	})
}

func TestScheduler_Replenish_DenseSharedActions(t *testing.T) {
	tenantId := uuid.New()

	const (
		numWorkers = 50
		numActions = 200
	)

	workerIds := make([]uuid.UUID, numWorkers)
	activeWorkers := make([]*repo.ListActiveWorkersResult, numWorkers)
	for i := range workerIds {
		workerIds[i] = uuid.New()
		activeWorkers[i] = testWorker(workerIds[i])
	}

	actionIds := make([]string, numActions)
	for i := range actionIds {
		actionIds[i] = fmt.Sprintf("action-%03d", i)
	}

	ar := &mockAssignmentRepo{
		// every worker registers every action
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, ids []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			rows := make([]*sqlcv1.ListActionsForWorkersRow, 0, numWorkers*numActions)
			for _, wid := range workerIds {
				for _, aid := range actionIds {
					rows = append(rows, &sqlcv1.ListActionsForWorkersRow{
						WorkerId: wid,
						ActionId: sqlchelpers.TextFromStr(aid),
					})
				}
			}
			return rows, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			rows := make([]*sqlcv1.ListAvailableSlotsForWorkersRow, 0, len(params.Workerids))
			for _, wid := range params.Workerids {
				rows = append(rows, &sqlcv1.ListAvailableSlotsForWorkersRow{ID: wid, AvailableSlots: 1})
			}
			return rows, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers(activeWorkers)

	require.NoError(t, s.replenish(context.Background(), true))

	onLoop(t, s, func() {
		require.Len(t, s.actions, numActions)

		for _, aid := range actionIds {
			a := s.actions[aid]
			require.NotNil(t, a, "action %s missing after replenish", aid)
			require.Len(t, a.workerIds, numWorkers, "action %s should index every worker", aid)
			require.Equal(t, numWorkers, a.lastReplenishedWorkerCount)
		}
		require.Len(t, s.pools, numWorkers)
	})
}

func BenchmarkScheduler_Replenish_DenseSharedActions(b *testing.B) {
	tenantId := uuid.New()

	const (
		numWorkers = 100
		numActions = 500
	)

	workerIds := make([]uuid.UUID, numWorkers)
	activeWorkers := make([]*repo.ListActiveWorkersResult, numWorkers)
	for i := range workerIds {
		workerIds[i] = uuid.New()
		activeWorkers[i] = testWorker(workerIds[i])
	}

	actionIds := make([]string, numActions)
	for i := range actionIds {
		actionIds[i] = fmt.Sprintf("action-%04d", i)
	}

	actionRows := make([]*sqlcv1.ListActionsForWorkersRow, 0, numWorkers*numActions)
	for _, wid := range workerIds {
		for _, aid := range actionIds {
			actionRows = append(actionRows, &sqlcv1.ListActionsForWorkersRow{
				WorkerId: wid,
				ActionId: sqlchelpers.TextFromStr(aid),
			})
		}
	}

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, ids []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return actionRows, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			rows := make([]*sqlcv1.ListAvailableSlotsForWorkersRow, 0, len(params.Workerids))
			for _, wid := range params.Workerids {
				rows = append(rows, &sqlcv1.ListAvailableSlotsForWorkersRow{ID: wid, AvailableSlots: 1})
			}
			return rows, nil
		},
	}

	l := zerolog.Nop()
	sr := &mockSchedulerRepo{assignment: ar}
	cf := &sharedConfig{repo: sr, l: &l}
	s := newScheduler(cf, tenantId, nil, &Extensions{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.run(ctx)

	s.setWorkers(activeWorkers)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.replenish(context.Background(), true); err != nil {
			b.Fatal(err)
		}
	}
}

func TestScheduler_Replenish_UpdatesAllActionIndexes(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("B")},
			}, nil
		},
		listAvailableSlotsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
			require.Equal(t, repo.SlotTypeDefault, params.Slottype)
			return []*sqlcv1.ListAvailableSlotsForWorkersRow{
				{ID: workerId, AvailableSlots: 2},
			}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	// Seed actions so the replenish-decision logic runs: A's capacity is fully
	// consumed (triggers), B's slot is free (does not); both indexes are updated.
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	usedSlot := newSlot(w, repo.SlotTypeDefault)
	usedSlot.used = true

	aA := seedActionPools(t, s, "A", usedSlot)
	aB := seedActionPools(t, s, "B", newSlot(w, repo.SlotTypeDefault))
	onLoop(t, s, func() {
		aA.lastReplenishedWorkerCount = 1
		aB.lastReplenishedWorkerCount = 1
	})

	err := s.replenish(context.Background(), false)
	require.NoError(t, err)

	onLoop(t, s, func() {
		a := s.actions["A"]
		b := s.actions["B"]
		require.NotNil(t, a)
		require.NotNil(t, b)
		require.Equal(t, []uuid.UUID{workerId}, a.workerIds)
		require.Equal(t, []uuid.UUID{workerId}, b.workerIds)
		require.Len(t, s.pools[poolKey{workerId: workerId, slotType: repo.SlotTypeDefault}].slots, 2)
	})
}

func TestScheduler_TryAssignBatch_ParkedRetryAfterReplenish(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	// action exists but its only slot is taken, and a replenish cycle is in flight
	sl := newSlot(w, repo.SlotTypeDefault)
	sl.used = true
	seedActionPools(t, s, "A", sl)
	onLoop(t, s, func() { s.replenishing = true })

	type batchResult struct {
		res []*assignSingleResult
		err error
	}
	resultCh := make(chan batchResult, 1)

	go func() {
		res, err := s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 1)}, nil, nil, nil, nil, nil)
		resultCh <- batchResult{res, err}
	}()

	// the batch misses and parks behind the in-flight cycle
	require.Eventually(t, func() bool {
		parked := false
		onLoop(t, s, func() { parked = len(s.afterReplenish) == 1 })
		return parked
	}, time.Second, time.Millisecond)

	select {
	case <-resultCh:
		t.Fatal("batch completed while parked")
	default:
	}

	// the cycle ends and capacity arrives: the parked retry must assign
	onLoop(t, s, func() {
		sl.pool.release(sl)
		s.endReplenishCycle()
	})

	select {
	case r := <-resultCh:
		require.NoError(t, r.err)
		require.Len(t, r.res, 1)
		require.True(t, r.res[0].succeeded, "parked retry should assign once capacity lands")
		require.False(t, r.res[0].noSlots)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for parked batch to complete")
	}
}

func TestScheduler_TryAssignBatch_ParkedRetryTimesOut(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	sl := newSlot(w, repo.SlotTypeDefault)
	sl.used = true
	seedActionPools(t, s, "A", sl)
	onLoop(t, s, func() { s.replenishing = true })

	start := time.Now()
	res, err := s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 1)}, nil, nil, nil, nil, nil)
	waited := time.Since(start)

	// the cycle never ends: the park must give up after its bounded wait and
	// report the miss rather than blocking behind a stalled replenish
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.False(t, res[0].succeeded)
	require.True(t, res[0].noSlots)
	require.GreaterOrEqual(t, waited, parkedAssignRetryTimeout)
	require.Less(t, waited, 10*parkedAssignRetryTimeout)

	// the cycle eventually ends with capacity available; the timed-out retry
	// must be a no-op — the result already belongs to the caller
	onLoop(t, s, func() {
		sl.pool.release(sl)
		s.endReplenishCycle()
	})

	onLoop(t, s, func() {
		require.Empty(t, s.unackedSlots, "timed-out parked retry must not assign")
		require.Equal(t, 1, len(sl.pool.free))
	})
	require.True(t, res[0].noSlots)
}

// An assignment that misses for lack of free slots of the requested type marks the action
// starved. The heuristic replenish that follows rebuilds its pools, and once the database
// has a slot of that type again, clears the marker and reports the restored capacity.
func TestScheduler_Replenish_RebuildsStarvedAction(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// the database holds the worker's only default slot until the test releases it
	var defaultAvailable atomic.Int32

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 1},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 10},
			}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
				{ID: workerId, SlotType: repo.SlotTypeDefault, AvailableSlots: defaultAvailable.Load()},
				{ID: workerId, SlotType: repo.SlotTypeDurable, AvailableSlots: 10},
			}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	var restored []string
	s.onCapacityRestored = func(queues []string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restored = append(restored, queues...)
	}

	// the worker's only default slot is used (assigned and acked, not yet
	// observed as released); its durable pool is idle
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	used := newSlot(w, repo.SlotTypeDefault)
	used.used = true
	slots := []*slot{used}
	for i := 0; i < 10; i++ {
		slots = append(slots, newSlot(w, repo.SlotTypeDurable))
	}
	a := seedActionPools(t, s, "A", slots...)
	onLoop(t, s, func() { a.lastReplenishedWorkerCount = 1 })

	defaultFree := func() int {
		n := -1
		onLoop(t, s, func() {
			n = len(s.poolsByWorker[workerId][repo.SlotTypeDefault].free)
		})
		return n
	}

	// control: the drained default pool is rebuilt, but the database has no default slot
	// either, and an action that has not missed is not starved: nothing is restored
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, 0, defaultFree())
	require.Empty(t, restored)
	onLoop(t, s, func() { require.False(t, a.IsStarved()) })

	// an assignment misses on the default type: the action is starved
	r := assignOne(t, s, a, testQI(tenantId, "A", 1), nil, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)
	onLoop(t, s, func() {
		require.True(t, a.IsStarved())
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {repo.SlotTypeDefault: {}}}, a.starved)
	})

	// the database releases the slot: the next heuristic replenish picks it up
	defaultAvailable.Store(1)
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, 1, defaultFree())
	onLoop(t, s, func() { require.False(t, s.actions["A"].IsStarved()) })

	// the queue the missed item came from is woken
	restoredMu.Lock()
	require.Equal(t, []string{"q"}, restored)
	restoredMu.Unlock()

	var a2 *action
	onLoop(t, s, func() { a2 = s.actions["A"] })
	r = assignOne(t, s, a2, testQI(tenantId, "A", 2), nil, defaultRequest(), nil, nil)
	require.True(t, r.succeeded)
}

// A rebuild that still leaves the starved type without free slots reports no
// restored capacity and leaves the marker set, so the next rebuild keeps
// trying and the misses in between request nothing.
func TestScheduler_Replenish_StarvedActionWithoutCapacityIsNotRestored(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	ar := &mockAssignmentRepo{
		listActionsForWorkersFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(ctx context.Context, tenantId uuid.UUID, workerIds []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 1},
				{WorkerID: workerId, SlotType: repo.SlotTypeDurable, MaxUnits: 10},
			}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(ctx context.Context, tenantId uuid.UUID, params sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
				{ID: workerId, SlotType: repo.SlotTypeDefault, AvailableSlots: 0},
				{ID: workerId, SlotType: repo.SlotTypeDurable, AvailableSlots: 10},
			}, nil
		},
	}

	s := newTestScheduler(t, tenantId, ar)
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	restoredCalls := 0
	s.onCapacityRestored = func(queues []string) { restoredCalls++ }

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	used := newSlot(w, repo.SlotTypeDefault)
	used.used = true
	a := seedActionPools(t, s, "A", used, newSlot(w, repo.SlotTypeDurable))

	r := assignOne(t, s, a, testQI(tenantId, "A", 1), nil, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)

	require.NoError(t, s.replenish(context.Background(), false))

	onLoop(t, s, func() {
		require.True(t, s.actions["A"].IsStarved(), "a fruitless rebuild must leave the marker set")
		require.Equal(t, 0, len(s.poolsByWorker[workerId][repo.SlotTypeDefault].free))
	})
	require.Equal(t, 0, restoredCalls)
}

// seedStickyConstrainedAction seeds action A on two workers: the sticky
// worker's only default slot is used, the other worker has one free default
// slot. It returns the action and a HARD sticky item pinned to the full worker.
func seedStickyConstrainedAction(t *testing.T, s *Scheduler, tenantId, stickyWorkerId, otherWorkerId uuid.UUID) (*action, *sqlcv1.V1QueueItem) {
	t.Helper()

	wSticky := &worker{ListActiveWorkersResult: testWorker(stickyWorkerId)}
	wOther := &worker{ListActiveWorkersResult: testWorker(otherWorkerId)}

	usedSticky := newSlot(wSticky, repo.SlotTypeDefault)
	usedSticky.used = true
	a := seedActionPools(t, s, "A", usedSticky, newSlot(wOther, repo.SlotTypeDefault))

	qi := testQI(tenantId, "A", 1)
	qi.Sticky = sqlcv1.V1StickyStrategyHARD
	qi.DesiredWorkerID = &stickyWorkerId

	return a, qi
}

// A HARD sticky item whose worker is full misses while another worker of the
// action has a free slot: the item is constrained, the action is not starved,
// so nothing is marked and no replenish is requested.
func TestScheduler_AssignSingleton_StickyHardMissWithFreeWorkerDoesNotStarve(t *testing.T) {
	tenantId := uuid.New()
	stickyWorkerId := uuid.New()
	otherWorkerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	a, qi := seedStickyConstrainedAction(t, s, tenantId, stickyWorkerId, otherWorkerId)

	r := assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)
	require.False(t, r.succeeded)

	onLoop(t, s, func() {
		require.False(t, a.IsStarved(), "a miss on the sticky worker alone must not mark the action starved while another worker has room")
	})
	require.Len(t, s.notifyReplenishCh, 0, "a constrained miss must not request a replenish")

	// the free slot is real: an unconstrained item on the same action takes it
	free := assignOne(t, s, a, testQI(tenantId, "A", 2), nil, defaultRequest(), nil, nil)
	require.True(t, free.succeeded)
	require.Equal(t, otherWorkerId, free.workerId)
}

// The same sticky miss with every worker of the action full is starvation: the
// action is marked and one replenish is requested.
func TestScheduler_AssignSingleton_StickyHardMissWithAllWorkersFullStarves(t *testing.T) {
	tenantId := uuid.New()
	stickyWorkerId := uuid.New()
	otherWorkerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	a, qi := seedStickyConstrainedAction(t, s, tenantId, stickyWorkerId, otherWorkerId)

	for _, sl := range slotsForAction(t, s, a) {
		if !sl.used {
			takeSlot(t, s, sl)
		}
	}

	r := assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)

	onLoop(t, s, func() {
		require.True(t, a.IsStarved())
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {repo.SlotTypeDefault: {}}}, a.starved)
	})
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	// a repeat miss in the same episode adds no request
	r = assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)
	require.Len(t, s.notifyReplenishCh, 0)
}

// A required label drops the only worker with a free slot: the miss is a
// constrained item, not starvation.
func TestScheduler_AssignSingleton_RequiredLabelMissWithFreeWorkerDoesNotStarve(t *testing.T) {
	tenantId := uuid.New()
	matchingWorkerId := uuid.New()
	otherWorkerId := uuid.New()

	regionLabel := func(region string) []*sqlcv1.ListManyWorkerLabelsRow {
		return []*sqlcv1.ListManyWorkerLabelsRow{{Key: "region", StrValue: sqlchelpers.TextFromStr(region)}}
	}
	matching := &repo.ListActiveWorkersResult{ID: matchingWorkerId, Name: "w", Labels: regionLabel("us-east-1")}
	other := &repo.ListActiveWorkersResult{ID: otherWorkerId, Name: "w", Labels: regionLabel("eu-west-1")}

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	s.setWorkers([]*repo.ListActiveWorkersResult{matching, other})

	// the matching worker is full; the non-matching worker has a free slot
	usedMatching := newSlot(&worker{ListActiveWorkersResult: matching}, repo.SlotTypeDefault)
	usedMatching.used = true
	a := seedActionPools(t, s, "A", usedMatching, newSlot(&worker{ListActiveWorkersResult: other}, repo.SlotTypeDefault))

	required := []*sqlcv1.GetDesiredLabelsRow{{
		Key:        "region",
		StrValue:   sqlchelpers.TextFromStr("us-east-1"),
		Comparator: sqlcv1.WorkerLabelComparatorEQUAL,
		Required:   true,
		Weight:     10,
	}}

	r := assignOne(t, s, a, testQI(tenantId, "A", 1), required, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)

	onLoop(t, s, func() {
		require.False(t, a.IsStarved(), "a miss on the label-matching workers alone must not mark the action starved while a dropped worker has room")
	})
	require.Len(t, s.notifyReplenishCh, 0)

	// with the dropped worker full too, the same miss is starvation
	takeSlot(t, s, slotsForAction(t, s, a)[1])
	r = assignOne(t, s, a, testQI(tenantId, "A", 2), required, defaultRequest(), nil, nil)
	require.True(t, r.noSlots)
	onLoop(t, s, func() { require.True(t, a.IsStarved()) })
	require.Len(t, s.notifyReplenishCh, 1)
}

// A constrained sticky miss, one where the sticky worker is full while another
// worker of the action has a free slot, is not starvation and must not mark
// the action: a marked entry would be restored by every rebuild (the free slot
// on the other worker satisfies it), wake the queue, miss again on the sticky
// worker, re-mark and request the next replenish, spinning the replenish loop.
// A heuristic rebuild after a constrained miss must restore nothing, wake
// nothing, and the retry must request nothing.
func TestScheduler_Replenish_ConstrainedStickyMissDoesNotSpin(t *testing.T) {
	tenantId := uuid.New()
	stickyWorkerId := uuid.New()
	otherWorkerId := uuid.New()

	// the database agrees with the seeded pools: sticky worker full, other free
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
		listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{
				{WorkerId: stickyWorkerId, ActionId: sqlchelpers.TextFromStr("A")},
				{WorkerId: otherWorkerId, ActionId: sqlchelpers.TextFromStr("A")},
			}, nil
		},
		listWorkerSlotConfigsFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{
				{WorkerID: stickyWorkerId, SlotType: repo.SlotTypeDefault, MaxUnits: 1},
				{WorkerID: otherWorkerId, SlotType: repo.SlotTypeDefault, MaxUnits: 1},
			}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{
				{ID: stickyWorkerId, SlotType: repo.SlotTypeDefault, AvailableSlots: 0},
				{ID: otherWorkerId, SlotType: repo.SlotTypeDefault, AvailableSlots: 1},
			}, nil
		},
	})
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(stickyWorkerId), testWorker(otherWorkerId)})

	var restoredMu sync.Mutex
	restoredCalls := 0
	s.onCapacityRestored = func([]string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restoredCalls++
	}
	restoredCount := func() int {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		return restoredCalls
	}

	a, qi := seedStickyConstrainedAction(t, s, tenantId, stickyWorkerId, otherWorkerId)
	// the sticky worker's pool has no free slot, so the heuristic replenish below
	// rebuilds the action's pools whether or not it is marked
	onLoop(t, s, func() { a.lastReplenishedWorkerCount = 2 })

	require.True(t, assignOne(t, s, a, qi, nil, defaultRequest(), nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a constrained miss must not request a replenish")

	for round := 1; round <= 2; round++ {
		require.NoError(t, s.replenish(context.Background(), false))
		require.Equal(t, 0, restoredCount(), "rebuild %d restored a queue for a constrained item", round)

		var current *action
		onLoop(t, s, func() {
			current = s.actions["A"]
			require.False(t, current.IsStarved())
			require.Len(t, s.poolsByWorker[otherWorkerId][repo.SlotTypeDefault].free, 1, "the rebuilt pools still have the free slot the item cannot use")
		})

		require.True(t, assignOne(t, s, current, qi, nil, defaultRequest(), nil, nil).noSlots)
		require.Len(t, s.notifyReplenishCh, 0, "retry after rebuild %d requested a replenish", round)
	}
}

// An assignment batch that misses requests a replenish; one that assigns does
// not.
func TestScheduler_TryAssignBatch_NotifiesReplenishOnMiss(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	free := newSlot(w, repo.SlotTypeDefault)
	seedActionPools(t, s, "A", free)

	res, err := s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 1)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].succeeded)
	require.Len(t, s.notifyReplenishCh, 0, "a batch that assigns must not request a replenish")

	// the pool is now drained: the next batch misses and requests one
	res, err = s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 2)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	// the action is already marked starved: a repeated miss does not request again
	res, err = s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 3)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a miss on an action already marked starved must not request a replenish")

	// an unknown action misses and requests one too (a replenish is what discovers it)
	res, err = s.tryAssignBatch(context.Background(), "B", []*sqlcv1.V1QueueItem{testQI(tenantId, "B", 4)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
}

// The batch-flush assignment path requests a replenish on a miss like the
// regular path does; a flush that assigns does not.
func TestScheduler_TryAssignBatchQueueItem_NotifiesReplenishOnMiss(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	seedActionPools(t, s, "A", newSlot(w, repo.SlotTypeDefault))

	res, err := s.tryAssignBatchQueueItem(context.Background(), testQI(tenantId, "A", 1), nil)
	require.NoError(t, err)
	require.True(t, res.succeeded)
	require.Len(t, s.notifyReplenishCh, 0, "a flush that assigns must not request a replenish")

	// the only default slot is taken: the next flush misses and requests one
	res, err = s.tryAssignBatchQueueItem(context.Background(), testQI(tenantId, "A", 2), nil)
	require.NoError(t, err)
	require.True(t, res.noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	// the action is already marked starved: a repeated miss does not request again
	res, err = s.tryAssignBatchQueueItem(context.Background(), testQI(tenantId, "A", 3), nil)
	require.NoError(t, err)
	require.True(t, res.noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a miss on an action already marked starved must not request a replenish")

	// an unknown action requests a replenish on its first miss and is recorded
	// on a placeholder like the regular path does; a second miss on it does not
	res, err = s.tryAssignBatchQueueItem(context.Background(), testQI(tenantId, "B", 4), nil)
	require.NoError(t, err)
	require.True(t, res.noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh
	onLoop(t, s, func() { require.True(t, s.actions["B"].IsStarved()) })

	res, err = s.tryAssignBatchQueueItem(context.Background(), testQI(tenantId, "B", 5), nil)
	require.NoError(t, err)
	require.True(t, res.noSlots)
	require.Len(t, s.notifyReplenishCh, 0)
}

// Under saturation (misses keep arriving while no rebuild finds room) a
// replenish is requested once per starvation episode, not once per miss or
// per rebuild: the marker set by the first miss suppresses requests, a
// fruitless rebuild leaves it set, and only a rebuild that fits the need
// restores and clears it, after which the next miss requests exactly once. So
// sustained saturation costs the one request that opened the episode, while
// a fresh drain still gets an immediate replenish.
func TestScheduler_NotifyReplenish_OncePerStarvationEpisode(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// a saturated default pool next to an idle durable one keeps the action
	// alive across rebuilds without giving the starved need room
	available := map[uuid.UUID]map[string]int32{
		workerId: {repo.SlotTypeDefault: 0, repo.SlotTypeDurable: 1},
	}
	s := newTestScheduler(t, tenantId, starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	var restored []string
	s.onCapacityRestored = func(queues []string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restored = append(restored, queues...)
	}
	restoredQueues := func() []string {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		return append([]string(nil), restored...)
	}

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	used := newSlot(w, repo.SlotTypeDefault)
	used.used = true
	seedActionPools(t, s, "A", used, newSlot(w, repo.SlotTypeDurable))

	assign := func(taskId int64) *assignSingleResult {
		t.Helper()
		var current *action
		onLoop(t, s, func() { current = s.actions["A"] })
		return assignOne(t, s, current, testQI(tenantId, "A", taskId), nil, defaultRequest(), nil, nil)
	}
	miss := func(taskId int64) {
		t.Helper()
		require.True(t, assign(taskId).noSlots)
	}
	starved := func() bool {
		var starved bool
		onLoop(t, s, func() { starved = s.actions["A"].IsStarved() })
		return starved
	}

	// the first miss marks the action starved and requests a replenish
	miss(1)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	// repeated misses while marked request nothing
	for taskId := int64(2); taskId <= 4; taskId++ {
		miss(taskId)
		require.Len(t, s.notifyReplenishCh, 0, "miss %d requested a replenish while the action was already marked starved", taskId)
	}

	// the requested (heuristic) replenish rebuilds the starved action and
	// finds no room: nothing is restored and the marker stays set, so the
	// misses that follow still request nothing
	require.NoError(t, s.replenish(context.Background(), false))
	require.Empty(t, restoredQueues())
	require.True(t, starved(), "a fruitless rebuild must leave the marker set")
	miss(5)
	require.Len(t, s.notifyReplenishCh, 0, "a miss after a fruitless rebuild must not request a replenish")

	// a fruitless forced rebuild (the ticker) behaves the same way
	require.NoError(t, s.replenish(context.Background(), true))
	require.Empty(t, restoredQueues())
	require.True(t, starved())
	miss(6)
	require.Len(t, s.notifyReplenishCh, 0)

	// the database frees a default slot: the next rebuild restores the need,
	// clears the marker and wakes the queue
	available[workerId][repo.SlotTypeDefault] = 1
	require.NoError(t, s.replenish(context.Background(), true))
	require.Equal(t, []string{"q"}, restoredQueues())
	require.False(t, starved())

	// the woken queue takes the slot; the miss after that opens a new episode
	// and requests exactly once, the ones after it do not
	require.True(t, assign(7).succeeded)
	require.Len(t, s.notifyReplenishCh, 0, "an assignment must not request a replenish")
	miss(8)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh
	miss(9)
	require.Len(t, s.notifyReplenishCh, 0)
}

// requestOf is a slot request of one unit of each given type.
func requestOf(types ...string) map[string]int32 {
	request := make(map[string]int32, len(types))
	for _, slotType := range types {
		request[slotType] = 1
	}
	return request
}

// typeSetOf is the starvation key of the given slot types.
func typeSetOf(types ...string) slotTypeSetKey {
	key, _ := slotTypeSetOf(requestOf(types...))
	return key
}

// MarkStarved records one entry per (queue, slot-type set) and reports only
// the first miss on each entry: a repeat on an existing entry is not a new
// marking, while a type set the queue has not recorded is, even when the
// action is already starved for other sets or other queues.
func TestAction_MarkStarved_RecordsSlotTypeSetsPerQueue(t *testing.T) {
	a := &action{}
	require.False(t, a.IsStarved())

	require.True(t, a.MarkStarved("q1", map[string]int32{repo.SlotTypeDefault: 2}), "the first miss records the entry")
	require.True(t, a.IsStarved())
	require.False(t, a.MarkStarved("q1", map[string]int32{repo.SlotTypeDefault: 1}), "a repeat miss on a recorded entry is not a new marking")
	require.True(t, a.MarkStarved("q2", requestOf(repo.SlotTypeDurable)), "another queue is an entry of its own")
	require.True(t, a.MarkStarved("q1", requestOf(repo.SlotTypeDurable)), "a fresh type set on a starved queue is an entry of its own")

	// a request for several types is one entry whatever the map order; units do
	// not distinguish entries
	require.True(t, a.MarkStarved("q2", map[string]int32{repo.SlotTypeDefault: 3, repo.SlotTypeDurable: 1}))
	require.False(t, a.MarkStarved("q2", map[string]int32{repo.SlotTypeDurable: 2, repo.SlotTypeDefault: 1}))

	// a zero-unit type is not requested, so it does not change the entry
	require.False(t, a.MarkStarved("q1", map[string]int32{repo.SlotTypeDefault: 1, "gpu": 0}))

	require.Equal(t, map[string]map[slotTypeSetKey]struct{}{
		"q1": {
			repo.SlotTypeDefault: {},
			repo.SlotTypeDurable: {},
		},
		"q2": {
			repo.SlotTypeDurable: {},
			typeSetOf(repo.SlotTypeDefault, repo.SlotTypeDurable): {},
		},
	}, a.starved, "units are not kept, only the type sets")

	// a request with no units records nothing and marks nothing
	b := &action{}
	require.False(t, b.MarkStarved("q", map[string]int32{repo.SlotTypeDefault: 0}))
	require.False(t, b.MarkStarved("q", nil))
	require.False(t, b.IsStarved())
}

// slotTypeSetOf encodes a single-type request as the type itself and a
// multi-type request as its sorted types, so map order does not matter.
func TestSlotTypeSetOf(t *testing.T) {
	key, ok := slotTypeSetOf(requestOf(repo.SlotTypeDefault))
	require.True(t, ok)
	require.Equal(t, slotTypeSetKey(repo.SlotTypeDefault), key)
	require.Equal(t, []string{repo.SlotTypeDefault}, key.types())

	key, ok = slotTypeSetOf(map[string]int32{"gpu": 1, repo.SlotTypeDurable: 1, repo.SlotTypeDefault: 0})
	require.True(t, ok)
	require.Equal(t, typeSetOf(repo.SlotTypeDurable, "gpu"), key)
	require.Equal(t, []string{repo.SlotTypeDurable, "gpu"}, key.types())

	_, ok = slotTypeSetOf(map[string]int32{repo.SlotTypeDefault: 0})
	require.False(t, ok)

	// the key of the common single-type request is the type string itself
	request := requestOf(repo.SlotTypeDefault)
	require.Zero(t, testing.AllocsPerRun(100, func() { slotTypeSetOf(request) }), "a single-type request must not allocate")
}

// RestoreStarved clears an entry when one worker has a free slot of every type
// in its set, however many, reports the queues with a cleared entry, and leaves
// every other entry in place.
func TestAction_RestoreStarved(t *testing.T) {
	worker1 := uuid.New()
	worker2 := uuid.New()
	w1 := &worker{ListActiveWorkersResult: testWorker(worker1)}
	w2 := &worker{ListActiveWorkersResult: testWorker(worker2)}
	now := time.Now()

	pool := func(w *worker, slotType string, free, used int) *slotPool {
		p := &slotPool{worker: w, slotType: slotType}
		slots := make([]*slot, 0, free+used)
		for i := 0; i < free; i++ {
			slots = append(slots, newSlot(w, slotType))
		}
		for i := 0; i < used; i++ {
			sl := newSlot(w, slotType)
			sl.used = true
			slots = append(slots, sl)
		}
		p.reset(slots, now.Add(defaultSlotExpiry))
		return p
	}

	// worker1 has one free default slot and a drained durable pool; worker2
	// the reverse, so each type is free on exactly one worker
	poolsByWorker := map[uuid.UUID]map[string]*slotPool{
		worker1: {
			repo.SlotTypeDefault: pool(w1, repo.SlotTypeDefault, 1, 2),
			repo.SlotTypeDurable: pool(w1, repo.SlotTypeDurable, 0, 1),
		},
		worker2: {
			repo.SlotTypeDefault: pool(w2, repo.SlotTypeDefault, 0, 1),
			repo.SlotTypeDurable: pool(w2, repo.SlotTypeDurable, 1, 0),
		},
	}
	workerIds := []uuid.UUID{worker1, worker2}

	cases := []struct {
		name       string
		types      []string
		workerIds  []uuid.UUID
		at         time.Time
		restorable bool
	}{
		{name: "single type free on the first worker", types: []string{repo.SlotTypeDefault}, restorable: true},
		{name: "single type free on the second worker", types: []string{repo.SlotTypeDurable}, restorable: true},
		{name: "type without a pool anywhere", types: []string{"gpu"}, restorable: false},
		{name: "types free on different workers only", types: []string{repo.SlotTypeDefault, repo.SlotTypeDurable}, restorable: false},
		{name: "free slot only on a worker outside the action", types: []string{repo.SlotTypeDefault}, workerIds: []uuid.UUID{worker2}, restorable: false},
		{name: "stale pools have no free slots", types: []string{repo.SlotTypeDefault}, at: now.Add(2 * defaultSlotExpiry), restorable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids := tc.workerIds
			if ids == nil {
				ids = workerIds
			}
			at := tc.at
			if at.IsZero() {
				at = now
			}

			a := &action{}
			require.True(t, a.MarkStarved("q", requestOf(tc.types...)))
			queues := a.RestoreStarved(poolsByWorker, ids, at)

			if tc.restorable {
				require.Equal(t, []string{"q"}, queues)
				require.False(t, a.IsStarved(), "a restored queue is cleared")
			} else {
				require.Empty(t, queues)
				require.True(t, a.IsStarved(), "a queue no worker can serve stays marked")
			}
		})
	}

	t.Run("types free on one worker", func(t *testing.T) {
		// give worker2 a free default slot next to its free durable one
		poolsByWorker[worker2][repo.SlotTypeDefault] = pool(w2, repo.SlotTypeDefault, 1, 0)
		defer func() { poolsByWorker[worker2][repo.SlotTypeDefault] = pool(w2, repo.SlotTypeDefault, 0, 1) }()

		a := &action{}
		require.True(t, a.MarkStarved("q", requestOf(repo.SlotTypeDefault, repo.SlotTypeDurable)))
		require.Equal(t, []string{"q"}, a.RestoreStarved(poolsByWorker, workerIds, now))
		require.False(t, a.IsStarved())
	})

	t.Run("only the restored entries are cleared", func(t *testing.T) {
		a := &action{}
		a.MarkStarved("fits", map[string]int32{repo.SlotTypeDefault: 3})
		a.MarkStarved("starve", requestOf(repo.SlotTypeDefault, repo.SlotTypeDurable))

		require.Equal(t, []string{"fits"}, a.RestoreStarved(poolsByWorker, workerIds, now), "one free slot restores a queue whatever its items' units")
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{
			"starve": {typeSetOf(repo.SlotTypeDefault, repo.SlotTypeDurable): {}},
		}, a.starved)
	})

	t.Run("a queue with a mix of entries is woken for the one that fits", func(t *testing.T) {
		a := &action{}
		a.MarkStarved("q", requestOf(repo.SlotTypeDefault))
		a.MarkStarved("q", requestOf("gpu"))

		require.Equal(t, []string{"q"}, a.RestoreStarved(poolsByWorker, workerIds, now), "a free slot for one of the queue's entries wakes the queue")
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {"gpu": {}}}, a.starved, "the entry no worker can serve stays")
		require.True(t, a.IsStarved())
	})
}

// starvedActionRepo serves action "A" on every worker in available, with the
// given free slots per worker and slot type.
func starvedActionRepo(available map[uuid.UUID]map[string]int32) *mockAssignmentRepo {
	return &mockAssignmentRepo{
		listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			rows := make([]*sqlcv1.ListActionsForWorkersRow, 0, len(available))
			for workerId := range available {
				rows = append(rows, &sqlcv1.ListActionsForWorkersRow{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")})
			}
			return rows, nil
		},
		listWorkerSlotConfigsFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			var rows []*sqlcv1.ListWorkerSlotConfigsRow
			for workerId, byType := range available {
				for slotType, n := range byType {
					rows = append(rows, &sqlcv1.ListWorkerSlotConfigsRow{WorkerID: workerId, SlotType: slotType, MaxUnits: n})
				}
			}
			return rows, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			var rows []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow
			for workerId, byType := range available {
				for slotType, n := range byType {
					rows = append(rows, &sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{ID: workerId, SlotType: slotType, AvailableSlots: n})
				}
			}
			return rows, nil
		},
	}
}

// Queues are woken per request: a queue whose missed request now fits is woken
// even when another queue's request on the same action is still starved.
func TestScheduler_Replenish_RestoresQueuesPerRequest(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// the rebuild frees a default slot; durable stays full
	s := newTestScheduler(t, tenantId, starvedActionRepo(map[uuid.UUID]map[string]int32{
		workerId: {repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 0},
	}))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	var restored []string
	s.onCapacityRestored = func(queues []string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restored = append(restored, queues...)
	}

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	usedDefault := newSlot(w, repo.SlotTypeDefault)
	usedDefault.used = true
	usedDurable := newSlot(w, repo.SlotTypeDurable)
	usedDurable.used = true
	a := seedActionPools(t, s, "A", usedDefault, usedDurable)

	defaultItem := testQI(tenantId, "A", 1)
	defaultItem.Queue = "default-queue"
	durableItem := testQI(tenantId, "A", 2)
	durableItem.Queue = "durable-queue"

	require.True(t, assignOne(t, s, a, defaultItem, nil, defaultRequest(), nil, nil).noSlots)
	require.True(t, assignOne(t, s, a, durableItem, nil, map[string]int32{repo.SlotTypeDurable: 1}, nil, nil).noSlots)

	require.NoError(t, s.replenish(context.Background(), false))

	restoredMu.Lock()
	require.Equal(t, []string{"default-queue"}, restored, "only the queue whose request fits is woken")
	restoredMu.Unlock()

	// no worker has a free durable slot, so the durable queue stays marked
	onLoop(t, s, func() {
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"durable-queue": {repo.SlotTypeDurable: {}}}, s.actions["A"].starved)
	})
	require.True(t, assignOne(t, s, a, defaultItem, nil, defaultRequest(), nil, nil).succeeded)
}

// Items on one queue that miss on different slot types are separate entries:
// a rebuild that frees one of the types wakes the queue and clears that entry
// while the other, still drained, stays recorded. A union of the queue's types
// would leave the schedulable item waiting for the next poll.
func TestScheduler_Replenish_RestoresMixedQueuePerTypeSet(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// the rebuild frees a default slot; durable stays full
	s := newTestScheduler(t, tenantId, starvedActionRepo(map[uuid.UUID]map[string]int32{
		workerId: {repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 0},
	}))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	var restored []string
	s.onCapacityRestored = func(queues []string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restored = append(restored, queues...)
	}

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	usedDefault := newSlot(w, repo.SlotTypeDefault)
	usedDefault.used = true
	usedDurable := newSlot(w, repo.SlotTypeDurable)
	usedDurable.used = true
	a := seedActionPools(t, s, "A", usedDefault, usedDurable)

	defaultItem := testQI(tenantId, "A", 1)
	durableItem := testQI(tenantId, "A", 2)
	require.Equal(t, defaultItem.Queue, durableItem.Queue, "both items are on one queue")

	require.True(t, assignOne(t, s, a, defaultItem, nil, defaultRequest(), nil, nil).noSlots)
	require.True(t, assignOne(t, s, a, durableItem, nil, requestOf(repo.SlotTypeDurable), nil, nil).noSlots)
	onLoop(t, s, func() {
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {
			repo.SlotTypeDefault: {},
			repo.SlotTypeDurable: {},
		}}, a.starved)
	})
	require.Len(t, s.notifyReplenishCh, 1, "the two misses coalesce into one request")
	<-s.notifyReplenishCh

	require.NoError(t, s.replenish(context.Background(), false))

	restoredMu.Lock()
	require.Equal(t, []string{"q"}, restored, "the queue is woken for the item whose type is free")
	restoredMu.Unlock()

	// the durable entry stays: no worker has a free durable slot
	onLoop(t, s, func() {
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {repo.SlotTypeDurable: {}}}, s.actions["A"].starved)
	})
	require.True(t, assignOne(t, s, a, defaultItem, nil, defaultRequest(), nil, nil).succeeded)
	require.True(t, assignOne(t, s, a, durableItem, nil, requestOf(repo.SlotTypeDurable), nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a repeated miss on the recorded durable entry must not request a replenish")
}

// A miss on a slot type that has just drained requests a replenish even while
// the action is starved for another type: the request gate is per entry, so a
// persistently drained default pool does not keep durable work waiting for the
// forced replenish. A repeated miss on the recorded type still requests
// nothing.
func TestScheduler_AssignSingleton_FreshDrainOfAnotherTypeRequestsReplenish(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}

	// default starts drained; durable has one free slot
	usedDefault := newSlot(w, repo.SlotTypeDefault)
	usedDefault.used = true
	a := seedActionPools(t, s, "A", usedDefault, newSlot(w, repo.SlotTypeDurable))

	durable := requestOf(repo.SlotTypeDurable)

	require.True(t, assignOne(t, s, a, testQI(tenantId, "A", 1), nil, defaultRequest(), nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 1, "the first miss on the drained default type requests a replenish")
	<-s.notifyReplenishCh

	require.True(t, assignOne(t, s, a, testQI(tenantId, "A", 2), nil, defaultRequest(), nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a repeated default miss must not request again")

	// durable drains while default stays drained
	require.True(t, assignOne(t, s, a, testQI(tenantId, "A", 3), nil, durable, nil, nil).succeeded)
	require.Len(t, s.notifyReplenishCh, 0, "an assignment must not request a replenish")

	require.True(t, assignOne(t, s, a, testQI(tenantId, "A", 4), nil, durable, nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 1, "the first miss on the freshly drained durable type must request a replenish while default is still starved")
	<-s.notifyReplenishCh
	onLoop(t, s, func() {
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {
			repo.SlotTypeDefault: {},
			repo.SlotTypeDurable: {},
		}}, a.starved)
	})

	require.True(t, assignOne(t, s, a, testQI(tenantId, "A", 5), nil, durable, nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "a repeated durable miss must not request again")
}

// An item asking for more units than any worker has free is not starvation
// while a slot of its type is free: it must not mark the action or request a
// replenish, rebuilds must not restore and wake its queue for it, and it must
// not stand in the way of a later item that finds the type drained. Units are
// not recorded, so a 500-unit request that no rebuild could place leaves no
// entry behind, and the 1-unit miss after the pool drains opens its own
// episode and requests a replenish.
func TestScheduler_AssignSingleton_OversizedRequestDoesNotPoisonStarvation(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	available := map[uuid.UUID]map[string]int32{workerId: {repo.SlotTypeDefault: 10}}
	s := newTestScheduler(t, tenantId, starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	restoredCalls := 0
	s.onCapacityRestored = func([]string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restoredCalls++
	}
	restoredCount := func() int {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		return restoredCalls
	}

	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	slots := make([]*slot, 0, 10)
	for i := 0; i < 10; i++ {
		slots = append(slots, newSlot(w, repo.SlotTypeDefault))
	}
	seedActionPools(t, s, "A", slots...)

	assign := func(taskId int64, requests map[string]int32) *assignSingleResult {
		t.Helper()
		var current *action
		onLoop(t, s, func() { current = s.actions["A"] })
		return assignOne(t, s, current, testQI(tenantId, "A", taskId), nil, requests, nil, nil)
	}
	starved := func() bool {
		var starved bool
		onLoop(t, s, func() { starved = s.actions["A"].IsStarved() })
		return starved
	}

	oversized := map[string]int32{repo.SlotTypeDefault: 500}

	require.True(t, assign(1, oversized).noSlots)
	require.False(t, starved(), "a miss with free slots of the requested type is not starvation")
	require.Len(t, s.notifyReplenishCh, 0, "an oversized miss must not request a replenish")

	// rebuilds, heuristic and forced, restore nothing and wake nothing for it,
	// and its retries keep requesting nothing
	for round, forced := range []bool{false, true} {
		require.NoError(t, s.replenish(context.Background(), forced))
		require.Equal(t, 0, restoredCount(), "rebuild %d restored a queue for an oversized item", round)
		require.True(t, assign(int64(2+round), oversized).noSlots)
		require.False(t, starved())
		require.Len(t, s.notifyReplenishCh, 0, "retry after rebuild %d requested a replenish", round)
	}

	// 1-unit items drain the pool; the first miss that finds it drained opens
	// an episode of its own
	for taskId := int64(10); taskId < 20; taskId++ {
		require.True(t, assign(taskId, defaultRequest()).succeeded)
	}
	require.Len(t, s.notifyReplenishCh, 0, "an assignment must not request a replenish")

	require.True(t, assign(20, defaultRequest()).noSlots)
	require.True(t, starved())
	onLoop(t, s, func() {
		require.Equal(t, map[string]map[slotTypeSetKey]struct{}{"q": {repo.SlotTypeDefault: {}}}, s.actions["A"].starved)
	})
	require.Len(t, s.notifyReplenishCh, 1, "the first miss on the drained type must request a replenish")
}

// A queue whose items need several slot types is restored only when one worker
// has a free slot of each: a request is served by one worker, so types free on
// different workers would only wake the queue to miss again.
func TestScheduler_Replenish_MultiTypeRequestRestoresWhenOneWorkerHasEachType(t *testing.T) {
	tenantId := uuid.New()
	worker1 := uuid.New()
	worker2 := uuid.New()

	// after the first rebuild each type is free on a different worker
	available := map[uuid.UUID]map[string]int32{
		worker1: {repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 0},
		worker2: {repo.SlotTypeDefault: 0, repo.SlotTypeDurable: 1},
	}
	s := newTestScheduler(t, tenantId, starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(worker1), testWorker(worker2)})

	var restoredMu sync.Mutex
	restoredCalls := 0
	s.onCapacityRestored = func([]string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restoredCalls++
	}
	restoredCount := func() int {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		return restoredCalls
	}

	// every pool starts drained
	w1 := &worker{ListActiveWorkersResult: testWorker(worker1)}
	w2 := &worker{ListActiveWorkersResult: testWorker(worker2)}
	var slots []*slot
	for _, w := range []*worker{w1, w2} {
		for _, slotType := range []string{repo.SlotTypeDefault, repo.SlotTypeDurable} {
			sl := newSlot(w, slotType)
			sl.used = true
			slots = append(slots, sl)
		}
	}
	a := seedActionPools(t, s, "A", slots...)

	both := map[string]int32{repo.SlotTypeDefault: 1, repo.SlotTypeDurable: 1}
	qi := testQI(tenantId, "A", 1)

	require.True(t, assignOne(t, s, a, qi, nil, both, nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, 0, restoredCount(), "types free on different workers must not restore the queue")
	onLoop(t, s, func() {
		require.True(t, s.actions["A"].IsStarved())
		require.Len(t, s.poolsByWorker[worker1][repo.SlotTypeDefault].free, 1)
		require.Len(t, s.poolsByWorker[worker2][repo.SlotTypeDurable].free, 1)
	})

	// the retry misses without requesting; then worker1 frees a durable slot too
	require.True(t, assignOne(t, s, a, qi, nil, both, nil, nil).noSlots)
	require.Len(t, s.notifyReplenishCh, 0, "only the first miss of the episode requests a replenish")
	available[worker1][repo.SlotTypeDurable] = 1
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, 1, restoredCount())
	onLoop(t, s, func() { require.False(t, s.actions["A"].IsStarved()) })

	r := assignOne(t, s, a, qi, nil, both, nil, nil)
	require.True(t, r.succeeded)
	require.Equal(t, worker1, r.workerId)
}

// A miss on an action this scheduler has not discovered yet requests a replenish
// (TestScheduler_TryAssignBatch_NotifiesReplenishOnMiss). The replenish that then
// installs the action's pools must restore the miss and wake its queue like a
// rebuild of a starved action does: the miss's flush may have completed before
// the install, so the post-flush epoch check saw nothing and the item would
// otherwise wait for the next poll.
func TestScheduler_Replenish_RestoresQueueMissedOnUnknownAction(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// the worker registers the action only after the miss
	available := map[uuid.UUID]map[string]int32{}
	s := newTestScheduler(t, tenantId, starvedActionRepo(available))
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	var restoredMu sync.Mutex
	var restored []string
	s.onCapacityRestored = func(queues []string) {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		restored = append(restored, queues...)
	}
	restoredQueues := func() []string {
		restoredMu.Lock()
		defer restoredMu.Unlock()
		return append([]string(nil), restored...)
	}

	qi := testQI(tenantId, "A", 1)
	res, err := s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{qi}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	require.Len(t, s.notifyReplenishCh, 1)
	<-s.notifyReplenishCh

	// the requested replenish finds no registration for the action yet:
	// nothing is installed, nothing is woken, and the miss stays recorded
	require.NoError(t, s.replenish(context.Background(), false))
	require.Empty(t, restoredQueues())
	onLoop(t, s, func() {
		require.NotNil(t, s.actions["A"])
		require.Empty(t, s.actions["A"].workerIds, "a placeholder has no workers")
		require.True(t, s.actions["A"].IsStarved())
	})

	// still unknown to assignment and still marked: a second miss adds nothing
	// new and requests nothing (the next rebuild discovers the registration)
	res, err = s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 2)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	require.Len(t, s.notifyReplenishCh, 0)

	// the worker registers the action with one free slot: the replenish that
	// discovers it restores the recorded request and wakes the queue
	available[workerId] = map[string]int32{repo.SlotTypeDefault: 1}
	require.NoError(t, s.replenish(context.Background(), false))
	require.Equal(t, []string{qi.Queue}, restoredQueues())
	onLoop(t, s, func() {
		require.False(t, s.actions["A"].IsStarved())
		require.Len(t, s.actions["A"].workerIds, 1)
	})

	res, err = s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{qi}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].succeeded)
}

func TestScheduler_Replenish_KeepsStarvedPlaceholderWithoutWorkers(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	// worker registers only action B
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
		listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
			return []*sqlcv1.ListActionsForWorkersRow{{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("B")}}, nil
		},
		listWorkerSlotConfigsFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListWorkerSlotConfigsRow, error) {
			return []*sqlcv1.ListWorkerSlotConfigsRow{{WorkerID: workerId, SlotType: repo.SlotTypeDefault, MaxUnits: 1}}, nil
		},
		listAvailableSlotsForWorkersAndTypesFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersAndTypesParams) ([]*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow, error) {
			return []*sqlcv1.ListAvailableSlotsForWorkersAndTypesRow{{ID: workerId, SlotType: repo.SlotTypeDefault, AvailableSlots: 1}}, nil
		},
	})
	s.setWorkers([]*repo.ListActiveWorkersResult{testWorker(workerId)})

	res, err := s.tryAssignBatch(context.Background(), "A", []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 1)}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, res[0].noSlots)
	onLoop(t, s, func() { require.NotNil(t, s.actions["A"]) })

	require.NoError(t, s.replenish(context.Background(), false))
	onLoop(t, s, func() {
		require.NotNil(t, s.actions["A"])
		require.True(t, s.actions["A"].IsStarved())
		require.NotNil(t, s.actions["B"])
	})
}
