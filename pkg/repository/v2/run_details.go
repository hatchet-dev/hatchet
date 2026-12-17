package v2

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// RunDetails is a run and its tasks as the API shows them.
type RunDetails struct {
	TenantID uuid.UUID
	Run      *RunTask
	// Tasks are a DAG run's steps in the order they were created, or the run itself
	Tasks []*RunTask
}

// RunTask is one task of a run. Status is v1's task status: QUEUED, RUNNING, COMPLETED, FAILED or
// CANCELLED.
type RunTask struct {
	ID       uuid.UUID
	ParentID *uuid.UUID
	// RootID is the run the task belongs to: a DAG step's DAG run, else the task itself
	RootID        uuid.UUID
	TaskVersionID uuid.UUID
	// Name is the task's name as the SDKs know it; empty for a DAG run
	Name string
	// IsEvicted: a durable task its worker evicted while it waits
	IsEvicted bool
	// WorkflowName is the name of the task's version: the DAG's for a DAG run, the task's for a
	// standalone task
	WorkflowName       string
	DisplayName        string
	IsDAG              bool
	Status             string
	Input              []byte
	Output             []byte
	Error              *string
	AdditionalMetadata []byte
	CreatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	RetryCount         int32
}

func (r *viewController) GetRunDetails(ctx context.Context, runID uuid.UUID) (*RunDetails, error) {
	tenantID, err := r.queries.GetRunTenant(ctx, r.pool, runID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, err
	}

	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, nil
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	run, err := r.runTask(ctx, place, runs[0])

	if err != nil {
		return nil, err
	}

	details := &RunDetails{TenantID: tenantID, Run: run, Tasks: []*RunTask{run}}

	if !run.IsDAG {
		return details, nil
	}

	// the run's entries: from the chunk of its TASK_CREATED to the partition's current one, since
	// the run's own row does not track the chunks its entries were written to
	var stepIDs []uuid.UUID

	for chunk := runs[0].Chunks[0]; chunk <= max(place.ChunkID, runs[0].Chunks[len(runs[0].Chunks)-1]); chunk++ {
		events, err := r.queries.ListTopicEvents(ctx, sqlcv2.ChunkDB(r.pool, chunk), sqlcv2.ListTopicEventsParams{TenantNamespaceID: place.TenantNamespaceID, TopicID: runID})

		if err != nil {
			return nil, err
		}

		for _, ev := range events {
			// a replay starts the run over with new steps
			if EventKind(ev.Kind) == EventKindTaskCreated {
				stepIDs = stepIDs[:0]
				continue
			}

			if EventKind(ev.Kind) != EventKindDurableEntryCreated {
				continue
			}

			header, err := HeaderOf(ev.Payload)

			if err != nil {
				return nil, err
			}

			var entry DurableEntryHeader

			if err := json.Unmarshal(header, &entry); err != nil {
				return nil, err
			}

			// a step's condition gate is an entry of the run's own
			if entry.Kind == DurableEntryKindWait {
				continue
			}

			stepIDs = append(stepIDs, entry.TaskID)
		}
	}

	steps, err := r.LookupRuns(ctx, tenantID, stepIDs)

	if err != nil {
		return nil, err
	}

	details.Tasks = details.Tasks[:0]

	for _, step := range steps {
		task, err := r.runTask(ctx, place, step)

		if err != nil {
			return nil, err
		}

		details.Tasks = append(details.Tasks, task)
	}

	slices.SortFunc(details.Tasks, func(a, b *RunTask) int { return slices.Index(stepIDs, a.ID) - slices.Index(stepIDs, b.ID) })

	return details, nil
}

// runTask reads a run's input, metadata and, once it completed, output from its events.
func (r *viewController) runTask(ctx context.Context, place Placement, run *RunLookup) (*RunTask, error) {
	header, input, err := r.ReadEvent(ctx, place.TenantNamespaceID, run.Chunks, run.ID, run.CreatedEventID)

	if err != nil {
		return nil, fmt.Errorf("could not read the input of %s: %w", run.ID, err)
	}

	var created TaskCreatedHeader

	if err := json.Unmarshal(header, &created); err != nil {
		return nil, err
	}

	sec, nsec := run.ID.Time().UnixTime()

	cfg, err := r.configs.Get(ctx, created.TaskVersionID)

	if err != nil {
		return nil, fmt.Errorf("could not read the version of %s: %w", run.ID, err)
	}

	task := &RunTask{
		ID:                 run.ID,
		ParentID:           created.ParentTaskID,
		RootID:             run.ID,
		TaskVersionID:      created.TaskVersionID,
		Name:               TaskName(run.DisplayName, created.ActionID),
		WorkflowName:       cfg.Name,
		DisplayName:        run.DisplayName,
		IsDAG:              repository.IsDAGOrchestratorActionId(created.ActionID),
		Input:              input,
		AdditionalMetadata: created.AdditionalMetadata,
		CreatedAt:          time.Unix(sec, nsec),
		Status:             "QUEUED",
		RetryCount:         run.RetryCount,
		StartedAt:          run.StartedAt,
		FinishedAt:         run.FinishedAt,
	}

	// a DAG step is a task of its DAG run; a child a durable task spawned is a run of its own
	if created.Waiter != nil && created.Waiter.DAG {
		task.RootID = created.Waiter.TaskID
	}

	if run.Final == nil {
		switch {
		case task.IsDAG:
			// the DAG operator holds the run from its assignment on: it is queued until a step starts
			task.StartedAt = run.FirstStepStartedAt

			if run.FirstStepStartedAt != nil {
				task.Status = "RUNNING"
			}
		case run.Status == string(sqlcv2.V2RunActiveStatusASSIGNED) || run.Status == string(sqlcv2.V2RunActiveStatusRUNNING):
			task.Status = "RUNNING"
		case run.Status == string(sqlcv2.V2RunActiveStatusEVICTED):
			// v1's: an evicted task is running, on no worker
			task.Status, task.IsEvicted = "RUNNING", true
		}

		return task, nil
	}

	task.Status, task.Error = string(run.Final.Status), run.Final.ErrorMessage

	if run.Final.Status == TaskFinalStatusCompleted {
		// the final event is in the last chunk, or the one before it
		chunks := slices.Clone(run.Chunks)
		slices.Reverse(chunks)

		_, output, err := r.ReadEvent(ctx, place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

		if err != nil {
			return nil, fmt.Errorf("could not read the output of %s: %w", run.ID, err)
		}

		task.Output = output

		if !task.IsDAG {
			task.Output = UnwrapOutput(output, task.Name, run.DisplayName)
		}
	}

	return task, nil
}

// ListRunsOpts are the API's run list filters. Statuses are v1's task statuses.
type ListRunsOpts struct {
	Since, Until       time.Time
	OnlyTasks          bool
	Statuses           []string
	AdditionalMetadata map[string]string
	ParentTaskID       *uuid.UUID
	TriggeringEventID  *uuid.UUID
	WorkerID           *uuid.UUID
	TaskVersionIDs     []uuid.UUID
	Limit, Offset      int64
}

// ListRuns returns a tenant's runs created in [Since, Until), newest first.
func (r *viewController) ListRuns(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunTask, error) {
	params := sqlcv2.ListRunIDsParams{
		TenantID:          tenantID,
		IDFrom:            uuidv7At(opts.Since),
		IDUntil:           uuidv7At(opts.Until),
		OnlyTasks:         opts.OnlyTasks,
		Statuses:          opts.Statuses,
		ParentTaskID:      opts.ParentTaskID,
		TriggeringEventID: opts.TriggeringEventID,
		WorkerID:          opts.WorkerID,
		TaskVersionIds:    opts.TaskVersionIDs,
		Lim:               opts.Limit,
		Off:               opts.Offset,
	}

	if len(opts.AdditionalMetadata) > 0 {
		meta, err := json.Marshal(opts.AdditionalMetadata)

		if err != nil {
			return nil, err
		}

		params.AdditionalMetadata = meta
	}

	ids, err := r.queries.ListRunIDs(ctx, r.pool, params)

	if err != nil {
		return nil, err
	}

	runs, err := r.LookupRuns(ctx, tenantID, ids)

	if err != nil {
		return nil, err
	}

	places := make(map[string]Placement)
	out := make([]*RunTask, 0, len(runs))

	for _, run := range runs {
		place, ok := places[run.Namespace]

		if !ok {
			if place, err = r.partitions.Resolve(ctx, tenantID, run.Namespace); err != nil {
				return nil, err
			}

			places[run.Namespace] = place
		}

		task, err := r.runTask(ctx, place, run)

		if err != nil {
			return nil, err
		}

		out = append(out, task)
	}

	slices.SortFunc(out, func(a, b *RunTask) int { return slices.Index(ids, a.ID) - slices.Index(ids, b.ID) })

	return out, nil
}

// uuidv7At is the smallest UUIDv7 of the instant's millisecond: the lower bound of the runs
// created from it on.
func uuidv7At(t time.Time) uuid.UUID {
	var id uuid.UUID

	ms := max(t.UnixMilli(), 0)
	binary.BigEndian.PutUint64(id[:8], uint64(ms)<<16) // nolint: gosec // ms is clamped to 0 or more above
	id[6] = 0x70
	id[8] = 0x80

	return id
}

// ListWorkflows is the API's workflow list: the latest version of each DAG and standalone task of
// the tenant, its id standing for the workflow.
func (r *viewController) ListWorkflows(ctx context.Context, tenantID uuid.UUID, name *string, limit, offset int64) ([]*sqlcv2.ListLatestTaskVersionsRow, error) {
	params := sqlcv2.ListLatestTaskVersionsParams{TenantID: tenantID, Lim: limit, Off: offset}

	if name != nil {
		params.NameFilter = pgtype.Text{String: *name, Valid: true}
	}

	return r.queries.ListLatestTaskVersions(ctx, r.pool, params)
}
