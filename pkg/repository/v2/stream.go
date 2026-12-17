package v2

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

// ErrNoStreamTask: the task putting a chunk is not live.
var ErrNoStreamTask = errors.New("task is not running")

// StreamChunk is a chunk a task put on the stream of its run: the run its subscribers know, a DAG
// step's DAG run or the task itself.
type StreamChunk struct {
	RunID     uuid.UUID `json:"run_id"`
	TaskID    uuid.UUID `json:"task_id"`
	Index     *int64    `json:"index,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Payload   []byte    `json:"payload"`
}

type streamKey struct {
	tenantID, taskID uuid.UUID
}

type streamTarget struct {
	runID       uuid.UUID
	partitionID int16
}

// streamTargets saves the two reads per chunk of a task that streams many: a task's run and
// partition do not change while it runs.
var streamTargets = expirable.NewLRU[streamKey, streamTarget](10000, nil, time.Minute)

// PutStream publishes a chunk to the subscribers of the task's run. It is never written: a chunk
// with no subscriber, or one the pub/sub drops, is gone.
func (r *viewController) PutStream(ctx context.Context, tenantID, taskID uuid.UUID, index *int64, createdAt time.Time, payload []byte) error {
	if r.pubsub == nil {
		return errors.New("no pub/sub to publish the stream on")
	}

	target, err := r.streamTarget(ctx, tenantID, taskID)

	if err != nil {
		return err
	}

	msg, err := msgqueue.NewTenantMessage(tenantID, msgqueue.MsgIDV2Stream, true, false, StreamChunk{
		RunID:     target.runID,
		TaskID:    taskID,
		Index:     index,
		CreatedAt: createdAt,
		Payload:   payload,
	})

	if err != nil {
		return err
	}

	// published before the RPC answers: the SDK puts a task's chunks one after the other, so they
	// reach the subject in order, and ahead of the task's final event
	return r.pubsub.Pub(ctx, msgqueue.V2StreamTopic(target.partitionID), msg)
}

// streamTarget is the run whose subscribers see the task's chunks, the DAG run of a step, and the
// partition it is on.
func (r *viewController) streamTarget(ctx context.Context, tenantID, taskID uuid.UUID) (streamTarget, error) {
	key := streamKey{tenantID: tenantID, taskID: taskID}

	if target, ok := streamTargets.Get(key); ok {
		return target, nil
	}

	info, err := r.GetTaskInfo(ctx, tenantID, taskID)

	if errors.Is(err, pgx.ErrNoRows) {
		return streamTarget{}, ErrNoStreamTask
	}

	if err != nil {
		return streamTarget{}, err
	}

	place, err := r.partitions.Resolve(ctx, tenantID, info.Namespace)

	if err != nil {
		return streamTarget{}, err
	}

	target := streamTarget{runID: taskID, partitionID: place.PartitionID}

	if info.Waiter != nil && info.Waiter.DAG {
		target.runID = info.Waiter.TaskID
	}

	streamTargets.Add(key, target)

	return target, nil
}
